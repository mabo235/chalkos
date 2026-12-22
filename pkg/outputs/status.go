package outputs

import (
	"encoding/json"
	"log"
	"path/filepath"

	"github.com/chalkos-dev/chalkos/pkg/atomicfile"
	"github.com/chalkos-dev/chalkos/pkg/jsonfile"
)

// Status is what a node reports about an output. Hash is the hash of the files it serves. Error is
// why the last render or check failed, and is empty after a success.
type Status struct {
	Hash  string `json:"hash,omitempty"`
	Error string `json:"error,omitempty"`
}

func statusPath(root string) string { return filepath.Join(root, ".status.json") }

// ReadStatus reads the status of the outputs below root. It is empty on a node that has not
// rendered any.
func ReadStatus(root string) (map[string]Status, error) {
	st := map[string]Status{}
	if err := jsonfile.Read(statusPath(root), &st); err != nil {
		return nil, err
	}
	return st, nil
}

// RecordFailures records the failures of outputs in the status below root. The recorded hashes
// stay.
func RecordFailures(root string, failures []Failure) error {
	return updateStatus(root, func(st map[string]Status) {
		for _, f := range failures {
			if f.Role != RoleOutput {
				continue
			}
			s := st[f.Name]
			s.Error = f.Problem
			st[f.Name] = s
		}
	})
}

func updateStatus(root string, update func(map[string]Status)) error {
	st, err := ReadStatus(root)
	if err != nil {
		// An unreadable status is replaced.
		log.Printf("the outputs' status: %v", err)
		st = map[string]Status{}
	}
	update(st)
	data, err := json.Marshal(st)
	if err != nil {
		return err
	}
	return atomicfile.WriteFile(statusPath(root), data, 0o644)
}
