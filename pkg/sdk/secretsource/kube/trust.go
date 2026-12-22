package kube

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/chalkos-dev/chalkos/pkg/clustersecrets"
	v1 "github.com/chalkos-dev/chalkos/pkg/fleet/v1alpha1"
	"github.com/chalkos-dev/chalkos/pkg/materials"
	"github.com/chalkos-dev/chalkos/pkg/pki"
	"github.com/chalkos-dev/chalkos/pkg/sdk"
)

// TrustStatus returns the cluster's trust as recorded in its secrets s, for Cluster.status.trust.
// It has the trust generation, the trusted cluster CAs, the lists, the pending revocations, the
// running rotation and the expiries of the issuing CAs. The CAs among the materials come from the
// declarations d of the cluster's images.
//
// Nothing in the status is secret. Empty lists are nil, so that the status equals the one read back
// from the API server.
func TrustStatus(s clustersecrets.Secrets, d *materials.Declarations) (*v1.ClusterTrust, error) {
	fingerprints, err := pki.Fingerprints(s.CABundle())
	if err != nil {
		return nil, err
	}
	rev, err := s.RevocationList()
	if err != nil {
		return nil, err
	}
	ret, err := s.RetiredList()
	if err != nil {
		return nil, err
	}
	expiries, err := sdk.Expiries(s, d)
	if err != nil {
		return nil, err
	}
	t := &v1.ClusterTrust{
		Generation:         int64(s.TrustGeneration),
		CAFingerprints:     fingerprints,
		RevocationsVersion: int64(rev.Version),
	}
	for _, e := range rev.Entries {
		t.Revoked = append(t.Revoked, v1.RevokedName{Name: e.Name, IssuedBefore: metav1.NewTime(e.IssuedBefore), Reason: e.Reason})
	}
	if len(ret.Names) > 0 {
		t.Retired = ret.Names
	}
	for _, p := range s.PendingRevocations {
		t.Pending = append(t.Pending, v1.PendingRevocation{Name: p.Name, Retired: p.Retired, Recorded: metav1.NewTime(p.Recorded)})
	}
	if r := s.Rotation; r != nil {
		t.Rotation = &v1.RecordedRotation{Target: s.RotationTarget().String(), Phase: string(r.Phase), Applied: r.Applied, Begun: metav1.NewTime(r.Begun)}
	}
	for _, e := range expiries {
		t.Expiries = append(t.Expiries, v1.CAExpiry{Target: e.Target.String(), NotAfter: metav1.NewTime(e.NotAfter), RenewAt: metav1.NewTime(e.RenewAt)})
	}
	return t, nil
}
