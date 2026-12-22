package sdk

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"sync"

	nodev1 "github.com/chalkos-dev/chalkos/pkg/api/node/v1"
	"github.com/chalkos-dev/chalkos/pkg/client"
	"github.com/chalkos-dev/chalkos/pkg/clustersecrets"
	"github.com/chalkos-dev/chalkos/pkg/pki"
)

// ErrInstalled is returned by DialMaintenance for a node in normal mode, which is already
// installed.
var ErrInstalled = errors.New("the node is installed already")

// ErrBootstrapRefused means that a node in maintenance mode refused the client because its image's
// Bootstrap CA issued none of the client certificates. The error names the CAs the node asks for.
var ErrBootstrapRefused = errors.New("the node accepts installers of another Bootstrap CA")

// Trust says how a connection verifies the node. Set exactly one of Fingerprint, Insecure and
// ClusterCAs. IgnoreValidity and Name are only valid together with ClusterCAs.
type Trust struct {
	// Fingerprint pins the certificate that a node in maintenance mode presents.
	Fingerprint string
	// Insecure accepts any certificate; Conn.Fingerprint reports the one the node presented.
	Insecure bool
	// ClusterCAs verify an installed node's certificate.
	ClusterCAs *x509.CertPool
	// Name is the node name that the certificate must be valid for. It applies with ClusterCAs.
	Name string
	// IgnoreValidity accepts an expired node certificate. Renewing one needs this.
	IgnoreValidity bool
	// NodeIssuers are the node issuers of the node's cluster, Cluster. They apply with ClusterCAs,
	// and one of them must have issued the node's certificate. Each cluster's CA signs that
	// cluster's own node issuers. If empty, a node of any cluster is accepted.
	NodeIssuers []*x509.Certificate
	Cluster     string
	// Source says where the address came from, so that errors can mention it. It is for clients
	// such as chalkctl that refer to their own flags in errors. It may be empty.
	Source string
	// Untrusted, if set, replaces the error of a call whose TLS handshake failed because either
	// side did not trust the other. It works like client.Options.Untrusted. Clients such as
	// chalkctl use it to give their own advice. If nil, the client's errors are kept.
	Untrusted func(err error, refused bool) error
	// ClientCertificates are the certificates the client can present. Put bootstrap clients first
	// and the cluster's admin certificate last. Some nodes name the CAs they accept, for example a
	// node in maintenance mode whose image has a Bootstrap CA. Such a node gets the first
	// certificate that one of those CAs issued. If none matches, or the node names no CAs, it gets
	// the last certificate.
	ClientCertificates []tls.Certificate
	// Presented, if set, is called when a certificate was chosen because the node named its CA. i
	// is the certificate's index in ClientCertificates, so a caller can report which bootstrap
	// client it used. It is called during each TLS handshake, from the connection's goroutine.
	Presented func(i int)
}

// verifier builds the Verifier for t and refuses an ambiguous trust. Exactly one of Fingerprint,
// Insecure and ClusterCAs must be set. IgnoreValidity, Name and NodeIssuers need ClusterCAs.
func (t Trust) verifier() (client.Verifier, error) {
	named := 0
	for _, is := range [...]bool{t.Fingerprint != "", t.Insecure, t.ClusterCAs != nil} {
		if is {
			named++
		}
	}
	switch {
	case named == 0:
		return nil, errors.New("the trust names no fingerprint, cluster CAs or insecure")
	case named > 1:
		return nil, errors.New("the trust names more than one of a fingerprint, cluster CAs and insecure")
	case t.ClusterCAs == nil && (t.IgnoreValidity || t.Name != "" || len(t.NodeIssuers) > 0):
		return nil, errors.New("the trust names IgnoreValidity, a name or node issuers without cluster CAs")
	}
	switch {
	case len(t.NodeIssuers) > 0:
		return client.ByCAOfCluster(t.ClusterCAs, t.Name, t.Cluster, t.NodeIssuers, t.IgnoreValidity), nil
	case t.Fingerprint != "":
		return client.ByFingerprint(t.Fingerprint), nil
	case t.Insecure:
		return client.AnyCertificate(), nil
	case t.IgnoreValidity:
		return client.ByCAIgnoringValidity(t.ClusterCAs, t.Name), nil
	default:
		return client.ByCA(t.ClusterCAs, t.Name), nil
	}
}

// Dial connects to the node at addr and verifies it as t says. It presents cert or one of
// t.ClientCertificates. Setting both is an error; setting neither presents no certificate.
func Dial(addr string, t Trust, cert *tls.Certificate) (*client.Conn, error) {
	return dial(addr, t, cert, newPicker(t))
}

// dial is Dial with a given picker, which chooses among t.ClientCertificates.
func dial(addr string, t Trust, cert *tls.Certificate, p *picker) (*client.Conn, error) {
	v, err := t.verifier()
	if err != nil {
		return nil, err
	}
	o := client.Options{Verify: v, Certificate: cert, Source: t.Source, Untrusted: t.Untrusted}
	if len(t.ClientCertificates) > 0 {
		if cert != nil {
			return nil, errors.New("pass a client certificate or the trust's ClientCertificates, not both")
		}
		o.GetClientCertificate = p.get
	}
	return client.Dial(addr, o)
}

// picker chooses which of the offered client certificates to present and reports the choice to
// presented. It also records the last certificate it chose and the CAs the node asked for at that
// time.
type picker struct {
	offered   []tls.Certificate
	presented func(int)
	mu        sync.Mutex
	sent      *tls.Certificate
	asked     [][]byte
}

func newPicker(t Trust) *picker {
	return &picker{offered: t.ClientCertificates, presented: t.Presented}
}

// get returns the first offered certificate that was issued by a CA the node names. If there is
// none, it returns the last one offered.
func (p *picker) get(cri *tls.CertificateRequestInfo) (*tls.Certificate, error) {
	pick := &p.offered[len(p.offered)-1]
	if len(cri.AcceptableCAs) > 0 {
		for i := range p.offered {
			if cri.SupportsCertificate(&p.offered[i]) == nil {
				pick = &p.offered[i]
				if p.presented != nil {
					p.presented(i)
				}
				break
			}
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.sent, p.asked = pick, cri.AcceptableCAs
	return pick, nil
}

// last returns the certificate presented last and the CAs the node asked for then, or nil if none
// was presented.
func (p *picker) last() (*tls.Certificate, [][]byte) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.sent, p.asked
}

// DialMaintenance connects to a node in maintenance mode at addr and presents one of
// t.ClientCertificates. It returns the connection, the node's Info and the fingerprint of its
// certificate, which a caller such as a Cluster API provider records. Info's MaintenanceGate says
// whom the node accepts.
//
// t must set exactly one of Fingerprint and Insecure, and may set Source. It must not set a cluster
// CA or Untrusted, because ErrBootstrapRefused already explains a refusal. With t.Insecure the node
// is trusted on first use: DialMaintenance reads the fingerprint over an unverified connection and
// then dials again, pinned to it.
//
// A node in normal mode fails with ErrInstalled. The connection is closed, but Info and the
// fingerprint are still returned so that a caller can use them, for example to warn about the
// node's release. This does not work with a pinned t.Fingerprint from maintenance mode: once
// installed, the node presents its node certificate and the call fails with the client's
// fingerprint error. Use DialInstalled then.
//
// A node whose image refuses the presented certificate fails with ErrBootstrapRefused and no Info.
func DialMaintenance(ctx context.Context, addr string, t Trust) (*client.Conn, *nodev1.InfoResponse, string, error) {
	switch {
	case t.ClusterCAs != nil || t.Name != "" || t.IgnoreValidity:
		return nil, nil, "", errors.New("a node in maintenance mode is verified by its certificate's fingerprint or insecurely, never by a cluster CA")
	case t.Untrusted != nil:
		return nil, nil, "", errors.New("a node in maintenance mode names no Untrusted; ErrBootstrapRefused explains refusals there")
	case t.Fingerprint != "" && t.Insecure:
		return nil, nil, "", errors.New("the trust names both a fingerprint and insecure")
	case t.Fingerprint == "" && !t.Insecure:
		return nil, nil, "", errors.New("the trust names neither a fingerprint nor insecure")
	}
	fingerprint := t.Fingerprint
	p := newPicker(t)
	if t.Insecure {
		probe, err := dial(addr, Trust{Insecure: true, Source: t.Source, ClientCertificates: t.ClientCertificates}, nil, p)
		if err != nil {
			return nil, nil, "", err
		}
		_, err = probe.Info(ctx, &nodev1.InfoRequest{})
		fingerprint = probe.Fingerprint()
		probe.Close()
		if err != nil {
			return nil, nil, "", maintenanceError(ctx, addr, p, err)
		}
	}
	conn, err := dial(addr, Trust{Fingerprint: fingerprint, Source: t.Source, ClientCertificates: t.ClientCertificates}, nil, p)
	if err != nil {
		return nil, nil, fingerprint, err
	}
	info, err := conn.Info(ctx, &nodev1.InfoRequest{})
	if err != nil {
		conn.Close()
		return nil, nil, fingerprint, maintenanceError(ctx, addr, p, err)
	}
	if info.Mode != nodev1.Mode_MODE_MAINTENANCE {
		conn.Close()
		return nil, info, fingerprint, ErrInstalled
	}
	return conn, info, fingerprint, nil
}

// maintenanceError maps an error to ErrBootstrapRefused when a node in maintenance mode refused the
// certificate p presented because it does not know the issuer. The new error names the CAs the node
// asked for. Any other error is returned as it is, also when p presented no certificate.
func maintenanceError(ctx context.Context, addr string, p *picker, err error) error {
	sent, asked := p.last()
	if sent == nil || !client.RefusesCertificate(ctx, err, addr, sent) {
		return err
	}
	if len(asked) == 0 {
		return fmt.Errorf("%w: %w", ErrBootstrapRefused, err)
	}
	return fmt.Errorf("%w: it accepts installers of %s alone, and none of the client certificates comes from it: %w", ErrBootstrapRefused, describeAcceptableCAs(asked), err)
}

// ErrNotInstalled is returned by DialInstalled for a node in maintenance mode. Either the node is
// not installed yet, or it has booted the image it is installing and the install has not finished.
var ErrNotInstalled = errors.New("the node is not installed: it runs in maintenance mode")

// ErrOtherNode is returned by DialInstalled for a node that is installed under another name than
// the one dialled.
var ErrOtherNode = errors.New("the node is installed under another name")

// DialInstalled connects to the installed node called name in the cluster of s, at addr, and
// presents cert. It verifies the node with the cluster CAs that s trusts, including those only
// accepted during a rotation, and with the cluster's node issuers. It returns the connection and
// the node's Info. On an error it returns neither.
//
// Info's RootHash identifies the image the node runs. If the first boot of a newly installed image
// was never found healthy, the node falls back to the image it booted from. It then answers in
// normal mode with the RootHash of that other image.
//
// A node fails with ErrOtherNode when its certificate, issued by the cluster CAs, is for another
// node, or when its Info names another node. If the cluster CAs did not issue the certificate, the
// call fails with the client's verification error. DialInstalled then asks the node for its mode
// over an unverified connection. If the node says it is in maintenance mode, the error wraps both
// ErrNotInstalled and the verification error. That answer is not authenticated, so a caller that
// acts on it must continue with DialMaintenance, which pins the node's fingerprint.
func DialInstalled(ctx context.Context, addr string, s clustersecrets.Secrets, name string, cert *tls.Certificate) (*client.Conn, *nodev1.InfoResponse, error) {
	t, err := TrustOf(s)
	if err != nil {
		return nil, nil, err
	}
	t.Name = name
	conn, err := Dial(addr, t, cert)
	if err != nil {
		return nil, nil, err
	}
	info, err := conn.Info(ctx, &nodev1.InfoRequest{})
	if err != nil {
		conn.Close()
		return nil, nil, installedError(ctx, addr, name, cert, err)
	}
	switch {
	case info.Mode != nodev1.Mode_MODE_NORMAL:
		conn.Close()
		return nil, nil, fmt.Errorf("%s: %w", addr, ErrNotInstalled)
	case info.NodeName != name:
		conn.Close()
		return nil, nil, fmt.Errorf("%w: the node at %s is %s, not %s", ErrOtherNode, addr, info.NodeName, name)
	}
	return conn, info, nil
}

// TrustOf returns the trust that verifies installed nodes of the secrets' cluster. It holds the
// cluster CAs and the node issuers, both the current ones and those accepted during a rotation.
func TrustOf(s clustersecrets.Secrets) (Trust, error) {
	pool, err := pki.BundlePool(s.CABundle())
	if err != nil {
		return Trust{}, fmt.Errorf("the secrets' cluster CAs: %w", err)
	}
	bundle, err := s.NodeIssuerBundle()
	if err != nil {
		return Trust{}, err
	}
	nodeIssuers, err := pki.ParseBundle(bundle)
	if err != nil {
		return Trust{}, fmt.Errorf("the node issuer of cluster %s: %w", s.Cluster, err)
	}
	return Trust{ClusterCAs: pool, NodeIssuers: nodeIssuers, Cluster: s.Cluster}, nil
}

// TrustBundleOf returns the trust bundle for a node of the secrets' cluster. It holds the cluster's
// name, CAs and node issuers, the trust generation and the cluster's signed lists. During a
// rotation of the cluster CA it also holds the cross certificate of the new CA.
func TrustBundleOf(s clustersecrets.Secrets) (*nodev1.TrustBundle, error) {
	bundle, err := s.NodeIssuerBundle()
	if err != nil {
		return nil, err
	}
	return &nodev1.TrustBundle{
		ClusterCa:   []byte(s.CABundle()),
		Cluster:     s.Cluster,
		NodeIssuer:  []byte(bundle),
		Generation:  s.TrustGeneration,
		Revocations: signedList(s.Revocations),
		Retired:     signedList(s.Retired),
		CrossSigned: []byte(s.CrossSigned()),
	}, nil
}

func signedList(l clustersecrets.SignedList) *nodev1.SignedList {
	return &nodev1.SignedList{Version: l.Version, List: l.List, Signature: l.Signature}
}

// installedError maps the error of an Info call to a node that DialInstalled verified by the
// cluster CAs. If the certificate is not valid for name, the result is ErrOtherNode. The client
// checks the chain first, so such a node does belong to the cluster. If the cluster CAs did not
// issue the certificate, installedError asks the node for its mode without verifying it, and
// returns ErrNotInstalled if the node says it is in maintenance mode. Any other error is returned
// as it is.
func installedError(ctx context.Context, addr, name string, cert *tls.Certificate, err error) error {
	if _, ok := errors.AsType[x509.HostnameError](err); ok {
		return fmt.Errorf("%w: the node at %s has no certificate for %s: %w", ErrOtherNode, addr, name, err)
	}
	if _, ok := errors.AsType[x509.UnknownAuthorityError](err); !ok {
		return err
	}
	probe, perr := Dial(addr, Trust{Insecure: true}, cert)
	if perr != nil {
		return err
	}
	defer probe.Close()
	if info, perr := probe.Info(ctx, &nodev1.InfoRequest{}); perr == nil && info.Mode == nodev1.Mode_MODE_MAINTENANCE {
		return fmt.Errorf("%s: %w: %w", addr, ErrNotInstalled, err)
	}
	return err
}
