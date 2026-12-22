package clustersecrets

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/chalkos-dev/chalkos/pkg/pki"
	"github.com/chalkos-dev/chalkos/pkg/trustlists"
)

// The list types come from trustlists, which chalkd and the cluster registry use to refuse
// certificates.
type (
	Revocation  = trustlists.Revocation
	Revocations = trustlists.Revocations
	Retired     = trustlists.Retired
	SignedList  = trustlists.SignedList
)

// startLists sets the first trust generation of a new secrets file and two empty lists of version
// one, signed with its cluster CA.
func (s *Secrets) startLists() error {
	s.TrustGeneration = 1
	if err := s.signRevocations(Revocations{Version: 1}); err != nil {
		return err
	}
	return s.signRetired(Retired{Version: 1})
}

// raiseTrust increases the trust generation because what nodes trust or refuse has changed.
func (s *Secrets) raiseTrust() { s.TrustGeneration++ }

func (s *Secrets) signRevocations(r Revocations) error {
	if r.Entries == nil {
		r.Entries = []Revocation{}
	}
	slices.SortFunc(r.Entries, func(a, b Revocation) int { return strings.Compare(a.Name, b.Name) })
	list, err := s.sign(r.Version, r)
	if err != nil {
		return fmt.Errorf("revocations: %w", err)
	}
	s.Revocations = list
	return nil
}

func (s *Secrets) signRetired(r Retired) error {
	if r.Names == nil {
		r.Names = []string{}
	}
	slices.Sort(r.Names)
	list, err := s.sign(r.Version, r)
	if err != nil {
		return fmt.Errorf("retired: %w", err)
	}
	s.Retired = list
	return nil
}

func (s Secrets) sign(version uint64, v any) (SignedList, error) {
	data, err := json.Marshal(v)
	if err != nil {
		return SignedList{}, err
	}
	sig, err := pki.SignList(s.CA.Current.CertKey(), data)
	if err != nil {
		return SignedList{}, err
	}
	return SignedList{Version: version, List: data, Signature: sig}, nil
}

// resignLists signs both lists again with the current cluster CA. The switch of a cluster CA
// rotation needs this.
func (s *Secrets) resignLists() error {
	rev, err := s.RevocationList()
	if err != nil {
		return err
	}
	ret, err := s.RetiredList()
	if err != nil {
		return err
	}
	if err := s.signRevocations(rev); err != nil {
		return err
	}
	return s.signRetired(ret)
}

// RevocationList decodes the revocation list.
func (s Secrets) RevocationList() (Revocations, error) {
	var r Revocations
	if err := decodeList(s.Revocations, &r, &r.Version); err != nil {
		return Revocations{}, fmt.Errorf("revocations: %w", err)
	}
	return r, nil
}

// RetiredList decodes the list of retired names.
func (s Secrets) RetiredList() (Retired, error) {
	var r Retired
	if err := decodeList(s.Retired, &r, &r.Version); err != nil {
		return Retired{}, fmt.Errorf("retired: %w", err)
	}
	return r, nil
}

func decodeList(l SignedList, v any, version *uint64) error {
	d := json.NewDecoder(bytes.NewReader(l.List))
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		return fmt.Errorf("parse the list: %w", err)
	}
	if *version != l.Version {
		return fmt.Errorf("the list is version %d, but is kept as version %d", *version, l.Version)
	}
	return nil
}

// validateLists checks the trust generation, which starts at 1 in every file, and that both lists
// decode and are signed by a cluster CA that the nodes trust.
func (s Secrets) validateLists() error {
	if s.TrustGeneration == 0 {
		return errors.New("trustGeneration is missing")
	}
	cas, err := pki.ParseBundle(s.CABundle())
	if err != nil {
		return fmt.Errorf("the cluster CAs: %w", err)
	}
	rev, err := s.RevocationList()
	if err != nil {
		return err
	}
	if err := pki.VerifyList(cas, s.Revocations.List, s.Revocations.Signature); err != nil {
		return fmt.Errorf("revocations: %w", err)
	}
	for _, e := range rev.Entries {
		if e.Name == "" || e.IssuedBefore.IsZero() {
			return errors.New("revocations: an entry needs a name and issuedBefore")
		}
	}
	if _, err := s.RetiredList(); err != nil {
		return err
	}
	if err := pki.VerifyList(cas, s.Retired.List, s.Retired.Signature); err != nil {
		return fmt.Errorf("retired: %w", err)
	}
	return nil
}

// Revoke refuses all certificates of name issued until now. It sets the name's cutoff in the
// revocation list, raises the list's version and the trust generation, and signs the list again.
//
// Issue times have a resolution of one second. The cutoff is therefore the start of the next
// second, so a certificate issued within the current second is refused too. A later cutoff is kept.
// MoveCutoff sets one after a certificate was handed to the revoked node, and that certificate must
// stay refused.
func (s *Secrets) Revoke(name, reason string, now time.Time) (Revocation, error) {
	if name == "" {
		return Revocation{}, errors.New("revoke: name a node or client")
	}
	cutoff := now.UTC().Truncate(time.Second).Add(time.Second)
	if held, ok := s.CutoffOf(name); ok && held.After(cutoff) {
		cutoff = held
	}
	return s.setCutoff(Revocation{Name: name, IssuedBefore: cutoff, Reason: reason})
}

// MoveCutoff moves the cutoff of a revoked name past a certificate issued at issued and keeps its
// reason. A revoked node that is handed a certificate then stays revoked. A name without a cutoff
// gets none.
func (s *Secrets) MoveCutoff(name string, issued time.Time) (Revocation, bool, error) {
	cutoff, ok := s.CutoffOf(name)
	if !ok || cutoff.After(issued) {
		return Revocation{}, false, nil
	}
	rev, err := s.RevocationList()
	if err != nil {
		return Revocation{}, false, err
	}
	i := slices.IndexFunc(rev.Entries, func(e Revocation) bool { return e.Name == name })
	e := rev.Entries[i]
	e.IssuedBefore = issued.UTC().Truncate(time.Second).Add(time.Second)
	e, err = s.setCutoff(e)
	return e, err == nil, err
}

func (s *Secrets) setCutoff(e Revocation) (Revocation, error) {
	rev, err := s.RevocationList()
	if err != nil {
		return Revocation{}, err
	}
	rev.Entries = slices.DeleteFunc(rev.Entries, func(x Revocation) bool { return x.Name == e.Name })
	rev.Entries = append(rev.Entries, e)
	rev.Version++
	if err := s.signRevocations(rev); err != nil {
		return Revocation{}, err
	}
	s.raiseTrust()
	return e, nil
}

// Retire adds name to the retired names, for which no certificate is ever issued again. It does
// nothing if name is already retired.
func (s *Secrets) Retire(name string) (changed bool, err error) {
	if name == "" {
		return false, errors.New("retire: name a node")
	}
	ret, err := s.RetiredList()
	if err != nil {
		return false, err
	}
	if slices.Contains(ret.Names, name) {
		return false, nil
	}
	ret.Names = append(ret.Names, name)
	ret.Version++
	if err := s.signRetired(ret); err != nil {
		return false, err
	}
	s.raiseTrust()
	return true, nil
}

// Unrevoke removes name's cutoff. It refuses a retired name.
func (s *Secrets) Unrevoke(name string) error {
	if s.IsRetired(name) {
		return fmt.Errorf("%s is retired, and retired names can't be restored; a replacement node needs a new name", name)
	}
	rev, err := s.RevocationList()
	if err != nil {
		return err
	}
	n := len(rev.Entries)
	rev.Entries = slices.DeleteFunc(rev.Entries, func(e Revocation) bool { return e.Name == name })
	if len(rev.Entries) == n {
		return fmt.Errorf("%s is not revoked", name)
	}
	rev.Version++
	if err := s.signRevocations(rev); err != nil {
		return err
	}
	s.raiseTrust()
	return nil
}

// Lifetime is a duration that the secrets file stores in Go's format, such as "17520h0m0s".
type Lifetime time.Duration

func (l Lifetime) MarshalJSON() ([]byte, error) { return json.Marshal(time.Duration(l).String()) }

func (l *Lifetime) UnmarshalJSON(data []byte) error {
	var s string
	if err := json.Unmarshal(data, &s); err != nil {
		return err
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		return err
	}
	*l = Lifetime(d)
	return nil
}

// RaiseClientLifetime records ttl as the longest client lifetime if it is longer than the recorded
// one, and reports whether it was.
func (s *Secrets) RaiseClientLifetime(ttl time.Duration) bool {
	if ttl <= time.Duration(s.LongestClientLifetime) {
		return false
	}
	s.LongestClientLifetime = Lifetime(ttl)
	return true
}

// CutoffLifetime returns how long a revocation cutoff must be kept. This is the longest lifetime of
// any certificate: that of a node certificate, or that of the longest-lived client certificate
// issued if it is longer.
func (s *Secrets) CutoffLifetime() time.Duration {
	return max(pki.LeafValidity, time.Duration(s.LongestClientLifetime))
}

// PruneRevocations removes the cutoffs that are older than CutoffLifetime at now, because every
// certificate they refuse has expired. It keeps entries with a pending revocation. Retired names
// are never pruned.
func (s *Secrets) PruneRevocations(now time.Time) (pruned []string, err error) {
	rev, err := s.RevocationList()
	if err != nil {
		return nil, err
	}
	pending := s.pendingNames()
	lifetime := s.CutoffLifetime()
	rev.Entries = slices.DeleteFunc(rev.Entries, func(e Revocation) bool {
		if pending[e.Name] || !e.IssuedBefore.Add(lifetime).Before(now) {
			return false
		}
		pruned = append(pruned, e.Name)
		return true
	})
	if len(pruned) == 0 {
		return nil, nil
	}
	rev.Version++
	if err := s.signRevocations(rev); err != nil {
		return nil, err
	}
	s.raiseTrust()
	return pruned, nil
}

// IsRetired reports whether name is retired.
func (s Secrets) IsRetired(name string) bool {
	ret, err := s.RetiredList()
	return err == nil && slices.Contains(ret.Names, name)
}

// CutoffOf returns name's cutoff. Certificates issued before it are refused.
func (s Secrets) CutoffOf(name string) (time.Time, bool) {
	rev, err := s.RevocationList()
	if err != nil {
		return time.Time{}, false
	}
	for _, e := range rev.Entries {
		if e.Name == name {
			return e.IssuedBefore, true
		}
	}
	return time.Time{}, false
}
