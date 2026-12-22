package sdk

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/chalkos-dev/chalkos/pkg/clustersecrets"
	"github.com/chalkos-dev/chalkos/pkg/materials"
	"github.com/chalkos-dev/chalkos/pkg/pki"
)

// Expiry says when the CA of a rotation target expires. Its rotation is due from RenewAt, two
// thirds into the CA's lifetime, as pki.RenewAt computes it. For a group, the CA that expires first
// counts.
type Expiry struct {
	Target   clustersecrets.Target
	NotAfter time.Time
	RenewAt  time.Time
}

// Due reports whether the rotation is due at now.
func (e Expiry) Due(now time.Time) bool { return !now.Before(e.RenewAt) }

// Expiries returns when the cluster's issuing CAs expire. It uses only the secrets and d, the
// declarations of the cluster's images. The cluster CA comes first, then the node issuer, then the
// targets of x509-ca materials in order of their names. A group appears once, with the CA that
// expires first. During a rotation only the CA that currently issues counts. The other accepted
// certificate never outlives the rotation.
func Expiries(s clustersecrets.Secrets, d *materials.Declarations) ([]Expiry, error) {
	cluster := s.Cluster
	var list []Expiry
	add := func(t clustersecrets.Target, certificate string) error {
		cert, err := pki.ParseCertificate([]byte(certificate))
		if err != nil {
			return fmt.Errorf("%s: %w", t, err)
		}
		e := Expiry{Target: t, NotAfter: cert.NotAfter, RenewAt: pki.RenewAt(cert)}
		if i := slices.IndexFunc(list, func(x Expiry) bool { return x.Target == t }); i >= 0 {
			if e.NotAfter.Before(list[i].NotAfter) {
				list[i] = e
			}
			return nil
		}
		list = append(list, e)
		return nil
	}
	if err := add(clustersecrets.Target{Cluster: cluster, Name: clustersecrets.TargetCA}, s.CA.Current.Certificate); err != nil {
		return nil, err
	}
	if err := add(clustersecrets.Target{Cluster: cluster, Name: clustersecrets.TargetNodeIssuer}, s.NodeIssuer.Current.Certificate); err != nil {
		return nil, err
	}
	if d == nil {
		return list, nil
	}
	for _, name := range slices.Sorted(maps.Keys(d.Materials)) {
		m, have := d.Materials[name], s.Materials[name]
		if m.Type != materials.X509CA || have == nil || have.Type != materials.X509CA {
			continue
		}
		target := name
		if m.Group != "" {
			target = m.Group
		}
		if err := add(clustersecrets.Target{Cluster: cluster, Name: target}, have.Current.Certificate); err != nil {
			return nil, err
		}
	}
	slices.SortStableFunc(list[2:], func(a, b Expiry) int { return cmp.Compare(a.Target.Name, b.Target.Name) })
	return list, nil
}
