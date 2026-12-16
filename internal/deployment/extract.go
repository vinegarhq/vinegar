package deployment

import (
	"archive/zip"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/sewnie/rbxbin"
	"github.com/vinegarhq/vinegar/internal/dirs"
)

// Extract extracts the package's assumed downloaded 'src' path
// destination directory and adds it to the records of packages within
// dd. If the package is not a zip, it will be copied directly to the directory
// as the filename.
func (dd *DeploymentData) ExtractPackage(p *rbxbin.Package, src, extract string) error {
	dir := filepath.Join(dirs.Deployment, extract)

	r, err := zip.OpenReader(src)
	if err != nil &&
		errors.Is(err, zip.ErrFormat) && filepath.Ext(p.Name) != ".zip" {
		return extractPackage(p, src, dir)
	} else if err != nil {
		return err
	}
	defer r.Close()

	// Ensure the package destination directory is created
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}

	var paths []string
	// If the package directory is already its own directory
	// then only the package directory is saved rather than
	// the entire list of files.
	//
	// This will break the disk saving feature if a package
	// directory is a subdirectory of an existing package.
	//
	//   content-models: content\models
	//   content-models-extra: content\models\extra
	//
	// The package 'content-models' will be removed and the
	// sub-package will be gone with it in this case, but
	// as of now, this doesn't seem to be the case.
	if extract != "." {
		paths = []string{extract}
	} else {
		n := len(r.File)
		for _, f := range r.File {
			if f.FileInfo().IsDir() {
				n -= 1
			}
		}
		paths = make([]string, n)
	}

	i := 0
	for _, f := range r.File {
		// Roblox disobeys Zip and uses non-standard file names, which is why
		// an extract routine is required.
		name := strings.ReplaceAll(f.Name, `\`, "/")
		dest := filepath.Join(dir, name)

		// ignore the destination directory, it was already created above
		if dir == dest {
			continue
		}

		if !strings.HasPrefix(dest, filepath.Clean(dir)+string(os.PathSeparator)) {
			return fmt.Errorf("illegal package file path: %s", dest)
		}

		if f.FileInfo().IsDir() {
			if err := os.MkdirAll(dest, f.Mode()); err != nil {
				return err
			}

			continue
		}

		if extract == "." {
			paths[i] = name
			i++
		}
		if err := unzipFile(f, dest); err != nil {
			return err
		}
	}

	dd.mu.Lock()
	dd.Packages[p.Checksum] = DeploymentPackage{
		Name:  p.Name,
		Files: paths,
	}
	dd.mu.Unlock()

	return nil
}

func extractPackage(p *rbxbin.Package, src, dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}

	f, err := os.Open(src)
	if err != nil {
		return err
	}
	defer f.Close()

	name := filepath.Join(dir, p.Name)
	dst, err := os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	defer dst.Close()

	n, err := io.Copy(dst, f)
	if err != nil {
		return err
	}

	if n != p.Size {
		return io.ErrShortWrite
	}
	return err
}

func unzipFile(src *zip.File, name string) error {
	f, err := os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, src.Mode())
	if err != nil {
		return err
	}
	defer f.Close()

	z, err := src.Open()
	if err != nil {
		return err
	}
	defer z.Close()

	if _, err := io.Copy(f, z); err != nil {
		return err
	}

	return nil
}
