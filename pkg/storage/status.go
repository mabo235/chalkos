package storage

import (
	"encoding/json"

	"github.com/chalkos-dev/chalkos/pkg/atomicfile"
)

// Status is what chalkos-storage did at boot. It is written to /run/chalkos/storage-status.json,
// and chalkd reports it.
type Status struct {
	// Installed is false if STATE has no storage section. /var is then on tmpfs.
	Installed bool                  `json:"installed"`
	Disks     map[string]DiskStatus `json:"disks"`
}

// DiskStatus is one disk's outcome. Error is empty if its volumes were created.
type DiskStatus struct {
	Device string `json:"device,omitempty"`
	Error  string `json:"error,omitempty"`
}

// WriteStatus replaces the status file atomically.
func WriteStatus(path string, s Status) error {
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	return atomicfile.WriteFile(path, append(data, '\n'), 0o600)
}
