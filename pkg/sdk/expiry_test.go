package sdk

import (
	"testing"
	"time"

	"github.com/chalkos-dev/chalkos/pkg/clustersecrets"
	"github.com/chalkos-dev/chalkos/pkg/clustersecrets/secretstest"
	"github.com/chalkos-dev/chalkos/pkg/pki"
)

// TestExpiriesOfEveryTarget proves that Expiries reports the cluster CA, the node issuer and each
// target of x509-ca materials, with the renewal window of each. A group appears once, with the CA
// that expires first.
func TestExpiriesOfEveryTarget(t *testing.T) {
	s := secretstest.Cluster(t, "lab", time.Now())
	// The store CA is the first of its group to expire.
	store, err := pki.NewCAFor("store-ca", nil, 0, 2*365*24*time.Hour, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	s.Materials["storeCA"].Current = clustersecrets.Value{Certificate: store.Certificate, Key: store.Key}
	got, err := Expiries(s, secretstest.Declarations())
	if err != nil {
		t.Fatal(err)
	}
	cert := func(pem string) (time.Time, time.Time) {
		c, err := pki.ParseCertificate([]byte(pem))
		if err != nil {
			t.Fatal(err)
		}
		return c.NotAfter, pki.RenewAt(c)
	}
	want := []struct {
		target clustersecrets.Target
		cert   string
	}{
		{clustersecrets.Target{Cluster: "lab", Name: "ca"}, s.CA.Current.Certificate},
		{clustersecrets.Target{Cluster: "lab", Name: "node-issuer"}, secretstest.NodeIssuer(t, s).Certificate},
		{clustersecrets.Target{Cluster: "lab", Name: "cas"}, store.Certificate},
	}
	if len(got) != len(want) {
		t.Fatalf("Expiries = %+v", got)
	}
	for i, w := range want {
		notAfter, renewAt := cert(w.cert)
		if got[i].Target != w.target || !got[i].NotAfter.Equal(notAfter) || !got[i].RenewAt.Equal(renewAt) {
			t.Errorf("Expiries[%d] = %+v, want %v until %v from %v", i, got[i], w.target, notAfter, renewAt)
		}
	}
	if got[0].Due(time.Now()) || !got[0].Due(got[0].RenewAt) {
		t.Error("the cluster CA's rotation is due outside its window")
	}
}
