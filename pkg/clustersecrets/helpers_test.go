package clustersecrets

import (
	"testing"
	"time"

	"github.com/chalkos-dev/chalkos/pkg/materials"
	"github.com/chalkos-dev/chalkos/pkg/pki"
)

var now = time.Date(2026, 10, 6, 12, 0, 0, 0, time.UTC)

// testDeclarations are the materials of a chalktest cluster, the same as secretstest.Declarations:
// four CAs of the group cas, a signing key and a named symmetric key.
func testDeclarations() *materials.Declarations {
	ca := func(commonName string) materials.Material {
		return materials.Material{Type: materials.X509CA, Subject: &materials.Subject{CommonName: commonName}, Algorithm: "ecdsa-p256", Lifetime: "10y", Group: "cas"}
	}
	return &materials.Declarations{
		APIVersion: materials.APIVersion,
		Flavor:     "chalktest",
		Materials: map[string]materials.Material{
			"ca":            ca("chalktest"),
			"proxyCA":       ca("chalktest-proxy"),
			"storeCA":       ca("chalktest-store"),
			"servingCA":     ca("chalktest-serving"),
			"tokenKey":      {Type: materials.SigningKey, Algorithm: "ecdsa-p256"},
			"encryptionKey": {Type: materials.NamedSymmetricKey, Bytes: 32, NameTemplate: "chalkos-{time}"},
		},
	}
}

// addDeclared adds a value generated at now for every declared material.
func addDeclared(t testing.TB, s *Secrets, d *materials.Declarations) {
	t.Helper()
	s.Materials = map[string]*Material{}
	for name, m := range d.Materials {
		v, err := GenerateValue(m, now)
		if err != nil {
			t.Fatal(err)
		}
		s.Materials[name] = &Material{Type: m.Type, Current: v, Declaration: m.Digest()}
	}
}

// generate returns the secrets of the chalktest cluster lab.
func generate(t testing.TB) Secrets {
	t.Helper()
	return generateCluster(t, "lab")
}

// generateCluster returns the secrets of a chalktest cluster with the given name.
func generateCluster(t testing.TB, cluster string) Secrets {
	t.Helper()
	s, err := Generate(cluster, "chalktest", now)
	if err != nil {
		t.Fatal(err)
	}
	addDeclared(t, &s, testDeclarations())
	if err := s.Validate(); err != nil {
		t.Fatal(err)
	}
	return s
}

// labMaterial returns the material with the given name.
func labMaterial(s Secrets, name string) *Material {
	return s.Materials[name]
}

// labNodeIssuer returns the node issuer with its key.
func labNodeIssuer(t testing.TB, s Secrets) pki.CertKey {
	t.Helper()
	return s.NodeIssuer.Current.CertKey()
}

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

func mustDo(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
