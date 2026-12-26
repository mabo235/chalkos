package clustersecrets

import (
	"crypto/ed25519"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/chalkos-dev/chalkos/pkg/materials"
	"github.com/chalkos-dev/chalkos/pkg/pki"
)

// roundTrip encodes the secrets and reads them back, like chalkctl between two phases.
func roundTrip(t *testing.T, s Secrets) Secrets {
	t.Helper()
	data, err := s.Encode()
	if err != nil {
		t.Fatal(err)
	}
	read, err := Read(data, noIdentities)
	if err != nil {
		t.Fatal(err)
	}
	return read
}

// trusted returns the values of each kind that the nodes of the cluster lab trust, with the issuing
// value first. Certificates and public keys are given as fingerprints, named keys by name.
func trusted(t *testing.T, s Secrets, kind string) []string {
	t.Helper()
	effective := func(name string) Material {
		m, err := s.Effective(name)
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	var out []string
	certs := func(bundles ...string) {
		for _, b := range bundles {
			fps, err := pki.Fingerprints(b)
			if err != nil {
				t.Fatal(err)
			}
			out = append(out, fps...)
		}
	}
	switch kind {
	case TargetCA:
		certs(s.CABundle())
	case TargetNodeIssuer:
		bundle, err := s.NodeIssuerBundle()
		if err != nil {
			t.Fatal(err)
		}
		certs(bundle)
	case "cas":
		for _, name := range []string{"ca", "proxyCA", "servingCA", "storeCA"} {
			m := effective(name)
			var accepted []string
			for _, a := range m.Accepted {
				accepted = append(accepted, a.Certificate)
			}
			certs(trustBundle(m.Current.CertKey(), accepted))
		}
	case "tokenKey":
		m := effective("tokenKey")
		current, err := publicOf(m.Type, m.Current)
		if err != nil {
			t.Fatal(err)
		}
		for _, v := range append([]Value{current}, m.Accepted...) {
			fp, err := pki.PublicKeyFingerprint(v.PublicKey)
			if err != nil {
				t.Fatal(err)
			}
			out = append(out, fp)
		}
	case "encryptionKey":
		m := effective("encryptionKey")
		for _, v := range append([]Value{m.Current}, m.Accepted...) {
			out = append(out, v.Name)
		}
	}
	return out
}

// targets are the targets that the phase tests rotate, with their clusters.
var targets = []struct{ name, cluster string }{
	{TargetCA, "lab"}, {TargetNodeIssuer, "lab"}, {"cas", "lab"}, {"tokenKey", "lab"}, {"encryptionKey", "lab"},
}

// begin starts a rotation of the target in s, with the chalktest declarations for lab.
func begin(s *Secrets, name, cluster string, at time.Time) error {
	return s.BeginRotation(Target{Cluster: cluster, Name: name}, testDeclarations(), at)
}

// TestRotationPhases runs each target through its phases. Accept adds the new value after the
// issuing one. Switch makes the new value issue and accepts the old one. Finish removes the old
// one. Everything else in the file stays the same.
func TestRotationPhases(t *testing.T) {
	for _, tc := range targets {
		kind, cluster := tc.name, tc.cluster
		t.Run(kind, func(t *testing.T) {
			s := generate(t)
			before := trusted(t, s, kind)
			if len(before) == 0 || (kind != "cas" && len(before) != 1) {
				t.Fatalf("trusted before: %v", before)
			}
			others := map[string][]string{}
			for _, o := range targets {
				if o.name != kind {
					others[o.name] = trusted(t, s, o.name)
				}
			}
			if err := begin(&s, kind, cluster, now); err != nil {
				t.Fatal(err)
			}
			s = roundTrip(t, s)
			if r := s.Rotation; r == nil || r.Target != kind {
				t.Fatalf("the record is %v", r)
			}
			accepting := trusted(t, s, kind)
			old := len(before)
			if len(accepting) != 2*old || !slices.Equal(accepting[:old], firstOfEach(before, kind)) && kind != "cas" {
				t.Fatalf("trusted while accepting: %v, want %v followed by the new values", accepting, before)
			}
			r := s.Rotation
			if r.Phase != PhaseAccept || r.Applied {
				t.Fatalf("rotation %v, want the accept phase, not applied", r)
			}
			// The issuing values change only at the switch.
			if !slices.Equal(firstOfEach(accepting, kind), firstOfEach(before, kind)) {
				t.Errorf("the accept phase changed the issuing value")
			}
			if err := s.SwitchRotation(); err == nil {
				t.Fatal("switched before every node applied the accept phase")
			}
			if err := s.RecordApplied(now); err != nil {
				t.Fatal(err)
			}
			if err := s.SwitchRotation(); err != nil {
				t.Fatal(err)
			}
			s = roundTrip(t, s)
			switched := trusted(t, s, kind)
			if !sameSet(switched, accepting) || slices.Equal(firstOfEach(switched, kind), firstOfEach(before, kind)) {
				t.Errorf("trusted after the switch: %v, want the same values as %v with the new one issuing", switched, accepting)
			}
			if r := s.Rotation; !r.Switched.IsZero() {
				t.Errorf("rotation after the switch: switched %v", r.Switched)
			}
			if err := s.FinishRotation(); err == nil {
				t.Fatal("finished before the refresh")
			}
			// Switched must be the time at which every node had applied the switch.
			later := now.Add(time.Minute)
			if err := s.RecordApplied(later); err != nil {
				t.Fatal(err)
			}
			if !s.Rotation.Switched.Equal(later) {
				t.Errorf("the switch applied at %v is recorded at %v", later, s.Rotation.Switched)
			}
			if err := s.RefreshRotation(); err != nil {
				t.Fatal(err)
			}
			if err := s.FinishRotation(); err == nil {
				t.Fatal("finished before every node applied the refresh")
			}
			if err := s.RecordApplied(later.Add(time.Hour)); err != nil {
				t.Fatal(err)
			}
			if !s.Rotation.Switched.Equal(later) {
				t.Errorf("the refresh applied moved the switch to %v", s.Rotation.Switched)
			}
			// Sending the switch to a node in the refresh phase moves Switched. The finish then
			// waits until the refresh is recorded as applied again.
			if err := s.MarkLateSwitch(); err != nil {
				t.Fatal(err)
			}
			s = roundTrip(t, s)
			if err := s.FinishRotation(); err == nil {
				t.Fatal("finished while a late switch was not recorded")
			}
			if err := s.RecordApplied(later.Add(2 * time.Hour)); err != nil || !s.Rotation.Switched.Equal(later.Add(2*time.Hour)) || s.Rotation.LateSwitch {
				t.Errorf("the refresh applied after a late switch: %v; %v", err, s.Rotation)
			}
			if err := s.FinishRotation(); err != nil {
				t.Fatal(err)
			}
			if err := s.MarkLateSwitch(); err == nil {
				t.Error("marked a late switch at the finish")
			}
			s = roundTrip(t, s)
			finished := trusted(t, s, kind)
			// After the finish the old node issuer is still accepted, so that a node that missed
			// the refresh can be reached. EndRotation removes it.
			if kind == TargetNodeIssuer {
				finished = finished[:1]
			}
			if !slices.Equal(finished, firstOfEach(switched, kind)) {
				t.Errorf("trusted after the finish: %v, want only the new values %v", finished, firstOfEach(switched, kind))
			}
			if err := s.EndRotation(); err == nil {
				t.Fatal("ended before every node applied the finish")
			}
			if err := s.RecordApplied(later); err != nil {
				t.Fatal(err)
			}
			if err := s.EndRotation(); err != nil {
				t.Fatal(err)
			}
			s = roundTrip(t, s)
			if r := s.Rotation; r != nil || !slices.Equal(trusted(t, s, kind), finished) {
				t.Errorf("after the rotation: %v, trusted %v", r, trusted(t, s, kind))
			}
			for k, want := range others {
				// A rotation of the cluster CA re-signs the node issuer with the same key.
				if kind == TargetCA && k == TargetNodeIssuer {
					continue
				}
				if got := trusted(t, s, k); !slices.Equal(got, want) {
					t.Errorf("rotating %s changed %s: %v, want %v", kind, k, got, want)
				}
			}
		})
	}
}

// TestBeginRotationOfAGroup checks that a group's rotation records a next value for each of its
// materials and changes nothing else.
func TestBeginRotationOfAGroup(t *testing.T) {
	s := generate(t)
	tokenKey, _ := json.Marshal(s.Materials["tokenKey"])
	if err := begin(&s, "cas", "lab", now); err != nil {
		t.Fatal(err)
	}
	r := s.Rotation
	want := Rotation{Target: "cas", Materials: []string{"ca", "proxyCA", "servingCA", "storeCA"}, Phase: PhaseAccept, Begun: now}
	if r == nil || r.Target != want.Target || !slices.Equal(r.Materials, want.Materials) || r.Phase != want.Phase || !r.Begun.Equal(now) {
		t.Fatalf("the record is %v %v, want %v %v", r, r.Materials, want, want.Materials)
	}
	for name, m := range s.Materials {
		if slices.Contains(want.Materials, name) != (m.Next != nil) {
			t.Errorf("material %s: next %v", name, m.Next)
		}
		if m.Next != nil && (m.Next.Key == "" || pki.ValidateCA(m.Next.CertKey()) != nil) {
			t.Errorf("material %s: the next value is no CA with its key", name)
		}
	}
	if after, _ := json.Marshal(s.Materials["tokenKey"]); string(after) != string(tokenKey) {
		t.Error("rotating cas changed tokenKey")
	}
}

// TestBeginRotationAdoptsTheDeclaration checks that the next value is generated from the current
// declaration and that the material gets its digest.
func TestBeginRotationAdoptsTheDeclaration(t *testing.T) {
	s := generate(t)
	d := testDeclarations()
	ca := d.Materials["ca"]
	ca.Subject = &materials.Subject{CommonName: "chalktest-lab"}
	ca.Lifetime = "5y"
	d.Materials["ca"] = ca
	if adopt := s.Adopt(d); len(adopt) != 1 || adopt[0].Material != "ca" {
		t.Fatalf("Adopt = %v, want ca", adopt)
	}
	if err := s.BeginRotation(Target{Cluster: "lab", Name: "cas"}, d, now); err != nil {
		t.Fatal(err)
	}
	cert, _, err := s.Materials["ca"].Next.CertKey().Parse()
	if err != nil {
		t.Fatal(err)
	}
	if cert.Subject.CommonName != "chalktest-lab" || cert.NotAfter.Sub(pki.IssuedAt(cert)) != 5*365*24*time.Hour {
		t.Errorf("the next CA is %s for %v", cert.Subject, cert.NotAfter.Sub(pki.IssuedAt(cert)))
	}
	if err := s.RecordApplied(now); err != nil {
		t.Fatal(err)
	}
	if err := s.SwitchRotation(); err != nil {
		t.Fatal(err)
	}
	if got := s.Materials["ca"].Declaration; got != ca.Digest() {
		t.Errorf("the declaration is %s, want %s", got, ca.Digest())
	}
	if adopt := s.Adopt(d); len(adopt) != 0 {
		t.Errorf("after the switch Adopt = %v", adopt)
	}
}

func TestBeginRotationRefusesAChangedType(t *testing.T) {
	s := generate(t)
	d := &materials.Declarations{Materials: map[string]materials.Material{"k": {Type: materials.Random, Bytes: 16}}}
	addDeclared(t, &s, d)
	d.Materials["k"] = materials.Material{Type: materials.SigningKey, Algorithm: "ed25519"}
	err := s.BeginRotation(Target{Cluster: "lab", Name: "k"}, d, now)
	if want := "material lab/k is a random in the secrets file and a signing-key in the image's declarations; declare it under a new name"; err == nil || err.Error() != want {
		t.Errorf("BeginRotation = %v, want %q", err, want)
	}
}

// TestBeginRotationGeneratesEachType checks that a next value can be generated for each type.
func TestBeginRotationGeneratesEachType(t *testing.T) {
	s := generate(t)
	d := &materials.Declarations{Materials: map[string]materials.Material{
		"sign":  {Type: materials.SigningKey, Algorithm: "ed25519"},
		"named": {Type: materials.NamedSymmetricKey, Bytes: 16, NameTemplate: "k-{time}"},
		"value": {Type: materials.Random, Bytes: 24},
	}}
	addDeclared(t, &s, d)
	later := now.Add(time.Hour)
	for _, name := range []string{"sign", "named", "value"} {
		if err := s.BeginRotation(Target{Cluster: "lab", Name: name}, d, later); err != nil {
			t.Fatal(err)
		}
		next := *s.Materials[name].Next
		switch name {
		case "sign":
			key, err := parsePrivateKey(next.Key)
			if _, ok := key.(ed25519.PrivateKey); err != nil || !ok {
				t.Errorf("the next signing key is %T, %v", key, err)
			}
		case "named":
			if next.Name != KeyName("k-{time}", later) {
				t.Errorf("the next key is named %s", next.Name)
			}
		case "value":
			if len(next.Value) != 24 {
				t.Errorf("the next value has %d bytes", len(next.Value))
			}
		}
		for _, step := range []func() error{
			func() error { return s.RecordApplied(later) }, func() error { return s.SwitchRotation() },
			func() error { return s.RecordApplied(later) }, func() error { return s.RefreshRotation() },
			func() error { return s.RecordApplied(later) }, func() error { return s.FinishRotation() },
			func() error { return s.RecordApplied(later) }, func() error { return s.EndRotation() },
		} {
			if err := step(); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// TestOneRotationPerCluster checks that a second rotation is refused with an error that names the
// one in progress.
func TestOneRotationPerCluster(t *testing.T) {
	s := generate(t)
	if err := begin(&s, "cas", "lab", now); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"tokenKey", TargetNodeIssuer, TargetCA} {
		err := begin(&s, name, "lab", now)
		var runs *ErrRotationRuns
		if !errors.As(err, &runs) || runs.Target != (Target{"lab", "cas"}) || err.Error() != "rotation lab/cas is in its accept phase; finish it first" {
			t.Errorf("a rotation of %s while lab/cas runs: %v", name, err)
		}
	}
}

func TestBeginRotationRefusals(t *testing.T) {
	s := generate(t)
	if err := begin(&s, "cas", "edge", now); err == nil || err.Error() != "the secrets file is cluster lab's, not edge's" {
		t.Errorf("BeginRotation of another cluster = %v", err)
	}
	if err := s.BeginRotation(Target{Cluster: "lab", Name: "cas"}, nil, now); err == nil || !strings.Contains(err.Error(), "declare no materials") {
		t.Errorf("BeginRotation of a group without declarations = %v", err)
	}
	if s.Rotation != nil {
		t.Error("a refused rotation is recorded")
	}
}

// TestRotateNodeIssuer runs the node issuer through its phases. The new one is stored as next and
// accepted besides the old one until the switch, when it starts to issue. The cluster CA stays the
// same.
func TestRotateNodeIssuer(t *testing.T) {
	s := generate(t)
	before, err := s.Clone()
	if err != nil {
		t.Fatal(err)
	}
	if err := begin(&s, TargetNodeIssuer, "lab", now); err != nil {
		t.Fatal(err)
	}
	s = roundTrip(t, s)
	n := s.NodeIssuer.Next
	if n == nil || labNodeIssuer(t, s) != labNodeIssuer(t, before) || s.CA.Next != nil || len(s.NodeIssuer.Accepted) != 0 {
		t.Fatalf("after the start: next %v, node issuer changed %v", n, labNodeIssuer(t, s) != labNodeIssuer(t, before))
	}
	if err := pki.ValidateNodeIssuer(n.CertKey(), s.CA.Current.Certificate); err != nil {
		t.Errorf("the new node issuer: %v", err)
	}
	next := n.CertKey()
	mustDo(t, s.RecordApplied(now))
	mustDo(t, s.SwitchRotation())
	s = roundTrip(t, s)
	if labNodeIssuer(t, s) != next || s.NodeIssuer.Next != nil {
		t.Fatal("after the switch the new node issuer does not issue")
	}
	if acc := s.NodeIssuer.Accepted; len(acc) != 1 || acc[0].Certificate != labNodeIssuer(t, before).Certificate {
		t.Errorf("after the switch the cluster accepts %v, want the old node issuer", acc)
	}
	for _, step := range []func() error{
		func() error { return s.RecordApplied(now) }, s.RefreshRotation,
		func() error { return s.RecordApplied(now) }, s.FinishRotation,
		func() error { return s.RecordApplied(now) }, s.EndRotation,
	} {
		mustDo(t, step())
	}
	s = roundTrip(t, s)
	if s.Rotation != nil || s.CA.Current.CertKey() != before.CA.Current.CertKey() || labMaterial(s, "ca").Current.CertKey() != labMaterial(before, "ca").Current.CertKey() || labNodeIssuer(t, s) != next || len(s.NodeIssuer.Accepted) != 0 {
		t.Errorf("after the rotation: %v", s.Rotation)
	}
}

// firstOfEach returns the issuing values. For the group cas these are the first values of each of
// its four bundles, which all have the same length. For the others it is the first value.
func firstOfEach(values []string, kind string) []string {
	if kind != "cas" {
		return values[:1]
	}
	n := len(values) / 4
	return []string{values[0], values[n], values[2*n], values[3*n]}
}

func sameSet(a, b []string) bool {
	a, b = slices.Clone(a), slices.Clone(b)
	slices.Sort(a)
	slices.Sort(b)
	return slices.Equal(a, b)
}

// A rotation of the cluster CA starts with a new CA and a node issuer re-signed by it with the same
// key. At the switch, the new CA starts to issue and signs the lists, and the old one is still
// accepted. The finish removes the old one.
func TestRotateTheClusterCA(t *testing.T) {
	s := generate(t)
	oldCA, oldIssuerKey := s.CA.Current.Certificate, s.NodeIssuer.Current.Key
	issued, err := pki.IssueNode(labNodeIssuer(t, s), pki.NodeNames{CommonName: "w1"}, now)
	if err != nil {
		t.Fatal(err)
	}
	mustDo(t, s.BeginRotation(Target{Cluster: "lab", Name: TargetCA}, nil, now))
	s = roundTrip(t, s)
	if s.CA.Next == nil || s.NodeIssuer.Next == nil || s.NodeIssuer.Next.Key != oldIssuerKey {
		t.Fatalf("accept: CA.Next %v, NodeIssuer.Next %v", s.CA.Next, s.NodeIssuer.Next)
	}
	newCA := s.CA.Next.Certificate
	// The old cluster CA cross-signs the new one from the accept phase until the finish.
	checkCross := func(phase Phase) {
		t.Helper()
		cross, err := pki.ParseOneCertificate(s.CrossSigned())
		if err != nil {
			t.Fatalf("%s: the cross certificate: %v", phase, err)
		}
		if err := pki.CheckCrossSigned(cross, must(pki.ParseCertificate([]byte(newCA))), must(pki.ParseCertificate([]byte(oldCA)))); err != nil {
			t.Errorf("%s: %v", phase, err)
		}
	}
	checkCross(PhaseAccept)
	if got := len(must(pki.ParseBundle(s.CABundle()))); got != 2 {
		t.Errorf("accept: nodes trust %d cluster CAs, want 2", got)
	}
	// Nodes trust the re-signed node issuer through the new cluster CA, so it is not in the bundle
	// of accepted node issuers.
	if bundle, _ := s.NodeIssuerBundle(); bundle != pki.Bundle(s.NodeIssuer.Current.Certificate) {
		t.Error("the node issuer bundle changed in the CA's accept phase")
	}
	if s.ClientCA().Certificate != oldCA {
		t.Error("accept, not applied: clients come from the new CA already")
	}
	mustDo(t, s.RecordApplied(now))
	if s.ClientCA().Certificate != newCA {
		t.Error("accept applied: clients still come from the old CA")
	}
	mustDo(t, s.SwitchRotation())
	s = roundTrip(t, s)
	if s.CA.Current.Certificate != newCA || len(s.CA.Accepted) != 1 || s.CA.Accepted[0].Certificate != oldCA {
		t.Errorf("switch: CA %v", s.CA)
	}
	if err := pki.ValidateNodeIssuer(labNodeIssuer(t, s), newCA); err != nil || labNodeIssuer(t, s).Key != oldIssuerKey {
		t.Errorf("switch: the node issuer under the new CA: %v", err)
	}
	ca, _ := pki.ParseCertificate([]byte(newCA))
	if err := pki.VerifyList([]*x509.Certificate{ca}, s.Revocations.List, s.Revocations.Signature); err != nil {
		t.Errorf("switch: the lists are not signed by the new CA: %v", err)
	}
	// Nodes trust both roots until the finish.
	node, err := pki.IssueNode(labNodeIssuer(t, s), pki.NodeNames{CommonName: "w1"}, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pki.VerifyNode(node.Certificate, node.Key, s.CABundle(), now); err != nil {
		t.Error(err)
	}
	// A certificate issued earlier by the node issuer also verifies through the re-signed one.
	chain := strings.SplitAfter(issued.Certificate, "-----END CERTIFICATE-----\n")[0] + labNodeIssuer(t, s).Certificate
	if _, err := pki.VerifyNode(chain, issued.Key, newCA, now); err != nil {
		t.Errorf("an earlier node certificate under the new root: %v", err)
	}
	checkCross(PhaseSwitch)
	mustDo(t, s.RecordApplied(now))
	mustDo(t, s.RefreshRotation())
	s = roundTrip(t, s)
	checkCross(PhaseRefresh)
	mustDo(t, s.RecordApplied(now))
	mustDo(t, s.FinishRotation())
	if len(s.CA.Accepted) != 0 || s.CrossSigned() != "" {
		t.Errorf("finish: still accepts %d old CAs, cross certificate %q", len(s.CA.Accepted), s.CrossSigned())
	}
	mustDo(t, s.RecordApplied(now))
	mustDo(t, s.EndRotation())
	if s.Rotation != nil {
		t.Error("the rotation is still recorded")
	}
	if err := s.Validate(); err != nil {
		t.Error(err)
	}
}

// TestEncryptionKeyNames checks that a new named key gets a unique name, and that the switch makes
// this key the current one.
func TestEncryptionKeyNames(t *testing.T) {
	s := generate(t)
	first := labMaterial(s, "encryptionKey").Current.Name
	if first != "chalkos-20261006t120000z" {
		t.Errorf("a new secrets file's key is %s", first)
	}
	// Rotate at the same time at which the first key was made, so that the template gives the same
	// name again.
	if err := begin(&s, "encryptionKey", "lab", now); err != nil {
		t.Fatal(err)
	}
	next := *labMaterial(s, "encryptionKey").Next
	if next.Name == first || strings.Contains(next.Name, ":") {
		t.Fatalf("the next key is named %s", next.Name)
	}
	if err := s.RecordApplied(now); err != nil {
		t.Fatal(err)
	}
	if err := s.SwitchRotation(); err != nil {
		t.Fatal(err)
	}
	m := labMaterial(s, "encryptionKey")
	if m.Current.Name != next.Name || m.Current.Key != next.Key {
		t.Errorf("the switch made %s the current key, want %s", m.Current.Name, next.Name)
	}
	if acc := m.Accepted; len(acc) != 1 || acc[0].Name != first {
		t.Errorf("accepted after the switch: %v", acc)
	}
}

// TestValidateRefusesInconsistentRotations checks that rotation records that chalkctl would never
// write are refused.
func TestValidateRefusesInconsistentRotations(t *testing.T) {
	other := generate(t)
	otherCA := labMaterial(other, "ca").Current.CertKey()
	leaf, err := pki.IssueLeaf(otherCA, pki.Leaf{CommonName: "leaf", Client: true}, now)
	if err != nil {
		t.Fatal(err)
	}
	publicKey := func(s Secrets) Value {
		t.Helper()
		pub, err := publicOf(materials.SigningKey, labMaterial(s, "tokenKey").Current)
		if err != nil {
			t.Fatal(err)
		}
		return pub
	}
	otherToken := publicKey(other)
	otherNodeIssuer := labNodeIssuer(t, other)
	record := func(s *Secrets, r Rotation) { s.Rotation = &r }
	otherRoot := other.CA.Current.CertKey()
	casRefresh := Rotation{Target: "cas", Materials: []string{"ca", "proxyCA", "servingCA", "storeCA"}, Phase: PhaseRefresh, Switched: now}
	tokenRefresh := Rotation{Target: "tokenKey", Materials: []string{"tokenKey"}, Phase: PhaseRefresh, Switched: now}
	encRefresh := Rotation{Target: "encryptionKey", Materials: []string{"encryptionKey"}, Phase: PhaseRefresh, Switched: now}
	key := func(name string) Value {
		return Value{Name: name, Key: base64.StdEncoding.EncodeToString(make([]byte, 32))}
	}
	allCAs := func(m map[string]*Material) {
		for _, name := range casRefresh.Materials {
			m[name].Accepted = []Value{{Certificate: labMaterial(other, name).Current.Certificate}}
		}
	}
	for name, edit := range map[string]func(s *Secrets, m map[string]*Material){
		"accepted values without a rotation": func(s *Secrets, _ map[string]*Material) {
			s.CA.Accepted = []Value{{Certificate: otherRoot.Certificate}}
		},
		"accepted values of a material without a rotation": func(_ *Secrets, m map[string]*Material) {
			m["tokenKey"].Accepted = []Value{otherToken}
		},
		"an accepted leaf": func(s *Secrets, m map[string]*Material) {
			allCAs(m)
			m["ca"].Accepted = []Value{{Certificate: leaf.Certificate}}
			record(s, casRefresh)
		},
		"an accepted cluster CA that is a node issuer": func(s *Secrets, _ map[string]*Material) {
			s.CA.Accepted = []Value{{Certificate: otherNodeIssuer.Certificate}}
			record(s, Rotation{Target: TargetCA, Phase: PhaseRefresh, Switched: now})
		},
		"an accepted certificate followed by a key": func(s *Secrets, _ map[string]*Material) {
			s.CA.Accepted = []Value{{Certificate: otherRoot.Certificate + otherRoot.Key}}
			record(s, Rotation{Target: TargetCA, Phase: PhaseRefresh, Switched: now})
		},
		"an accepted cluster CA of another cluster": func(s *Secrets, _ map[string]*Material) {
			s.CA.Accepted = []Value{{Certificate: generateCluster(t, "edge").CA.Current.Certificate}}
			record(s, Rotation{Target: TargetCA, Phase: PhaseRefresh, Switched: now})
		},
		"an accepted CA that is the issuing one": func(s *Secrets, m map[string]*Material) {
			allCAs(m)
			m["storeCA"].Accepted = []Value{{Certificate: m["storeCA"].Current.Certificate}}
			record(s, casRefresh)
		},
		"a rotation of the cluster CA that names materials": func(s *Secrets, _ map[string]*Material) {
			record(s, Rotation{Target: TargetCA, Materials: []string{"tokenKey"}, Phase: PhaseFinish})
		},
		"an unknown phase": func(s *Secrets, m map[string]*Material) {
			m["tokenKey"].Accepted = []Value{otherToken}
			record(s, Rotation{Target: "tokenKey", Materials: []string{"tokenKey"}, Phase: "done"})
		},
		"a rotation of a material the cluster lacks": func(s *Secrets, _ map[string]*Material) {
			record(s, Rotation{Target: "token", Materials: []string{"token"}, Phase: PhaseFinish})
		},
		"a rotation that names a material twice": func(s *Secrets, m map[string]*Material) {
			m["tokenKey"].Accepted = []Value{otherToken}
			record(s, Rotation{Target: "tokenKey", Materials: []string{"tokenKey", "tokenKey"}, Phase: PhaseRefresh, Switched: now})
		},
		"a rotation of no material": func(s *Secrets, _ map[string]*Material) {
			record(s, Rotation{Target: "cas", Phase: PhaseFinish})
		},
		"values of another material accepted": func(s *Secrets, m map[string]*Material) {
			m["encryptionKey"].Accepted = []Value{key("old")}
			record(s, Rotation{Target: "tokenKey", Materials: []string{"tokenKey"}, Phase: PhaseFinish})
		},
		"a key name with a colon": func(_ *Secrets, m map[string]*Material) {
			m["encryptionKey"].Current.Name = "a:b"
		},
		"a switch without its time": func(s *Secrets, m map[string]*Material) {
			m["tokenKey"].Accepted = []Value{otherToken}
			record(s, Rotation{Target: "tokenKey", Materials: []string{"tokenKey"}, Phase: PhaseSwitch, Applied: true})
		},
		"a refresh without the switch's time": func(s *Secrets, m map[string]*Material) {
			m["tokenKey"].Accepted = []Value{otherToken}
			record(s, Rotation{Target: "tokenKey", Materials: []string{"tokenKey"}, Phase: PhaseRefresh})
		},
		"a new cluster CA after the switch": func(s *Secrets, _ map[string]*Material) {
			s.CA.Accepted = []Value{{Certificate: otherRoot.Certificate}}
			s.CA.Next = &Value{Certificate: otherRoot.Certificate, Key: otherRoot.Key}
			record(s, Rotation{Target: TargetCA, Phase: PhaseSwitch, Switched: now})
		},
		"an accept phase without the new cluster CA": func(s *Secrets, _ map[string]*Material) {
			record(s, Rotation{Target: TargetCA, Phase: PhaseAccept})
		},
		"a new cluster CA outside a rotation": func(s *Secrets, _ map[string]*Material) {
			s.CA.Next = &Value{Certificate: otherRoot.Certificate, Key: otherRoot.Key}
		},
		"an accept phase without the re-signed node issuer": func(s *Secrets, _ map[string]*Material) {
			fresh := generateCluster(t, "lab")
			s.CA.Next = &Value{Certificate: fresh.CA.Current.Certificate, Key: fresh.CA.Current.Key}
			record(s, Rotation{Target: TargetCA, Phase: PhaseAccept})
		},
		"a node issuer re-signed with another key": func(s *Secrets, _ map[string]*Material) {
			fresh := generateCluster(t, "lab")
			s.CA.Next = &Value{Certificate: fresh.CA.Current.Certificate, Key: fresh.CA.Current.Key}
			s.NodeIssuer.Next = &Value{Certificate: fresh.NodeIssuer.Current.Certificate, Key: fresh.NodeIssuer.Current.Key}
			record(s, Rotation{Target: TargetCA, Phase: PhaseAccept})
		},
		"a next value outside a rotation": func(_ *Secrets, m map[string]*Material) {
			v := Value{Certificate: otherCA.Certificate, Key: otherCA.Key}
			m["storeCA"].Next = &v
		},
		"an accept phase without the next value": func(s *Secrets, _ map[string]*Material) {
			record(s, Rotation{Target: "tokenKey", Materials: []string{"tokenKey"}, Phase: PhaseAccept})
		},
		"a node issuer's rotation without the new node issuer": func(s *Secrets, _ map[string]*Material) {
			record(s, Rotation{Target: TargetNodeIssuer, Phase: PhaseAccept})
		},
		"a node issuer's rotation with a node issuer of another cluster CA": func(s *Secrets, _ map[string]*Material) {
			v := Value{Certificate: otherNodeIssuer.Certificate, Key: otherNodeIssuer.Key}
			s.NodeIssuer.Next = &v
			record(s, Rotation{Target: TargetNodeIssuer, Phase: PhaseAccept})
		},
		"two accepted cluster CAs": func(s *Secrets, _ map[string]*Material) {
			s.CA.Accepted = []Value{{Certificate: otherRoot.Certificate}, {Certificate: generate(t).CA.Current.Certificate}}
			record(s, Rotation{Target: TargetCA, Phase: PhaseRefresh, Switched: now})
		},
		"two accepted CAs": func(s *Secrets, m map[string]*Material) {
			allCAs(m)
			m["ca"].Accepted = append(m["ca"].Accepted, Value{Certificate: labMaterial(generate(t), "ca").Current.Certificate})
			record(s, casRefresh)
		},
		"one CA of a group accepted without the others": func(s *Secrets, m map[string]*Material) {
			m["ca"].Accepted = []Value{{Certificate: otherCA.Certificate}}
			record(s, casRefresh)
		},
		"two accepted named keys": func(s *Secrets, m map[string]*Material) {
			m["encryptionKey"].Accepted = []Value{key("a"), key("b")}
			record(s, encRefresh)
		},
		"an accepted CA that is no root": func(s *Secrets, m map[string]*Material) {
			allCAs(m)
			m["ca"].Accepted = []Value{{Certificate: otherNodeIssuer.Certificate}}
			record(s, casRefresh)
		},
		"a key name with a control character": func(_ *Secrets, m map[string]*Material) {
			m["encryptionKey"].Current.Name = "a\x01b"
		},
		"a key name with a delete character": func(_ *Secrets, m map[string]*Material) {
			m["encryptionKey"].Current.Name = "a\x7fb"
		},
		"a finish that accepts old values": func(s *Secrets, _ map[string]*Material) {
			s.CA.Accepted = []Value{{Certificate: otherRoot.Certificate}}
			record(s, Rotation{Target: TargetCA, Phase: PhaseFinish, Switched: now})
		},
		"accepted values of a material outside the rotation": func(s *Secrets, m map[string]*Material) {
			m["random"] = &Material{Type: "random", Current: Value{Value: []byte("new")}, Accepted: []Value{{Value: []byte("old")}}}
			m["tokenKey"].Accepted = []Value{otherToken}
			record(s, tokenRefresh)
		},
	} {
		s := generate(t)
		edit(&s, s.Materials)
		err := s.Validate()
		if err == nil {
			t.Errorf("%s: accepted", name)
		} else if strings.Contains(err.Error(), "PRIVATE KEY") {
			t.Errorf("%s: the error holds a key", name)
		}
	}
}

// TestSecretsRedacted checks that printing the secrets shows no key or secret, with or without a
// rotation.
func TestSecretsRedacted(t *testing.T) {
	for _, tc := range append([]struct{ name, cluster string }{{"", ""}}, targets...) {
		s := generate(t)
		var values []any
		if tc.name != "" {
			if err := begin(&s, tc.name, tc.cluster, now); err != nil {
				t.Fatal(err)
			}
			r := s.Rotation
			values = []any{r, *r}
		}
		ck := labMaterial(s, "ca").Current.CertKey()
		values = append(values, s, ck, &ck, *labMaterial(s, "encryptionKey"), *labMaterial(s, "tokenKey"), s.NodeIssuer, s.CA)
		secrets := []string{string(s.RecoverySecret), hex.EncodeToString(s.RecoverySecret), base64.StdEncoding.EncodeToString(s.RecoverySecret)}
		for _, m := range append([]*Material{&s.CA, &s.NodeIssuer}, slices.Collect(maps.Values(s.Materials))...) {
			if m.Next != nil {
				secrets = append(secrets, m.Next.Key, string(m.Next.Value))
			}
		}
		enc := labMaterial(s, "encryptionKey")
		for _, v := range append([]Value{enc.Current}, enc.Accepted...) {
			key, err := base64.StdEncoding.DecodeString(v.Key)
			if err != nil {
				t.Fatal(err)
			}
			secrets = append(secrets, v.Key, hex.EncodeToString(key), fmt.Sprint(key), string(key))
		}
		for _, format := range []string{"%v", "%+v", "%#v", "%s"} {
			for _, value := range values {
				out := fmt.Sprintf(format, value)
				for _, secret := range secrets {
					if secret != "" && strings.Contains(out, strings.TrimSpace(secret)) {
						t.Errorf("%q: %s of %T holds a secret: %s", tc.name, format, value, out)
					}
				}
				if strings.Contains(out, "PRIVATE KEY") {
					t.Errorf("%q: %s of %T holds a key: %s", tc.name, format, value, out)
				}
			}
		}
	}
}

// TestClientsIssueFromTheNewCAOnceAccepted checks that client files and an operation's leaves are
// issued from the new CA once every node accepts it, so that they still work after the finish.
// Before that they are issued from the current CA.
func TestClientsIssueFromTheNewCAOnceAccepted(t *testing.T) {
	s := generate(t)
	issuer := func(s Secrets) pki.CertKey {
		t.Helper()
		ca, err := s.IssuerOf("ca")
		if err != nil {
			t.Fatal(err)
		}
		return ca
	}
	if s.ClientCA() != s.CA.Current.CertKey() || issuer(s) != labMaterial(s, "ca").Current.CertKey() {
		t.Error("without a rotation, clients are not issued from the issuing CAs")
	}
	mustDo(t, begin(&s, TargetCA, "lab", now))
	if s.ClientCA() != s.CA.Current.CertKey() {
		t.Error("client files come from the new cluster CA before every node accepts it")
	}
	mustDo(t, s.RecordApplied(now))
	if s.ClientCA() != s.CA.Next.CertKey() {
		t.Error("client files do not come from the new cluster CA once every node accepts it")
	}
	if issuer(s) != labMaterial(s, "ca").Current.CertKey() {
		t.Error("a rotation of the cluster CA changes what a material's leaves come from")
	}

	k := generate(t)
	mustDo(t, begin(&k, "cas", "lab", now))
	if issuer(k) != labMaterial(k, "ca").Current.CertKey() {
		t.Error("leaves come from the new CA before every node accepts it")
	}
	mustDo(t, k.RecordApplied(now))
	for material, want := range map[string]pki.CertKey{"ca": k.Materials["ca"].Next.CertKey(), "storeCA": k.Materials["storeCA"].Next.CertKey()} {
		if got, err := k.IssuerOf(material); err != nil || got != want {
			t.Errorf("IssuerOf(%s) is not the new value: %v", material, err)
		}
	}
	if k.ClientCA() != k.CA.Current.CertKey() {
		t.Error("a material's rotation changes what client files come from")
	}
	if _, err := k.IssuerOf("tokenKey"); err == nil || err.Error() != "materials.tokenKey is signing-key, not x509-ca" {
		t.Errorf("IssuerOf of a signing key: %v", err)
	}
}

// A CA that is not a root, such as one put into the file by hand, is refused before the rotation
// begins. The switch would have to accept it as an old root.
func TestBeginRotationRefusesACAThatIsNoRoot(t *testing.T) {
	s := generate(t)
	intermediate, err := pki.NewNodeIssuer(s.CA.Current.CertKey(), "lab", now)
	if err != nil {
		t.Fatal(err)
	}
	d := &materials.Declarations{Materials: map[string]materials.Material{"replicationCA": {Type: materials.X509CA, Subject: &materials.Subject{CommonName: "r"}, Algorithm: "ecdsa-p256", Lifetime: "5y"}}}
	addDeclared(t, &s, d)
	s.Materials["replicationCA"].Current = Value{Certificate: intermediate.Certificate, Key: intermediate.Key}
	err = s.BeginRotation(Target{Cluster: "lab", Name: "replicationCA"}, d, now)
	if err == nil || !strings.Contains(err.Error(), "the current CA cannot be accepted after the switch") || s.Rotation != nil {
		t.Errorf("BeginRotation = %v", err)
	}
}

// A rotation of the cluster CA records the new CA cross-signed by the old one until its finish.
// Validate refuses a cross certificate that is missing, belongs to another CA, or is recorded
// outside this time.
func TestValidateChecksTheCrossCertificate(t *testing.T) {
	stranger := generateCluster(t, "lab").CA.Current
	for name, edit := range map[string]func(s *Secrets){
		"none in the accept phase": func(s *Secrets) { s.Rotation.CrossSigned = nil },
		"none in the refresh phase": func(s *Secrets) {
			mustDo(t, s.RecordApplied(now))
			mustDo(t, s.SwitchRotation())
			mustDo(t, s.RecordApplied(now))
			mustDo(t, s.RefreshRotation())
			s.Rotation.CrossSigned = nil
		},
		"of another CA": func(s *Secrets) {
			s.Rotation.CrossSigned[TargetCA] = must(pki.CrossSign(s.CA.Current.CertKey(), stranger.Certificate, 2, now))
		},
		"signed by another CA": func(s *Secrets) {
			s.Rotation.CrossSigned[TargetCA] = must(pki.CrossSign(stranger.CertKey(), s.CA.Next.Certificate, 2, now))
		},
		"of a material": func(s *Secrets) {
			s.Rotation.CrossSigned["proxyCA"] = s.Rotation.CrossSigned[TargetCA]
		},
		"in the finish phase": func(s *Secrets) {
			cross := s.Rotation.CrossSigned
			mustDo(t, s.RecordApplied(now))
			mustDo(t, s.SwitchRotation())
			mustDo(t, s.RecordApplied(now))
			mustDo(t, s.RefreshRotation())
			mustDo(t, s.RecordApplied(now))
			mustDo(t, s.FinishRotation())
			s.Rotation.CrossSigned = cross
		},
	} {
		s := generate(t)
		mustDo(t, s.BeginRotation(Target{Cluster: "lab", Name: TargetCA}, nil, now))
		s.own()
		s.Rotation.CrossSigned = maps.Clone(s.Rotation.CrossSigned)
		edit(&s)
		if err := s.Validate(); err == nil {
			t.Errorf("%s: Validate passed", name)
		}
	}
	s := generate(t)
	mustDo(t, s.BeginRotation(Target{Cluster: "lab", Name: TargetNodeIssuer}, nil, now))
	s.Rotation.CrossSigned = map[string]string{TargetCA: must(pki.CrossSign(s.CA.Current.CertKey(), stranger.Certificate, 2, now))}
	if err := s.Validate(); err == nil {
		t.Error("a node issuer rotation with a cross certificate: Validate passed")
	}
}

// crossSigningDeclarations are testDeclarations with crossSign set for the material ca.
func crossSigningDeclarations() *materials.Declarations {
	d := testDeclarations()
	ca := d.Materials["ca"]
	ca.CrossSign = true
	d.Materials["ca"] = ca
	return d
}

// crossSigning returns the secrets of the cluster lab generated from crossSigningDeclarations. Its
// CA ca can therefore sign a cross certificate.
func crossSigning(t *testing.T) (Secrets, *materials.Declarations) {
	t.Helper()
	d := crossSigningDeclarations()
	s := generate(t)
	s.Materials["ca"].Current = must(GenerateValue(d.Materials["ca"], now))
	mustDo(t, s.Validate())
	return s, d
}

// A rotation of a group records a cross certificate, from its start to its finish, for each x509-ca
// that asks for one. It is stored under the material's name. Other materials have none, and neither
// has the cluster CA.
func TestRotationCrossSignsMaterials(t *testing.T) {
	s, d := crossSigning(t)
	oldCA := s.Materials["ca"].Current.Certificate
	mustDo(t, s.BeginRotation(Target{Cluster: "lab", Name: "cas"}, d, now))
	s = roundTrip(t, s)
	newCA := s.Materials["ca"].Next.Certificate
	check := func() {
		t.Helper()
		cross, err := pki.ParseOneCertificate(s.CrossSignedOf("ca"))
		if err != nil {
			t.Fatalf("%s: the cross certificate: %v", s.Rotation.Phase, err)
		}
		if err := pki.CheckCrossSigned(cross, must(pki.ParseCertificate([]byte(newCA))), must(pki.ParseCertificate([]byte(oldCA)))); err != nil {
			t.Errorf("%s: %v", s.Rotation.Phase, err)
		}
		if s.CrossSignedOf("proxyCA") != "" || s.CrossSigned() != "" {
			t.Errorf("%s: cross certificates %v", s.Rotation.Phase, slices.Collect(maps.Keys(s.Rotation.CrossSigned)))
		}
	}
	check()
	for _, step := range []func() error{func() error { return s.RecordApplied(now) }, s.SwitchRotation, func() error { return s.RecordApplied(now) }, s.RefreshRotation, func() error { return s.RecordApplied(now) }} {
		mustDo(t, step())
		s = roundTrip(t, s)
		check()
	}
	mustDo(t, s.FinishRotation())
	if s.CrossSignedOf("ca") != "" || s.Rotation.CrossSigned != nil {
		t.Fatalf("finish: cross certificates %v", slices.Collect(maps.Keys(s.Rotation.CrossSigned)))
	}
}

// A CA made before crossSign was set cannot sign a cross certificate, so its rotation has none. The
// new CA is made with crossSign and can be cross-signed at the next rotation.
func TestRotationWithoutCrossSigningAnOldCA(t *testing.T) {
	d := crossSigningDeclarations()
	s := generate(t)
	mustDo(t, s.BeginRotation(Target{Cluster: "lab", Name: "cas"}, d, now))
	if s.CrossSignedOf("ca") != "" || s.Rotation.CrossSigned != nil {
		t.Fatalf("cross certificates %v", slices.Collect(maps.Keys(s.Rotation.CrossSigned)))
	}
	applied := func() error { return s.RecordApplied(now) }
	for _, step := range []func() error{applied, s.SwitchRotation, applied, s.RefreshRotation, applied, s.FinishRotation, applied, s.EndRotation} {
		mustDo(t, step())
	}
	mustDo(t, s.BeginRotation(Target{Cluster: "lab", Name: "cas"}, d, now))
	if s.CrossSignedOf("ca") == "" {
		t.Error("the next rotation records no cross certificate")
	}
}

// Validate refuses a material's cross certificate in these cases: it is not the new CA signed by
// the old one, the rotation does not cover the material, the material is not an x509-ca, or the
// rotation has reached its finish.
func TestValidateChecksAMaterialsCrossCertificate(t *testing.T) {
	stranger := generateCluster(t, "lab").Materials["proxyCA"].Current
	for name, edit := range map[string]func(s *Secrets){
		"of another CA": func(s *Secrets) {
			s.Rotation.CrossSigned["ca"] = must(pki.CrossSign(s.Materials["ca"].Current.CertKey(), stranger.Certificate, 1, now))
		},
		"of a material not rotated": func(s *Secrets) {
			s.Rotation.CrossSigned["nope"] = s.Rotation.CrossSigned["ca"]
		},
		"of another material": func(s *Secrets) {
			s.Rotation.CrossSigned["proxyCA"] = s.Rotation.CrossSigned["ca"]
		},
		"in the switch phase, signed by the new CA": func(s *Secrets) {
			mustDo(t, s.RecordApplied(now))
			mustDo(t, s.SwitchRotation())
			m := s.Materials["ca"]
			s.Rotation.CrossSigned["ca"] = must(pki.CrossSign(m.Current.CertKey(), m.Current.Certificate, 1, now))
		},
		"in the finish phase": func(s *Secrets) {
			cross := s.Rotation.CrossSigned
			mustDo(t, s.RecordApplied(now))
			mustDo(t, s.SwitchRotation())
			mustDo(t, s.RecordApplied(now))
			mustDo(t, s.RefreshRotation())
			mustDo(t, s.RecordApplied(now))
			mustDo(t, s.FinishRotation())
			s.Rotation.CrossSigned = cross
		},
	} {
		s, d := crossSigning(t)
		mustDo(t, s.BeginRotation(Target{Cluster: "lab", Name: "cas"}, d, now))
		s.own()
		s.Rotation.CrossSigned = maps.Clone(s.Rotation.CrossSigned)
		edit(&s)
		if err := s.Validate(); err == nil {
			t.Errorf("%s: Validate passed", name)
		}
	}
	s := generate(t)
	mustDo(t, s.BeginRotation(Target{Cluster: "lab", Name: "tokenKey"}, testDeclarations(), now))
	s.Rotation.CrossSigned = map[string]string{"tokenKey": must(pki.CrossSign(must(GenerateValue(crossSigningDeclarations().Materials["ca"], now)).CertKey(), stranger.Certificate, 1, now))}
	if err := s.Validate(); err == nil {
		t.Error("a signing key's cross certificate: Validate passed")
	}
}

// The time of the applied refresh is recorded, because a finish guard's expectWithin counts from
// it. It moves when the refresh is applied again, for example after a late switch.
func TestRefreshedIsRecorded(t *testing.T) {
	s := generate(t)
	if err := begin(&s, "cas", "lab", now); err != nil {
		t.Fatal(err)
	}
	s.Rotation.Refreshed = now
	if err := s.Validate(); err == nil || !strings.Contains(err.Error(), "a refresh time before the refresh") {
		t.Fatalf("a refresh time in the accept phase: %v", err)
	}
	s.Rotation.Refreshed = time.Time{}
	for i, step := range []func() error{
		func() error { return s.RecordApplied(now) }, s.SwitchRotation,
		func() error { return s.RecordApplied(now.Add(time.Minute)) }, s.RefreshRotation,
	} {
		if err := step(); err != nil {
			t.Fatalf("step %d: %v", i, err)
		}
		if !s.Rotation.Refreshed.IsZero() {
			t.Fatalf("step %d: refreshed %s before the refresh", i, s.Rotation.Refreshed)
		}
	}
	if err := s.RecordApplied(now.Add(2 * time.Minute)); err != nil || !s.Rotation.Refreshed.Equal(now.Add(2*time.Minute)) {
		t.Fatalf("refreshed %s, %v", s.Rotation.Refreshed, err)
	}
	s = roundTrip(t, s)
	if !s.Rotation.Refreshed.Equal(now.Add(2 * time.Minute)) {
		t.Fatalf("refreshed %s after a round trip", s.Rotation.Refreshed)
	}
	if err := s.MarkLateSwitch(); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordApplied(now.Add(3 * time.Minute)); err != nil || !s.Rotation.Refreshed.Equal(now.Add(3*time.Minute)) {
		t.Fatalf("refreshed again %s, %v", s.Rotation.Refreshed, err)
	}
	if err := s.FinishRotation(); err != nil {
		t.Fatal(err)
	}
	if !s.Rotation.Refreshed.Equal(now.Add(3 * time.Minute)) {
		t.Fatalf("refreshed %s in the finish", s.Rotation.Refreshed)
	}
}

// The time of the applied accept is recorded and stays until the end of the rotation. A rotation
// without it, from an older version, is still valid.
func TestAcceptedIsRecorded(t *testing.T) {
	s := generate(t)
	if err := begin(&s, "cas", "lab", now); err != nil {
		t.Fatal(err)
	}
	s.Rotation.Accepted = now
	if err := s.Validate(); err == nil || !strings.Contains(err.Error(), "an accept time before every node applied the accept") {
		t.Fatalf("an accept time before the accept is applied: %v", err)
	}
	s.Rotation.Accepted = time.Time{}
	accepted := now.Add(time.Minute)
	if err := s.RecordApplied(accepted); err != nil {
		t.Fatal(err)
	}
	later := func() error { return s.RecordApplied(now.Add(time.Hour)) }
	for i, step := range []func() error{s.SwitchRotation, later, s.RefreshRotation, later, s.FinishRotation, later} {
		if err := step(); err != nil {
			t.Fatalf("step %d: %v", i, err)
		}
		if s = roundTrip(t, s); !s.Rotation.Accepted.Equal(accepted) {
			t.Fatalf("step %d: accepted %s, want %s", i, s.Rotation.Accepted, accepted)
		}
	}
	s.Rotation.Accepted = time.Time{}
	if err := s.Validate(); err != nil {
		t.Errorf("a rotation without the accept's time: %v", err)
	}
}
