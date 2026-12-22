package operation

import (
	"cmp"
	"encoding/pem"
	"errors"
	"fmt"
	"slices"

	"github.com/chalkos-dev/chalkos/pkg/clustersecrets"
	"github.com/chalkos-dev/chalkos/pkg/pki"
)

// MaterialVersion records which values of a managed material a run read. Issuer is the fingerprint
// of the value it issues or signs with. Trust has the fingerprints of the trusted values, sorted.
//
// A fingerprint is "sha256:" and the first 12 hex digits of a SHA-256. It covers the DER
// certificate of an x509-ca, or the PKIX DER public key of a signing key. Both are public, so a
// MaterialVersion may go into a status or a file beside the run record.
type MaterialVersion struct {
	Name   string   `json:"name"`
	Issuer string   `json:"issuer"`
	Trust  []string `json:"trust"`
}

// Versions returns the current versions of the named materials in s, sorted by name. Issuer and
// Trust are the issuing and trusted values of clustersecrets.PublicValues.
func Versions(s clustersecrets.Secrets, names []string) ([]MaterialVersion, error) {
	sorted := slices.Compact(slices.Sorted(slices.Values(names)))
	out := make([]MaterialVersion, 0, len(sorted))
	for _, name := range sorted {
		issuing, trusted, err := s.PublicValues(name)
		if err != nil {
			return nil, err
		}
		v := MaterialVersion{Name: name}
		if v.Issuer, err = fingerprint(issuing); err != nil {
			return nil, fmt.Errorf("materials.%s: %w", name, err)
		}
		for _, t := range trusted {
			fp, err := fingerprint(t)
			if err != nil {
				return nil, fmt.Errorf("materials.%s: %w", name, err)
			}
			v.Trust = append(v.Trust, fp)
		}
		slices.Sort(v.Trust)
		v.Trust = slices.Compact(v.Trust)
		out = append(out, v)
	}
	return out, nil
}

// Changed returns the names of the materials in recorded whose version differs in now or is missing
// there. A material that is only in now is ignored, because the output does not derive from it.
func Changed(recorded, now []MaterialVersion) []string {
	var changed []string
	for _, r := range recorded {
		i := slices.IndexFunc(now, func(n MaterialVersion) bool { return n.Name == r.Name })
		if i < 0 || now[i].Issuer != r.Issuer || !slices.Equal(now[i].Trust, r.Trust) {
			changed = append(changed, r.Name)
		}
	}
	slices.Sort(changed)
	return changed
}

// fingerprint returns the short fingerprint of a public value: "sha256:" and the first 12 hex
// digits of the SHA-256. The hash covers a certificate's DER or a public key's PKIX DER.
func fingerprint(v clustersecrets.Value) (string, error) {
	block, _ := pem.Decode([]byte(cmp.Or(v.Certificate, v.PublicKey)))
	if block == nil {
		return "", errors.New("the value holds no PEM certificate or public key")
	}
	return "sha256:" + pki.Fingerprint(block.Bytes)[:12], nil
}
