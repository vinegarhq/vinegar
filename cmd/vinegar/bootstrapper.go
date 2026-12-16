package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"codeberg.org/puregotk/puregotk/v4/adw"
	"codeberg.org/puregotk/puregotk/v4/glib"
	"codeberg.org/puregotk/puregotk/v4/gtk"
	. "github.com/pojntfx/go-gettext/pkg/i18n"
	"github.com/sewnie/rbxbin"
	"github.com/sewnie/wine"
	"github.com/vinegarhq/vinegar/internal/dirs"
	"github.com/vinegarhq/vinegar/internal/gutil"
	"github.com/vinegarhq/vinegar/internal/logging"
	"github.com/vinegarhq/vinegar/internal/studiorpc"
)

var (
	studioRegPathLocal = `Software\Roblox\RobloxStudio`
	backupExport       = filepath.Join(dirs.Data, "settings.reg")
)

type bootstrapper struct {
	*app
	win adw.Window

	pbar   gtk.ProgressBar
	status gtk.Label
	info   gtk.Label

	dir string
	bin *rbxbin.Deployment

	// amount of Roblox processes that are open
	count uint
	// special counter when roblox installation is corrupt
	reset bool

	rp *studiorpc.StudioRPC
}

func (a *app) newBootstrapper() *bootstrapper {
	builder := gtk.NewBuilderFromResource(gutil.Resource("ui/bootstrapper.ui"))
	defer builder.Unref()

	b := bootstrapper{
		app: a,
		rp:  studiorpc.New(a.rbx),
	}

	builder.GetObject("window").Cast(&b.win)
	destroy := func(_ gtk.Window) bool {
		// TODO: context cancellation
		b.Quit()
		return false
	}
	b.win.ConnectCloseRequest(&destroy)

	builder.GetObject("status").Cast(&b.status)
	builder.GetObject("progress").Cast(&b.pbar)
	builder.GetObject("info").Cast(&b.info)
	b.status.Unref()
	b.pbar.Unref()

	return &b
}

func (b *bootstrapper) run(args ...string) error {
	if b.win.GetApplication() != nil && b.win.IsVisible() {
		slog.Warn("Bootstrapper currently in setup, ignoring run request")
		return nil
	}

	gutil.IdleAdd(func() {
		b.app.AddWindow(&b.win.Window)
		b.win.Present()
	})
	defer gutil.IdleAdd(func() {
		b.app.RemoveWindow(&b.win.Window)
		b.win.SetVisible(false) // Incase bailed out
	})

	if err := b.setupExecute(); err != nil {
		return fmt.Errorf("setup: %w", err)
	}

	return b.execute(args...)
}

func (b *bootstrapper) restoreSettings() error {
	if !b.pfx.Exists() {
		return nil
	}
	_, err := os.Stat(backupExport)
	if err != nil {
		return nil
	}

	slog.Info("Restoring Studio settings")
	return b.pfx.RegistryImportFile(backupExport)
}

func (b *bootstrapper) backupSettings() error {
	if !b.pfx.Running() {
		return nil
	}

	// Studio stores its layout information as a multiline XML
	// in the registry. This is problematic for [Prefix.RegistryQuery]
	// as it is infeasible to parse. Grab the entire registry instead.

	r, err := b.pfx.RegistryOpenKey(`HKCU`)
	if err != nil {
		return fmt.Errorf("query: %w", err)
	}

	stripped := wine.NewRegistryKey(`HKCU\`)
	s := r.Query(studioRegPathLocal)
	if s == nil {
		// were to be added to a key, HKCU gets deleted :p
		slog.Warn("Nothing to backup!")
		return nil
	}

	stripped.AddKey(s)
	if s := r.Query(credRegPath); s != nil {
		stripped.AddKey(s)
	}

	f, err := os.OpenFile(backupExport,
		os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return fmt.Errorf("file: %w", err)
	}

	if err := stripped.Export(f); err != nil {
		return err
	}

	slog.Debug("Backed up Studio Registry")

	return nil
}

func (b *bootstrapper) handleRobloxLog(line string) {
	switch {
	case strings.Contains(line, "LoginDialog Error: Embedded Web Browser fail to load"):
		// Ensure that browser login functionality will work
		if err := b.setMime(); err != nil {
			gutil.IdleAdd(func() {
				b.pfx.Kill()
				b.showError(err)
			})
		}
	case strings.Contains(line, "launching new studio instance"):
		slog.Warn("New studio instance ran!")
		b.count++
		return
	case strings.Contains(line, "Asset folder path"):
		// This message within the roblox binary only appears when
		// the path is missing.
		//
		// Unfortunately, this does not cover missing DLLs if it occurs,
		// which can happen due to invalid DLL overrides.
		if b.reset {
			// bail out, prevent endless looping if it happens
			return
		}

		b.reset = true

		// Hold before kill to avoid application closure on upcoming
		// main studio process closure
		b.Hold()
		b.pfx.Kill()
		b.count = 0 // Prevent race condition by prefix kill guard
		b.errThread(func() error {
			// Reinstall studio by re-running the bootstrapper routine
			if err := os.RemoveAll(dirs.Versions); err != nil {
				return fmt.Errorf("remove corrupt: %w", err)
			}
			defer b.Release()
			return b.run()
		})
	case strings.Contains(line, "RobloxCrashCounter report"):
		// This error is already shown on an unexpected signal, but the
		// CrashHandler may take over and override the exit status.
		//
		// It is better to show this message on Wine crashing rather
		// than the CrashHandler log entry..
		b.showError(errors.New(L(msgUnexpectedExit)))
	case strings.Contains(line, "About to exit the application"):
		if b.count > 1 {
			slog.Warn("Extra studio instance closed!")
			b.count--
		}
		return
	}

	// time,runtime,code,code2[,level ] ...
	{
		entry := strings.SplitN(line, ",", 4)
		if len(entry) < 3 || len(entry[3:]) != 1 {
			slog.Log(context.Background(), slog.LevelInfo, line)
			return
		}
		line = entry[3:][0]
	}

	i := strings.Index(line, " [")
	level := "Info"
	if i > 0 {
		if j := strings.Index(line[:i], ","); j > 0 {
			level = line[j+1 : i]
		}
		line = line[i+1:]
	}

	if b.cfg.Studio.DiscordRPC {
		if err := b.rp.Handle(line); err != nil {
			slog.Error("Discord Rich Presence handling failed", "err", err)
		}
	}

	if level == "Info" && !b.cfg.Debug {
		return
	}
	slog.Log(context.Background(), logging.LevelRoblox.Level(), line)
}

func (b *bootstrapper) performing() func() {
	var tcb glib.SourceFunc = func(uintptr) bool {
		b.pbar.Pulse()
		return true
	}
	id := glib.TimeoutAdd(128, &tcb, 0)
	return sync.OnceFunc(func() { glib.SourceRemove(id) })
}

func (b *bootstrapper) message(msg string, args ...any) {
	slog.Info(msg, args...)
	gutil.IdleAdd(func() { b.status.SetLabel(msg) })
}
