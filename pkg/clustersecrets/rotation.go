package clustersecrets

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/chalkos-dev/chalkos/pkg/materials"
	"github.com/chalkos-dev/chalkos/pkg/pki"
)

// Phase is a phase of a rotation.
type Phase string

// The phases of a rotation, in order:
//
//   - accept: every node trusts the new value besides the old one;
//   - switch: the new value issues or signs;
//   - refresh: what the old value issued is issued again;
//   - finish: the old value is removed.
const (
	PhaseAccept  Phase = "accept"
	PhaseSwitch  Phase = "switch"
	PhaseRefresh Phase = "refresh"
	PhaseFinish  Phase = "finish"
)

var phases = []Phase{PhaseAccept, PhaseSwitch, PhaseRefresh, PhaseFinish}

// Rotation is a rotation in progress. Target is "ca", "node-issuer", a material or a group.
// Materials are the materials it changes. They are fixed at the start, so it does not matter if a
// declaration moves a material to another group meanwhile.
type Rotation struct {
	Target    string   `json:"target"`
	Materials []string `json:"materials,omitempty"`
	Phase     Phase    `json:"phase"`
	// Applied is set once every node has confirmed the phase.
	Applied bool `json:"applied,omitempty"`
	// Begun is when the rotation began. Together with Target it identifies a rotation.
	Begun time.Time `json:"begun"`
	// Accepted is when every node had applied the accept, and so trusted the new values. It is unset
	// in a rotation that an older version took through the accept.
	Accepted time.Time `json:"accepted,omitzero"`
	// Switched is when every node had applied the switch. Until then, tokens may have been signed
	// with the old key. They are renewed within the cluster's token lifetime after this time.
	Switched time.Time `json:"switched,omitzero"`
	// Refreshed is when every node had last applied the refresh. The expectWithin of a finish guard
	// counts from it.
	Refreshed time.Time `json:"refreshed,omitzero"`
	// LateSwitch is set in the refresh phase before the switch is sent to a node that missed it,
	// such as a newly added node. The next refresh that is recorded as applied then moves Switched
	// to its own time. The finish waits for that.
	LateSwitch bool `json:"lateSwitch,omitempty"`
	// CrossSigned has, from the start of a rotation until its finish, each new CA cross-signed by
	// the old one, in PEM. Nodes serve the cross certificate after their chain, so a client that
	// only trusts the old CA can verify a certificate of the new one.
	//
	// The key is ca in a rotation of the cluster CA, and otherwise the name of an x509-ca material
	// whose declaration sets crossSign. A material may be called ca too. That is not ambiguous,
	// because a rotation has only one target.
	CrossSigned map[string]string `json:"crossSigned,omitempty"`
}

// String returns the rotation's target and phase and never a key.
func (r Rotation) String() string {
	return fmt.Sprintf("clustersecrets.Rotation{target: %s, phase: %s, applied: %v}", r.Target, r.Phase, r.Applied)
}

// GoString redacts like String.
func (r Rotation) GoString() string { return r.String() }

// clone returns a copy of the record that shares nothing with it.
func (r *Rotation) clone() *Rotation {
	if r == nil {
		return nil
	}
	c := *r
	c.Materials = slices.Clone(r.Materials)
	c.CrossSigned = maps.Clone(r.CrossSigned)
	return &c
}

// isCA reports whether the record rotates the cluster CA.
func (r *Rotation) isCA() bool { return r != nil && r.Target == TargetCA }

// covers reports whether the record rotates the material name, where materials.NodeIssuer stands
// for the node issuer. It is false for every name in a rotation of the cluster CA; use isCA for
// that.
func (r *Rotation) covers(name string) bool {
	if r == nil {
		return false
	}
	if name == materials.NodeIssuer {
		return r.Target == TargetNodeIssuer
	}
	return slices.Contains(r.Materials, name)
}

// RotationTarget returns the target of the rotation in progress, or the zero Target if there is
// none.
func (s Secrets) RotationTarget() Target {
	if s.Rotation == nil {
		return Target{}
	}
	return Target{Cluster: s.Cluster, Name: s.Rotation.Target}
}

// Effective returns the material name as the cluster's nodes receive it. materials.NodeIssuer
// stands for the node issuer. During the accept phase of a rotation of the material, the public
// part of its next value is added to the accepted ones.
//
// A node issuer re-signed by a new cluster CA is not added. It keeps its key, and nodes trust it
// through the cluster CAs.
func (s Secrets) Effective(name string) (Material, error) {
	var m Material
	if name == materials.NodeIssuer {
		m = s.NodeIssuer
	} else if have := s.Materials[name]; have != nil {
		m = *have
	} else {
		return Material{}, fmt.Errorf("no material %s", name)
	}
	m = m.clone()
	if m.Next != nil && (name != materials.NodeIssuer || s.Rotation.covers(name)) {
		pub, err := publicOf(m.Type, *m.Next)
		if err != nil {
			return Material{}, fmt.Errorf("material %s: the next value: %w", name, err)
		}
		m.Accepted = append(m.Accepted, pub)
	}
	m.Next = nil
	return m, nil
}

// cas lists every CA of the secrets file for RequireDistinctCAs, with the accepted and next values:
// the cluster CA, the node issuer and the x509-ca materials. A node issuer re-signed by a new
// cluster CA is left out, because it keeps its key.
func (s Secrets) cas() []pki.NamedCA {
	var cas []pki.NamedCA
	material := func(path string, m *Material, next bool) {
		cas = append(cas, pki.NamedCA{Name: path, CA: m.Current.CertKey()})
		for i, a := range m.Accepted {
			cas = append(cas, pki.NamedCA{Name: fmt.Sprintf("%s.accepted[%d]", path, i), CA: pki.CertKey{Certificate: a.Certificate}})
		}
		if next && m.Next != nil {
			cas = append(cas, pki.NamedCA{Name: path + ".next", CA: m.Next.CertKey()})
		}
	}
	material("ca", &s.CA, true)
	material("nodeIssuer", &s.NodeIssuer, s.Rotation.covers(materials.NodeIssuer))
	for _, name := range slices.Sorted(maps.Keys(s.Materials)) {
		if m := s.Materials[name]; m != nil && m.Type == materials.X509CA {
			material("materials."+name, m, true)
		}
	}
	return cas
}

// CrossSigned returns the new cluster CA cross-signed by the old one, in PEM. It is empty unless a
// rotation of the cluster CA has recorded it.
func (s Secrets) CrossSigned() string {
	if !s.Rotation.isCA() {
		return ""
	}
	return s.Rotation.CrossSigned[TargetCA]
}

// CrossSignedOf returns the cross certificate of the x509-ca material name. It is empty unless a
// rotation of the material has recorded one and has not reached its finish.
func (s Secrets) CrossSignedOf(name string) string {
	if r := s.Rotation; !r.isCA() && r.covers(name) {
		return r.CrossSigned[name]
	}
	return ""
}

// validateCross checks the recorded cross certificates. Each must be the new CA signed by the old
// one. A rotation of the cluster CA must have exactly one, under ca, until its finish. Another
// rotation may have them for the x509-ca materials it changes. After the finish there must be none.
func (s Secrets) validateCross() error {
	r := s.Rotation
	switch {
	case r == nil:
		return nil
	case r.isCA() && r.Phase != PhaseFinish && r.CrossSigned[TargetCA] == "":
		return fmt.Errorf("rotation: the %s phase of the cluster CA's rotation records no cross certificate", r.Phase)
	}
	for _, name := range slices.Sorted(maps.Keys(r.CrossSigned)) {
		path := "rotation.crossSigned." + name
		var held *Material
		switch m := s.Materials[name]; {
		case r.Phase == PhaseFinish:
			return fmt.Errorf("%s: a cross certificate after the finish", path)
		case r.isCA() && name == TargetCA:
			held = &s.CA
		case r.isCA() || !r.covers(name) || m == nil || m.Type != materials.X509CA:
			return fmt.Errorf("%s: no x509-ca the rotation changes", path)
		default:
			held = m
		}
		next, old := held.Current.Certificate, ""
		if r.Phase == PhaseAccept {
			next, old = held.Next.Certificate, held.Current.Certificate
		} else {
			old = held.Accepted[0].Certificate
		}
		cross, err := pki.ParseOneCertificate(r.CrossSigned[name])
		if err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
		nextCert, err := pki.ParseCertificate([]byte(next))
		if err != nil {
			return err
		}
		oldCert, err := pki.ParseCertificate([]byte(old))
		if err != nil {
			return err
		}
		if err := pki.CheckCrossSigned(cross, nextCert, oldCert); err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
	}
	return nil
}

// validatePhase checks a record's phase, and that its times and LateSwitch fit the phase.
func (r *Rotation) validatePhase(path string) error {
	switch {
	case !slices.Contains(phases, r.Phase):
		return fmt.Errorf("%s: unknown phase %q", path, r.Phase)
	case (r.Phase == PhaseSwitch && r.Applied || r.Phase == PhaseRefresh) && r.Switched.IsZero():
		return fmt.Errorf("%s: the switch has no time", path)
	case r.LateSwitch && r.Phase != PhaseRefresh:
		return fmt.Errorf("%s: a late switch outside the refresh phase", path)
	case !r.Accepted.IsZero() && r.Phase == PhaseAccept && !r.Applied:
		return fmt.Errorf("%s: an accept time before every node applied the accept", path)
	case !r.Refreshed.IsZero() && r.Phase != PhaseRefresh && r.Phase != PhaseFinish:
		return fmt.Errorf("%s: a refresh time before the refresh", path)
	}
	return nil
}

// validateRotation checks that the recorded rotation and the values in the file fit together:
//
//   - every material in the record exists in the file;
//   - a value being rotated has a next value in the accept phase, and exactly one accepted old
//     value from the switch to the refresh. The node issuer keeps its old value until the record
//     ends;
//   - a value that is not being rotated has neither. The exception is the node issuer in the accept
//     phase of the cluster CA. Its next value is then re-signed by the new CA with the same key.
func (s Secrets) validateRotation() error {
	r := s.Rotation
	if r != nil {
		special := r.Target == TargetCA || r.Target == TargetNodeIssuer
		switch {
		case r.Target == "":
			return errors.New("rotation: no target")
		case special && len(r.Materials) > 0:
			return fmt.Errorf("rotation: the rotation of %s changes no material", r.Target)
		case !special && len(r.Materials) == 0:
			return fmt.Errorf("rotation: the rotation of %s changes no material", r.Target)
		}
		if err := r.validatePhase("rotation"); err != nil {
			return err
		}
		for i, m := range r.Materials {
			if s.Materials[m] == nil {
				return fmt.Errorf("rotation: the file holds no material %s", m)
			}
			if slices.Contains(r.Materials[:i], m) {
				return fmt.Errorf("rotation: names the material %s twice", m)
			}
		}
	}
	caAccepting, caNext := 0, false
	if r.isCA() {
		caNext = r.Phase == PhaseAccept
		if r.Phase == PhaseSwitch || r.Phase == PhaseRefresh {
			caAccepting = 1
		}
	}
	switch {
	case len(s.CA.Accepted) != caAccepting && r.isCA():
		return fmt.Errorf("ca: the %s phase of the rotation accepts %d cluster CAs besides the one that issues, not %d", r.Phase, len(s.CA.Accepted), caAccepting)
	case len(s.CA.Accepted) != caAccepting:
		return errors.New("ca: accepts an old cluster CA, but no rotation of it runs")
	case caNext && s.CA.Next == nil:
		return errors.New("ca: the next cluster CA is missing in the accept phase")
	case !caNext && s.CA.Next != nil:
		return errors.New("ca: holds a next cluster CA outside the accept phase of its rotation")
	}
	check := func(name string, m *Material) error {
		at := "materials." + name
		if name == materials.NodeIssuer {
			at = "nodeIssuer"
		}
		accepting, next := 0, false
		switch {
		case r.covers(name):
			next = r.Phase == PhaseAccept
			if r.Phase == PhaseSwitch || r.Phase == PhaseRefresh || r.Phase == PhaseFinish && name == materials.NodeIssuer {
				accepting = 1
			}
		case name == materials.NodeIssuer && r.isCA():
			next = r.Phase == PhaseAccept
		}
		switch {
		case len(m.Accepted) != accepting && r.covers(name):
			return fmt.Errorf("%s: the %s phase of the rotation accepts %d values besides the current one; a rotation accepts exactly %d", at, r.Phase, len(m.Accepted), accepting)
		case len(m.Accepted) != accepting:
			return fmt.Errorf("%s: accepts old values, but no rotation of it runs", at)
		case next && m.Next == nil:
			return fmt.Errorf("%s: the next value is missing in the accept phase", at)
		case !next && m.Next != nil:
			return fmt.Errorf("%s: holds a next value outside the accept phase of a rotation of it", at)
		}
		return nil
	}
	if err := check(materials.NodeIssuer, &s.NodeIssuer); err != nil {
		return err
	}
	if n := s.NodeIssuer.Next; n != nil {
		ca := s.CA.Current.Certificate
		if r.isCA() && s.CA.Next != nil {
			ca = s.CA.Next.Certificate
		}
		if err := pki.ValidateNodeIssuer(n.CertKey(), ca); err != nil {
			return fmt.Errorf("nodeIssuer.next: %w", err)
		}
		if err := issuerNames(n.Certificate, s.Cluster); err != nil {
			return fmt.Errorf("nodeIssuer.next: %w", err)
		}
		if r.isCA() && n.Key != s.NodeIssuer.Current.Key {
			return errors.New("nodeIssuer.next: the node issuer re-signed by the new cluster CA has another key")
		}
	}
	for _, name := range slices.Sorted(maps.Keys(s.Materials)) {
		if err := check(name, s.Materials[name]); err != nil {
			return err
		}
	}
	return s.validateCross()
}

// ErrRotationRuns is returned if a rotation would begin while another is in progress. A cluster can
// only have one at a time.
type ErrRotationRuns struct {
	Target Target
	Phase  Phase
}

func (e *ErrRotationRuns) Error() string {
	return fmt.Sprintf("rotation %s is in its %s phase; finish it first", e.Target, e.Phase)
}

// BeginRotation starts a rotation of t. It generates the next values and records the rotation in
// its accept phase:
//
//   - ca: a new cluster CA, and the node issuer re-signed by it;
//   - node-issuer: a new node issuer from the cluster CA;
//   - other targets: a new value for each of their materials.
//
// d has the current declarations of the cluster's images. Materials are generated from them, so a
// changed subject, lifetime or algorithm takes effect, and Declaration gets the new digest.
func (s *Secrets) BeginRotation(t Target, d *materials.Declarations, now time.Time) error {
	if err := s.CheckCluster(t.Cluster); err != nil {
		return err
	}
	if r := s.Rotation; r != nil {
		return &ErrRotationRuns{Target: s.RotationTarget(), Phase: r.Phase}
	}
	if t.IsCA() {
		return s.beginCA(now)
	}
	names, err := t.Materials(d)
	if err != nil {
		return err
	}
	s.own()
	if t.IsNodeIssuer() {
		issuer, err := pki.NewNodeIssuer(s.CA.Current.CertKey(), t.Cluster, now)
		if err != nil {
			return err
		}
		s.NodeIssuer.Next = &Value{Certificate: issuer.Certificate, Key: issuer.Key}
	}
	crosses := map[string]string{}
	for _, name := range names {
		declared, have := d.Materials[name], s.Materials[name]
		switch {
		case have == nil:
			return fmt.Errorf("cluster %s holds no material %s; generate it with chalkctl secrets sync --cluster %s", t.Cluster, name, t.Cluster)
		case have.Type != declared.Type:
			return fmt.Errorf("material %s/%s is a %s in the secrets file and a %s in the image's declarations; declare it under a new name", t.Cluster, name, have.Type, declared.Type)
		}
		// After the switch, the current CA is accepted besides the new one, and it must be a root
		// for that. A CA that was put into the file by hand may not be one.
		if have.Type == materials.X509CA {
			if err := pki.ValidateRoot(have.Current.Certificate); err != nil {
				return fmt.Errorf("material %s/%s: the current CA cannot be accepted after the switch: %w", t.Cluster, name, err)
			}
		}
		next, err := GenerateValue(declared, now)
		if err != nil {
			return fmt.Errorf("material %s/%s: %w", t.Cluster, name, err)
		}
		if next.Name != "" {
			// Every key needs a unique name. Ciphertexts contain the name, so a reused name would
			// lead to decryption with the wrong key.
			taken := func(n string) bool {
				return n == have.Current.Name || slices.ContainsFunc(have.Accepted, func(a Value) bool { return a.Name == n })
			}
			base := next.Name
			for i := 2; taken(next.Name); i++ {
				next.Name = fmt.Sprintf("%s-%d", base, i)
			}
		}
		if have.Type == materials.X509CA && declared.CrossSign {
			cross, err := pki.CrossSign(have.Current.CertKey(), next.Certificate, 1, now)
			var short *pki.PathTooShortError
			switch {
			case errors.As(err, &short):
				// The current CA was made before crossSign was set and cannot sign a cross
				// certificate. Rotate without one. The new CA can be cross-signed at the next
				// rotation.
			case err != nil:
				return fmt.Errorf("material %s/%s: %w", t.Cluster, name, err)
			default:
				crosses[name] = cross
			}
		}
		have.Next, have.Declaration = &next, declared.Digest()
	}
	s.Rotation = &Rotation{Target: t.Name, Materials: names, Phase: PhaseAccept, Begun: now.UTC()}
	if len(crosses) > 0 {
		s.Rotation.CrossSigned = crosses
	}
	s.raiseTrustOf(t.Name)
	return s.Validate()
}

// raiseTrustOf raises the trust generation if a phase of this target's rotation changes what nodes
// trust. That is the case for the cluster CA and the node issuer.
func (s *Secrets) raiseTrustOf(target string) {
	if target == TargetCA || target == TargetNodeIssuer {
		s.raiseTrust()
	}
}

// beginCA starts the rotation of the cluster CA. It creates a new CA, cross-signed by the old one,
// and has it re-sign the node issuer. The node issuer keeps its key, so the node certificates it
// issued verify with either CA.
func (s *Secrets) beginCA(now time.Time) error {
	root, err := pki.NewClusterCA(s.Cluster, now)
	if err != nil {
		return err
	}
	cross, err := pki.CrossSign(s.CA.Current.CertKey(), root.Certificate, 2, now)
	var short *pki.PathTooShortError
	if errors.As(err, &short) {
		return fmt.Errorf("%w; it was made before cluster CAs were cross-signed", err)
	}
	if err != nil {
		return err
	}
	resigned, err := pki.ResignNodeIssuer(root, s.NodeIssuer.Current.CertKey(), now)
	if err != nil {
		return err
	}
	s.own()
	s.CA.Next = &Value{Certificate: root.Certificate, Key: root.Key}
	s.NodeIssuer.Next = &Value{Certificate: resigned.Certificate, Key: resigned.Key}
	s.Rotation = &Rotation{Target: TargetCA, Phase: PhaseAccept, Begun: now.UTC(), CrossSigned: map[string]string{TargetCA: cross}}
	s.raiseTrust()
	return s.Validate()
}

// record returns the rotation record for a phase method to change. The secrets have their own copy
// of it.
func (s *Secrets) record() (*Rotation, error) {
	if s.Rotation == nil {
		return nil, fmt.Errorf("no rotation of cluster %s runs", s.Cluster)
	}
	s.own()
	return s.Rotation, nil
}

// requirePhase returns the record if every node has applied phase, so that the next phase can
// follow. Otherwise it returns an error.
func (s *Secrets) requirePhase(phase Phase) (*Rotation, error) {
	r, err := s.record()
	if err != nil {
		return nil, err
	}
	if r.Phase != phase || !r.Applied {
		state := "not applied on every node yet"
		if r.Applied {
			state = "applied"
		}
		return nil, fmt.Errorf("rotation %s is in its %s phase, %s; the next phase follows the %s phase applied on every node", s.RotationTarget(), r.Phase, state, phase)
	}
	return r, nil
}

// RecordApplied records at now that every node has applied the current phase. For the accept, it
// also records the time in Accepted. For the switch, and for a refresh after MarkLateSwitch, it
// records it in Switched. Some control planes may
// have signed tokens with the old service-account key until then, and those tokens expire within
// the cluster's token lifetime after it.
func (s *Secrets) RecordApplied(now time.Time) error {
	r, err := s.record()
	if err != nil {
		return err
	}
	r.Applied = true
	if r.Phase == PhaseAccept {
		r.Accepted = now.UTC()
	}
	if r.Phase == PhaseSwitch || r.LateSwitch {
		r.Switched = now.UTC()
	}
	if r.Phase == PhaseRefresh {
		r.Refreshed = now.UTC()
	}
	r.LateSwitch = false
	return s.Validate()
}

// MarkLateSwitch records that a node missed the switch and is about to receive it in the refresh
// phase. The next refresh recorded as applied then moves Switched to its own time. Call it before
// sending the switch, so that Switched stays correct even if the delivery itself is never recorded.
func (s *Secrets) MarkLateSwitch() error {
	r, err := s.record()
	if err != nil {
		return err
	}
	if r.Phase != PhaseRefresh {
		return fmt.Errorf("rotation %s is not in its refresh phase", s.RotationTarget())
	}
	r.LateSwitch = true
	return s.Validate()
}

// acceptedEverywhere returns the record if it is in the accept phase and every node accepts the new
// values, otherwise nil.
func (s Secrets) acceptedEverywhere() *Rotation {
	if r := s.Rotation; r != nil && r.Phase == PhaseAccept && r.Applied {
		return r
	}
	return nil
}

// IssuerOf returns the CA from which leaves of the x509-ca material are issued. During a rotation
// of it, this is Next as soon as every node accepts it, so that a leaf issued then still works
// after the finish. Otherwise it is Current. ClientCA does the same for the cluster CA.
func (s Secrets) IssuerOf(material string) (pki.CertKey, error) {
	m, ok := s.Materials[material]
	if !ok || m == nil {
		return pki.CertKey{}, fmt.Errorf("cluster %s holds no material %s; generate it with chalkctl secrets sync --cluster %s", s.Cluster, material, s.Cluster)
	}
	if m.Type != materials.X509CA {
		return pki.CertKey{}, fmt.Errorf("materials.%s is %s, not %s", material, m.Type, materials.X509CA)
	}
	if m.Next != nil && s.acceptedEverywhere().covers(material) {
		return m.Next.CertKey(), nil
	}
	return m.Current.CertKey(), nil
}

// PublicValues returns the public parts of an x509-ca or signing key for the output of an
// operation. These are certificates for an x509-ca and public keys for a signing key. issuing is
// the value that issues or signs, chosen as in IssuerOf. trusted has the current and accepted
// values, and the next one once every node accepts it.
//
// The next value is not in trusted from the start of a rotation. An output made from these values
// therefore changes only twice during a rotation: when the accept phase is applied, and at the
// finish.
func (s Secrets) PublicValues(name string) (issuing Value, trusted []Value, err error) {
	m, ok := s.Materials[name]
	if !ok || m == nil {
		return Value{}, nil, fmt.Errorf("cluster %s holds no material %s", s.Cluster, name)
	}
	if m.Type != materials.X509CA && m.Type != materials.SigningKey {
		return Value{}, nil, fmt.Errorf("materials.%s is %s, neither %s nor %s", name, m.Type, materials.X509CA, materials.SigningKey)
	}
	if issuing, err = publicOf(m.Type, m.Current); err != nil {
		return Value{}, nil, fmt.Errorf("material %s: %w", name, err)
	}
	// Accepted values only have public parts for these types.
	trusted = append([]Value{issuing}, m.Accepted...)
	if m.Next != nil && s.acceptedEverywhere().covers(name) {
		next, err := publicOf(m.Type, *m.Next)
		if err != nil {
			return Value{}, nil, fmt.Errorf("material %s: the next value: %w", name, err)
		}
		trusted, issuing = append(trusted, next), next
	}
	return issuing, trusted, nil
}

// ClientCA returns the cluster CA from which client certificates are issued. During a rotation,
// this is the new CA as soon as every node accepts it, so that a client file issued then still
// works after the finish. Otherwise it is the current one.
func (s Secrets) ClientCA() pki.CertKey {
	if r := s.acceptedEverywhere(); r.isCA() && s.CA.Next != nil {
		return s.CA.Next.CertKey()
	}
	return s.CA.Current.CertKey()
}

// CABundle returns the cluster CAs that nodes and clients trust: the current one, the accepted ones
// and, in the accept phase of a CA rotation, the next one.
func (s Secrets) CABundle() string {
	certs := []string{s.CA.Current.Certificate}
	for _, a := range s.CA.Accepted {
		certs = append(certs, a.Certificate)
	}
	if s.CA.Next != nil {
		certs = append(certs, s.CA.Next.Certificate)
	}
	return pki.Bundle(certs...)
}

// SwitchRotation makes the new values of the rotation the ones that issue or sign. The old values
// become the accepted ones.
func (s *Secrets) SwitchRotation() error {
	r, err := s.requirePhase(PhaseAccept)
	if err != nil {
		return err
	}
	switch r.Target {
	case TargetCA:
		s.CA.Accepted = []Value{{Certificate: s.CA.Current.Certificate}}
		s.CA.Current, s.CA.Next = *s.CA.Next, nil
		s.NodeIssuer.Current, s.NodeIssuer.Next = *s.NodeIssuer.Next, nil
		// Nodes have accepted the new cluster CA since the accept phase, so it can sign the lists
		// now.
		if err := s.resignLists(); err != nil {
			return err
		}
	case TargetNodeIssuer:
		s.NodeIssuer.Accepted = []Value{{Certificate: s.NodeIssuer.Current.Certificate}}
		s.NodeIssuer.Current, s.NodeIssuer.Next = *s.NodeIssuer.Next, nil
	}
	for _, name := range r.Materials {
		m := s.Materials[name]
		old, err := publicOf(m.Type, m.Current)
		if err != nil {
			return fmt.Errorf("material %s/%s: %w", s.Cluster, name, err)
		}
		m.Accepted = []Value{old}
		m.Current, m.Next = *m.Next, nil
	}
	*r = Rotation{Target: r.Target, Materials: r.Materials, Phase: PhaseSwitch, Begun: r.Begun, Accepted: r.Accepted, CrossSigned: r.CrossSigned}
	s.raiseTrustOf(r.Target)
	return s.Validate()
}

// RefreshRotation moves a rotation to the refresh phase. Every node must have applied the switch.
func (s *Secrets) RefreshRotation() error {
	r, err := s.requirePhase(PhaseSwitch)
	if err != nil {
		return err
	}
	r.Phase, r.Applied = PhaseRefresh, false
	return s.Validate()
}

// FinishRotation stops accepting the old values of a rotation. Every node must have applied the
// refresh. An old node issuer stays in the file until EndRotation, so that chalkctl can still reach
// a node that missed the refresh.
func (s *Secrets) FinishRotation() error {
	r, err := s.requirePhase(PhaseRefresh)
	if err != nil {
		return err
	}
	if r.LateSwitch {
		return errors.New("a node that missed the switch was sent it; the refresh is recorded applied again before the finish")
	}
	if r.isCA() {
		s.CA.Accepted = nil
	}
	r.CrossSigned = nil
	for _, name := range r.Materials {
		s.Materials[name].Accepted = nil
	}
	r.Phase, r.Applied = PhaseFinish, false
	s.raiseTrustOf(r.Target)
	return s.Validate()
}

// EndRotation removes the record of a rotation, and the old node issuer if that was rotated. Every
// node must have applied the finish.
func (s *Secrets) EndRotation() error {
	r, err := s.requirePhase(PhaseFinish)
	if err != nil {
		return err
	}
	if r.Target == TargetNodeIssuer {
		s.NodeIssuer.Accepted = nil
	}
	s.Rotation = nil
	s.raiseTrustOf(r.Target)
	return s.Validate()
}

// trustBundle returns the bundle of the issuing CA followed by the other accepted certificates.
func trustBundle(ca pki.CertKey, accepted []string) string {
	return pki.Bundle(append([]string{ca.Certificate}, accepted...)...)
}
