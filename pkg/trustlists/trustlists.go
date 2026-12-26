// The comments // --8<-- mark the section the docs include.

// Package trustlists has the signed revocation list and the signed list of retired names. The
// secrets file has these lists, and a node keeps them in trust.json. chalkd and the cluster
// registry use this package to refuse certificates by them.
package trustlists

import (
	"bytes"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"github.com/chalkos-dev/chalkos/pkg/pki"
)

// Revocation refuses all node and client certificates of Name that were issued before IssuedBefore,
// according to pki.IssuedAt. Certificates issued later are valid, so a node that is reinstalled
// with the same name works again.
type Revocation struct {
	Name         string    `json:"name"`
	IssuedBefore time.Time `json:"issuedBefore"`
	Reason       string    `json:"reason,omitempty"`
}

// Revocations is the revocation list.
type Revocations struct {
	Version uint64       `json:"version"`
	Entries []Revocation `json:"entries"`
}

// Retired is the list of names for which certificates can never be issued again.
type Retired struct {
	Version uint64   `json:"version"`
	Names   []string `json:"names"`
}

// SignedList is a list in the form in which the secrets file has it and nodes receive it. It has
// the JSON of the list and the cluster CA's signature over those bytes.
type SignedList struct {
	Version   uint64 `json:"version"`
	List      []byte `json:"list"`
	Signature []byte `json:"signature"`
}

// File is the content of trust.json: the cluster, its node issuers, the trust generation and the
// node's lists. The lists keep their signatures, so that every reader of the file verifies them
// again.
type File struct {
	Cluster     string      `json:"cluster"`
	NodeIssuer  string      `json:"nodeIssuer"`
	Generation  uint64      `json:"generation,omitempty"`
	Revocations *SignedList `json:"revocations,omitempty"`
	Retired     *SignedList `json:"retired,omitempty"`
	// CrossSigned is the new cluster CA cross-signed by the old one, in PEM. It is set during a
	// rotation of the cluster CA, until the rotation finishes.
	CrossSigned string `json:"crossSigned,omitempty"`
}

// Lists are the verified and decoded revocation list and list of retired names. A list that was not
// given is empty and has version zero.
type Lists struct {
	Revocations Revocations
	Retired     Retired
}

// Verify checks both lists' signatures against the cluster CAs and decodes them.
func Verify(revocations, retired *SignedList, clusterCAs []*x509.Certificate) (Lists, error) {
	var l Lists
	if err := verify("revocations", revocations, clusterCAs, &l.Revocations, &l.Revocations.Version); err != nil {
		return Lists{}, err
	}
	if err := verify("retired", retired, clusterCAs, &l.Retired, &l.Retired.Version); err != nil {
		return Lists{}, err
	}
	return l, nil
}

// verify checks a list's signature against the cluster CAs and decodes the list into v. The version
// in the list must be the one in l. If l is nil, v is not changed.
func verify(kind string, l *SignedList, clusterCAs []*x509.Certificate, v any, version *uint64) error {
	if l == nil {
		return nil
	}
	if err := pki.VerifyList(clusterCAs, l.List, l.Signature); err != nil {
		return fmt.Errorf("%s v%d: %w", kind, l.Version, err)
	}
	d := json.NewDecoder(bytes.NewReader(l.List))
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		return fmt.Errorf("%s v%d: parse the list: %w", kind, l.Version, err)
	}
	if *version != l.Version {
		return fmt.Errorf("%s v%d: the list says it is version %d", kind, l.Version, *version)
	}
	return nil
}

// IsRetired reports whether name is retired.
func (l Lists) IsRetired(name string) bool { return slices.Contains(l.Retired.Names, name) }

// Cutoff returns the time before which certificates of name are revoked, if there is one.
func (l Lists) Cutoff(name string) (time.Time, bool) {
	i := slices.IndexFunc(l.Revocations.Entries, func(e Revocation) bool { return e.Name == name })
	if i < 0 {
		return time.Time{}, false
	}
	return l.Revocations.Entries[i].IssuedBefore, true
}

// --8<-- [start:refuses]

// Refuses returns an error if the lists refuse a certificate. This is the case if the common name
// of its subject is retired, or if it was issued before that name's cutoff.
func (l Lists) Refuses(cert *x509.Certificate) error {
	name := cert.Subject.CommonName
	if l.IsRetired(name) {
		return fmt.Errorf("%s is retired (retired v%d)", name, l.Retired.Version)
	}
	if cutoff, ok := l.Cutoff(name); ok {
		if issued := pki.IssuedAt(cert); issued.Before(cutoff) {
			return fmt.Errorf("issued %s, before the cutoff %s (revocations v%d)",
				issued.UTC().Format(time.RFC3339), cutoff.UTC().Format(time.RFC3339), l.Revocations.Version)
		}
	}
	return nil
}

// --8<-- [end:refuses]
