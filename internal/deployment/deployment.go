package deployment

import (
	"compress/gzip"
	"encoding/gob"
	"fmt"
	"os"
	"sync"

	"github.com/vinegarhq/vinegar/internal/dirs"
)

type DeploymentPackage struct {
	Name string `json:"name"`

	// If this package is a top-level package where the
	// extraction directory is simply ".", then the files
	// array will be populated with the package contents.
	Files []string `json:"files"`
}

type DeploymentData struct {
	Version  string                       `json:"version"`
	Packages map[string]DeploymentPackage `json:"packages"`

	mu sync.Mutex
}

func New() (*DeploymentData, error) {
	f, err := os.Open(dirs.DeploymentDataPath)
	if err != nil {
		return nil, err
	}

	r, err := gzip.NewReader(f)
	if err != nil {
		f.Close()
		return nil, fmt.Errorf("read: %w", err)
	}
	defer r.Close()

	var d DeploymentData
	if err := gob.NewDecoder(r).Decode(&d); err != nil {
		f.Close()
		return nil, fmt.Errorf("decode: %w", err)
	}

	return &d, nil
}

func (dd *DeploymentData) Save() error {
	f, err := os.OpenFile(dirs.DeploymentDataPath,
		os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
	if err != nil {
		return fmt.Errorf("open: %w", err)
	}
	defer f.Close()

	w := gzip.NewWriter(f)
	defer w.Close()

	if err := gob.NewEncoder(w).Encode(dd); err != nil {
		return fmt.Errorf("encode: %w", err)
	}
	return nil
}
