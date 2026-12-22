// Package pkitest issues CAs of a cluster for tests.
package pkitest

import (
	"testing"
	"time"

	"github.com/chalkos-dev/chalkos/pkg/pki"
)

// NodeIssuer returns a new node issuer of the cluster lab, valid from now. It is issued by a new
// cluster CA of lab.
func NodeIssuer(t testing.TB, now time.Time) pki.CertKey {
	t.Helper()
	clusterCA, err := pki.NewClusterCA("lab", now)
	if err != nil {
		t.Fatal(err)
	}
	nodeIssuer, err := pki.NewNodeIssuer(clusterCA, "lab", now)
	if err != nil {
		t.Fatal(err)
	}
	return nodeIssuer
}
