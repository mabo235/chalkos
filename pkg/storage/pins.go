package storage

import (
	"encoding/json"

	"github.com/chalkos-dev/chalkos/pkg/atomicfile"
	"github.com/chalkos-dev/chalkos/pkg/jsonfile"
)

// Pins is the content of /state/storage/disks.json. For each disk name it has the physical disk
// that the reference resolved to, and the partitions that repart created there. The reference of a
// pinned disk is not resolved again.
type Pins struct {
	Disks map[string]Pin `json:"disks"`
}

// Pin is the physical disk of a disk name.
type Pin struct {
	// Ref is the reference the disk was resolved from.
	Ref      Ref      `json:"ref"`
	Identity Identity `json:"identity"`
	// Partitions maps volume names to the PARTUUIDs repart reported.
	Partitions map[string]string `json:"partitions"`
}

// ReadPins reads disks.json. If the file is missing, the pins are empty.
func ReadPins(path string) (Pins, error) {
	var p Pins
	if err := jsonfile.Read(path, &p); err != nil {
		return Pins{}, err
	}
	if p.Disks == nil {
		p.Disks = map[string]Pin{}
	}
	return p, nil
}

// WritePins replaces disks.json atomically, so that a power loss leaves either the old or the new
// pins.
func WritePins(path string, p Pins) error {
	data, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		return err
	}
	return atomicfile.WriteFile(path, append(data, '\n'), 0o600)
}
