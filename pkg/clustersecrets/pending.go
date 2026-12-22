package clustersecrets

import (
	"slices"
	"strings"
	"time"
)

// PendingRevocation is a revocation whose flavor part failed on the cluster. The cluster's next
// command, rotate and prune-revoked run that part again first.
type PendingRevocation struct {
	Name     string    `json:"name"`
	Retired  bool      `json:"retired,omitempty"`
	Recorded time.Time `json:"recorded"`
}

// RecordPending records entries as pending at now. An entry replaces a pending entry of the same
// name.
func (s *Secrets) RecordPending(entries []PendingRevocation, now time.Time) {
	if len(entries) == 0 {
		return
	}
	s.own()
	for _, e := range entries {
		s.PendingRevocations = slices.DeleteFunc(s.PendingRevocations, func(p PendingRevocation) bool { return p.Name == e.Name })
		e.Recorded = now.UTC()
		s.PendingRevocations = append(s.PendingRevocations, e)
	}
	slices.SortFunc(s.PendingRevocations, func(a, b PendingRevocation) int { return strings.Compare(a.Name, b.Name) })
}

// ClearPending removes the pending entry of name after its flavor part succeeded. It reports
// whether there was one.
func (s *Secrets) ClearPending(name string) bool {
	if !slices.ContainsFunc(s.PendingRevocations, func(p PendingRevocation) bool { return p.Name == name }) {
		return false
	}
	s.own()
	s.PendingRevocations = slices.DeleteFunc(s.PendingRevocations, func(p PendingRevocation) bool { return p.Name == name })
	if len(s.PendingRevocations) == 0 {
		s.PendingRevocations = nil
	}
	return true
}

// pendingNames returns the names with a pending entry.
func (s Secrets) pendingNames() map[string]bool {
	names := map[string]bool{}
	for _, p := range s.PendingRevocations {
		names[p.Name] = true
	}
	return names
}
