// Package fencefile reads and writes the file on STATE with the newest fencing token that a node
// has accepted. chalkd reads and raises the token, and an install writes the first one.
package fencefile

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/chalkos-dev/chalkos/pkg/atomicfile"
)

// Path is the path of the fence file on STATE. The file survives upgrades, rollbacks of the image
// and the config, and volume resets.
const Path = "chalkd/fence.json"

// Record is the newest fencing token that a node has accepted.
type Record struct {
	Cluster    string    `json:"cluster"`
	Generation uint64    `json:"generation"`
	Accepted   time.Time `json:"accepted"`
	Executor   string    `json:"executor,omitempty"`
}

// Token returns the record's token in the form of the chalkos-fence header: cluster/generation.
func (r Record) Token() string { return r.Cluster + "/" + strconv.FormatUint(r.Generation, 10) }

// Read reads the fence file of the STATE mounted at stateDir. It returns nil if there is none.
// Errors contain the file's path.
func Read(stateDir string) (*Record, error) {
	path := filepath.Join(stateDir, Path)
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var r Record
	if err := json.Unmarshal(data, &r); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return &r, nil
}

// Write replaces the fence file of the STATE mounted at stateDir with r and syncs it.
func Write(stateDir string, r Record) error {
	data, err := json.Marshal(r)
	if err != nil {
		return err
	}
	return atomicfile.WriteFile(filepath.Join(stateDir, Path), data, 0o600)
}
