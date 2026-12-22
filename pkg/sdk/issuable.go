package sdk

import (
	"fmt"
	"time"

	"github.com/chalkos-dev/chalkos/pkg/clustersecrets"
)

// IssuableName returns an error if no certificate may be issued for name. The name may be retired,
// or its cutoff may still lie ahead, in which case nodes would refuse a certificate issued now.
func IssuableName(s clustersecrets.Secrets, name string, now time.Time) error {
	if s.IsRetired(name) {
		return fmt.Errorf("%s is retired; a retired name can't be issued again. Give the machine a new name", name)
	}
	if cutoff, ok := s.CutoffOf(name); ok && cutoff.After(now) {
		return fmt.Errorf("%s's cutoff %s lies ahead; it is renewed after it", name, cutoff.UTC().Format(time.RFC3339))
	}
	return nil
}
