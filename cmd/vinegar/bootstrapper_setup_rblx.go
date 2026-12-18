package main

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"sync/atomic"

	"github.com/sewnie/rbxbin"
	"github.com/sewnie/rbxweb"
	"github.com/vinegarhq/vinegar/internal/deployment"
	"github.com/vinegarhq/vinegar/internal/dirs"
	"github.com/vinegarhq/vinegar/internal/gutil"
	"github.com/vinegarhq/vinegar/internal/netutil"
	"golang.org/x/sync/errgroup"

	. "github.com/pojntfx/go-gettext/pkg/i18n"
)

var (
	studio     = rbxweb.BinaryTypeWindowsStudio64
	channelKey = `HKCU\Software\ROBLOX Corporation\Environments\RobloxStudio\Channel`
)

func (b *bootstrapper) updateDeployment() error {
	stop := b.performing()

	b.message(L("Checking for updates"))
	if b.cfg.Studio.ForcedVersion == "" {
		d, err := rbxbin.GetDeployment(b.rbx, studio, b.cfg.Studio.Channel)
		if err != nil {
			stop()
			return fmt.Errorf("fetch: %w", err)
		}
		b.bin = d
	} else {
		b.bin = &rbxbin.Deployment{
			Type:    studio,
			Channel: b.cfg.Studio.Channel,
			GUID:    b.cfg.Studio.ForcedVersion,
		}
	}

	gutil.IdleAdd(func() {
		b.info.SetLabel(b.bin.Channel)
	})

	slog.Info("Using Deployment",
		"guid", b.bin.GUID, "channel", b.bin.Channel)

	dd, err := deployment.New()
	if err == nil {
		_, err = os.Stat(b.commandPath())
	}
	if err != nil {
		dd = nil
		err = fmt.Errorf("deployment: %w", err)

		if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("deployment data: %w", err)
		}

		// Deployment manifest does not exist, we are currently
		// moving to the new deployment format
		//
		// It is way more work trying to move the previous
		// deployment directory with how often Roblox updates
		// Studio alongside A/B updates.
		os.RemoveAll(dirs.Versions)

		// Remove the deployment directory incase the manifest
		// is missing to trigger force re-installation
		os.RemoveAll(dirs.Deployment)
	} else if dd.Version == b.bin.GUID {
		stop()
		b.message(L("Up to date"), "guid", b.bin.GUID)
		return nil
	} else {
		err = os.ErrNotExist
	}
	if dd == nil {
		dd = &deployment.DeploymentData{Version: b.bin.GUID}
	}

	b.message(L("Installing Studio"),
		"old", dd.Version,
		"new", b.bin.GUID, "reason", err)

	stop()

	if err := os.MkdirAll(dirs.Downloads, 0o755); err != nil {
		return fmt.Errorf("download create: %w", err)
	}

	if err := b.installDeployment(dd); err != nil {
		return err
	}

	if err := os.RemoveAll(dirs.Downloads); err != nil {
		return fmt.Errorf("download rm: %w", err)
	}

	defer b.performing()()

	b.message(L("Writing AppSettings"))
	if err := rbxbin.WriteAppSettings(dirs.Deployment); err != nil {
		return fmt.Errorf("appsettings: %w", err)
	}

	// Required for Studio to recognize its own channel:
	// https://github.com/vinegarhq/vinegar/issues/649
	//
	// Default channel is none, but UserChannel will set LIVE.
	if b.bin.Channel != "" && b.bin.Channel != "LIVE" {
		b.message(L("Writing Registry"))
		if err := b.pfx.RegistryAdd(channelKey, "www.roblox.com", b.bin.Channel); err != nil {
			return fmt.Errorf("set channel reg: %w", err)
		}
	}

	slog.Info("Successfully installed!", "guid", b.bin.GUID)
	return nil
}

func (b *bootstrapper) installDeployment(dd *deployment.DeploymentData) error {
	stop := b.performing()
	defer stop()

	b.message(L("Finding Mirror"))
	m, err := rbxbin.GetMirror()
	if err != nil {
		return fmt.Errorf("fetch mirror: %w", err)
	}

	b.message(L("Fetching Package List"))
	pkgs, err := m.GetPackages(b.bin)
	if err != nil {
		return fmt.Errorf("fetch packages: %w", err)
	}

	// Prioritize smaller files first, to have less pressure
	// on network and extraction
	//
	// *Theoretically*, this should be better
	sort.SliceStable(pkgs, func(i, j int) bool {
		return pkgs[i].ZipSize < pkgs[j].ZipSize
	})

	b.message(L("Fetching Installation Directives"))
	pd, err := m.BinaryDirectories(b.bin)
	if err != nil {
		return fmt.Errorf("fetch package dirs: %w", err)
	}

	b.message(L("Cleaning Packages"), "local", len(dd.Packages), "remote", len(pkgs))

	for sum, pkg := range dd.Packages {
		if i := slices.IndexFunc(pkgs, func(p rbxbin.Package) bool {
			return p.Checksum == sum
		}); i > 0 {
			pkgs = append(pkgs[:i], pkgs[i+1:]...)
			slog.Info("Package already installed", "name", pkg.Name)
			continue
		}
		slog.Info("Removing package contents",
			"name", pkg.Name, "files", len(pkg.Files))

		for _, f := range pkg.Files {
			if err := os.RemoveAll(filepath.Join(dirs.Deployment, f)); err != nil {
				return fmt.Errorf("remove pkg %s: %w", pkg.Name, err)
			}
		}
	}

	dd.Version = b.bin.GUID
	dd.Packages = make(map[string]deployment.DeploymentPackage)

	stop()

	if err := b.installPackages(&m, dd, pkgs, pd); err != nil {
		return err
	}

	if err := dd.Save(); err != nil {
		return fmt.Errorf("save deployment: %w", err)
	}

	return nil
}

func (b *bootstrapper) installPackages(
	mirror *rbxbin.Mirror,
	dd *deployment.DeploymentData,
	pkgs []rbxbin.Package,
	pdirs rbxbin.PackageDirectories,
) error {
	total := len(pkgs)
	finished := int64(0)
	group := new(errgroup.Group)

	b.message(L("Installing Packages"), "count", len(pkgs))
	for _, pkg := range pkgs {
		group.Go(func() error {
			if err := b.installPackage(mirror, dd, pdirs, &pkg); err != nil {
				return err
			}

			atomic.AddInt64(&finished, 1)
			gutil.IdleAdd(func() {
				b.pbar.SetFraction(float64(finished) / float64(total))
			})

			return nil
		})
	}

	return group.Wait()
}

func (b *bootstrapper) installPackage(
	mirror *rbxbin.Mirror,
	dd *deployment.DeploymentData,
	pdirs rbxbin.PackageDirectories,
	pkg *rbxbin.Package,
) error {
	log := slog.With("name", pkg.Name)

	switch pkg.Name {
	case "RobloxStudioInstaller.exe":
		log.Warn("Skipping package!")
		return nil
	}

	src := filepath.Join(dirs.Downloads, pkg.Checksum)
	dst, ok := pdirs[pkg.Name]
	if !ok {
		return fmt.Errorf("unhandled: %s", pkg.Name)
	}

	if err := pkg.Verify(src); err != nil {
		url := mirror.PackageURL(b.bin, pkg.Name)
		log.Info("Downloading package", "sum", pkg.Checksum)
		if err := netutil.Download(url, src); err != nil {
			return err
		}
		if err := pkg.Verify(src); err != nil {
			return err
		}
	}

	log.Info("Extracting package", "dest", dst)
	return dd.ExtractPackage(pkg, src, dst)
}
