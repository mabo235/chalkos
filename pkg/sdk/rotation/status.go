package rotation

import (
	"fmt"
	"slices"
	"strings"

	nodev1 "github.com/chalkos-dev/chalkos/pkg/api/node/v1"
	"github.com/chalkos-dev/chalkos/pkg/pki"
)

// Trusts checks that the entry name in a node's status has exactly the fingerprints in want. If
// issuing is set, it must also be the fingerprint that issues.
func Trusts(st *nodev1.StatusResponse, name string, want []string, issuing string) error {
	for _, t := range st.Trust {
		if t.Name != name {
			continue
		}
		if !sameFingerprints(t.Fingerprints, want) {
			return fmt.Errorf("trusts %d %s values, not the %d of the secrets", len(t.Fingerprints), name, len(want))
		}
		if issuing != "" && t.Issuing != issuing {
			return fmt.Errorf("issues with another %s than the secrets do", name)
		}
		return nil
	}
	return fmt.Errorf("reports no %s", name)
}

// sameFingerprints reports whether a and b contain the same fingerprints, in any order.
func sameFingerprints(a, b []string) bool {
	a, b = slices.Clone(a), slices.Clone(b)
	slices.Sort(a)
	slices.Sort(b)
	return slices.Equal(a, b)
}

// UnitsRestarted checks that none of units is pending in the node's status. A unit is pending if it
// failed, or has not restarted since the files of its granted materials changed. It may then still
// use the old values. A delivery of materials restarts such units.
//
// Call it after a delivery of materials, with the units that are granted those materials. A node
// that already holds the new materials does not count while such a unit still runs with the old
// ones. With nil units, for example when the caller does not know the granted units, it checks
// every pending unit.
//
// It also fails if the status has an error for the materials section, because the node then cannot
// tell which units are pending. The error for pending units is a *PendingUnitsError.
func UnitsRestarted(name string, st *nodev1.StatusResponse, units []string) error {
	for _, e := range st.GetErrors() {
		if e.GetSection() == "materials" {
			return fmt.Errorf("its materials are unknown, so it cannot tell whether its granted units run with them: %s; see chalkctl status %s", e.GetMessage(), name)
		}
	}
	var pending []string
	for _, u := range st.GetMaterials().GetPendingUnits() {
		if units == nil || slices.Contains(units, u) {
			pending = append(pending, u)
		}
	}
	if len(pending) > 0 {
		return &PendingUnitsError{Node: name, Units: pending}
	}
	return nil
}

// PendingUnitsError is returned for a node whose status lists pending units.
type PendingUnitsError struct {
	Node  string
	Units []string
}

func (e *PendingUnitsError) Error() string {
	return fmt.Sprintf("%s failed or did not restart with the delivered materials; check with chalkctl logs %s --unit=%s, see chalkctl status %s", strings.Join(e.Units, ", "), e.Node, e.Units[0], e.Node)
}

// CertificateOf returns the status of the node's certificate with this name.
func CertificateOf(st *nodev1.StatusResponse, name string) *nodev1.CertificateStatus {
	for _, c := range st.Certificates {
		if c.Name == name {
			return c
		}
	}
	return nil
}

// IssuedBy checks that the CA with the fingerprint issuer issued the node's certificate with this
// name.
func IssuedBy(st *nodev1.StatusResponse, name, issuer string) error {
	c := CertificateOf(st, name)
	switch {
	case c == nil:
		return fmt.Errorf("reports no %s certificate", name)
	case c.Issuer != issuer:
		return fmt.Errorf("its %s certificate is not issued by the CA that issues now", name)
	}
	return nil
}

// FingerprintOf returns the fingerprint of a PEM certificate.
func FingerprintOf(certificate string) (string, error) {
	cert, err := pki.ParseCertificate([]byte(certificate))
	if err != nil {
		return "", err
	}
	return pki.Fingerprint(cert.Raw), nil
}
