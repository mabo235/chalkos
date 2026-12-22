package chalkd

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	nodev1 "github.com/chalkos-dev/chalkos/pkg/api/node/v1"
	"github.com/chalkos-dev/chalkos/pkg/atomicfile"
	"github.com/chalkos-dev/chalkos/pkg/installstate"
	"github.com/chalkos-dev/chalkos/pkg/pki"
	"github.com/chalkos-dev/chalkos/pkg/trustlists"
)

// NodeCertificate has an installed node's certificate and its trust: the cluster, its CAs and its
// node issuers. chalkd serves the certificate, and presents it when renewing it. Both can be
// replaced while chalkd runs, and new connections then use the new ones.
type NodeCertificate struct {
	// path has the chain and the key in one file, so a replacement switches both at once. caPath
	// has the cluster CAs, and trustPath the cluster and its node issuers.
	path, caPath, trustPath string

	// mu serialises replacements. current and trust are read without it.
	mu      sync.Mutex
	current atomic.Pointer[pki.NodeCredential]
	trust   atomic.Pointer[trust]
	// write replaces atomicfile.WriteFile for the trust's files in tests. It is nil otherwise.
	write func(path string, data []byte, perm fs.FileMode) error
	// changed is called, if set, when a new certificate or trust is in use. certificate is true for
	// a new certificate.
	changed atomic.Pointer[func(certificate bool)]
}

// OnChange sets f to be called after the certificate or the trust changed. certificate is true for
// a new certificate. f runs without n's lock.
func (n *NodeCertificate) OnChange(f func(certificate bool)) { n.changed.Store(&f) }

// notify calls the function set with OnChange, if there is one.
func (n *NodeCertificate) notify(certificate bool) {
	if f := n.changed.Load(); f != nil {
		(*f)(certificate)
	}
}

// PublicTrust returns the node's trust as the content of trust.json, which nodetrust reads.
func (n *NodeCertificate) PublicTrust() trustlists.File { return installstate.Trust(n.Trust()) }

// trust is what the node trusts:
//   - the cluster it belongs to, and the cluster's CAs, also as a pool; the first CA is the one
//     that issues
//   - the cluster's node issuers, the issuing one first; only their certificates make a peer a node
//     of the cluster
//   - the highest trust generation the node has seen, and the newest revocation list and retired
//     names
//   - during a rotation of the cluster CA, the new CA cross-signed by the old one, which the node
//     serves after its chain
//
// A node installed without a cluster trusts no node issuer.
type trust struct {
	bundle      string
	pool        *x509.CertPool
	cluster     string
	nodeIssuer  string
	nodeIssuers []*x509.Certificate
	generation  uint64
	lists
	crossSigned string
	cross       [][]byte
}

func newTrust(bundle string) (*trust, error) {
	pool, err := ClusterCAPool(bundle)
	if err != nil {
		return nil, err
	}
	return &trust{bundle: bundle, pool: pool}, nil
}

// trustOf checks a trust bundle. The cluster CAs must be roots with the name of the bundle's
// cluster. The node issuers must have that name too and be issued by the cluster CAs. The lists
// must be signed by one of the cluster CAs. Each cross certificate must be a cluster CA signed by
// another one.
func trustOf(b *nodev1.TrustBundle) (*trust, error) {
	t, err := newTrust(pki.Bundle(string(b.GetClusterCa())))
	if err != nil {
		return nil, err
	}
	if t.cluster = b.GetCluster(); t.cluster == "" {
		return nil, errors.New("the trust bundle names no cluster")
	}
	clusterCAs, err := pki.ParseBundle(t.bundle)
	if err != nil {
		return nil, fmt.Errorf("the cluster CA: %w", err)
	}
	for _, ca := range clusterCAs {
		if got := pki.ClusterCACluster(ca); got != t.cluster {
			return nil, fmt.Errorf("the cluster CA %s is not one of cluster %s", ca.Subject.CommonName, t.cluster)
		}
	}
	if t.nodeIssuer = pki.Bundle(string(b.GetNodeIssuer())); t.nodeIssuer == "" {
		return nil, errors.New("the trust bundle holds no node issuer")
	}
	if t.nodeIssuers, err = pki.ParseBundle(t.nodeIssuer); err != nil {
		return nil, fmt.Errorf("the node issuers: %w", err)
	}
	for _, ca := range t.nodeIssuers {
		if err := pki.VerifyNodeIssuer(pki.EncodeCertificate(ca.Raw), t.bundle); err != nil {
			return nil, fmt.Errorf("the node issuer %s: %w", ca.Subject.CommonName, err)
		}
		if got := pki.NodeIssuerCluster(ca); got != t.cluster {
			return nil, fmt.Errorf("the node issuer %s is not one of cluster %s", ca.Subject.CommonName, t.cluster)
		}
	}
	if t.lists, err = listsOf(b, clusterCAs); err != nil {
		return nil, err
	}
	if t.cross, err = crossOf(b.GetCrossSigned(), clusterCAs); err != nil {
		return nil, err
	}
	if len(t.cross) > 0 {
		t.crossSigned = string(b.GetCrossSigned())
	}
	t.generation = b.GetGeneration()
	return t, nil
}

// crossOf checks the PEM cross certificates of a trust bundle and returns them in DER. Each must be
// one of clusterCAs signed by another of them.
func crossOf(pem []byte, clusterCAs []*x509.Certificate) ([][]byte, error) {
	if len(pem) == 0 {
		return nil, nil
	}
	certs, err := pki.ParseBundle(string(pem))
	if err != nil {
		return nil, fmt.Errorf("the cross certificates: %w", err)
	}
	var ders [][]byte
	for _, cross := range certs {
		ok := slices.ContainsFunc(clusterCAs, func(ca *x509.Certificate) bool {
			return slices.ContainsFunc(clusterCAs, func(signer *x509.Certificate) bool {
				return !signer.Equal(ca) && pki.CheckCrossSigned(cross, ca, signer) == nil
			})
		})
		if !ok {
			return nil, fmt.Errorf("the cross certificate %s is not a cluster CA of the bundle signed by another", cross.Subject.CommonName)
		}
		ders = append(ders, cross.Raw)
	}
	return ders, nil
}

// proto converts the trust to a TrustBundle.
func (t *trust) proto() *nodev1.TrustBundle {
	return &nodev1.TrustBundle{
		ClusterCa: []byte(t.bundle), Cluster: t.cluster, NodeIssuer: []byte(t.nodeIssuer),
		Generation: t.generation, Revocations: t.revocations, Retired: t.retired, CrossSigned: []byte(t.crossSigned),
	}
}

// issues reports whether issuer is one of the cluster's node issuers. It compares keys. A rotation
// of the cluster CA signs a node issuer again with the same key, and the certificates issued before
// stay valid for the cluster.
func (t *trust) issues(issuer *x509.Certificate) bool {
	for _, ca := range t.nodeIssuers {
		if bytes.Equal(ca.RawSubjectPublicKeyInfo, issuer.RawSubjectPublicKeyInfo) {
			return true
		}
	}
	return false
}

// trustBundleOf returns the trust bundle made of trust.json and the cluster CAs of ca.crt.
func trustBundleOf(f trustlists.File, clusterCA []byte) *nodev1.TrustBundle {
	fromFile := func(l *trustlists.SignedList) *nodev1.SignedList {
		if l == nil {
			return nil
		}
		return &nodev1.SignedList{Version: l.Version, List: l.List, Signature: l.Signature}
	}
	return &nodev1.TrustBundle{
		ClusterCa: clusterCA, Cluster: f.Cluster, NodeIssuer: []byte(f.NodeIssuer),
		Generation: f.Generation, Revocations: fromFile(f.Revocations), Retired: fromFile(f.Retired),
		CrossSigned: []byte(f.CrossSigned),
	}
}

// ClusterCAPool returns the bundle's cluster CAs as a pool. It refuses a bundle with anything other
// than self-signed root CAs, or with a node issuer.
func ClusterCAPool(bundle string) (*x509.CertPool, error) {
	if _, err := pki.ValidateClusterCABundle(bundle); err != nil {
		return nil, fmt.Errorf("the cluster CA: %w", err)
	}
	return pki.BundlePool(bundle)
}

// LoadNodeCertificate reads an installed node's certificate from dir, the chalkd directory on
// STATE. It does not check the dates. A node still serves an expired certificate, so chalkctl node
// renew can reach it.
func LoadNodeCertificate(dir string) (*NodeCertificate, error) {
	clusterCA, err := os.ReadFile(filepath.Join(dir, installstate.CAFile))
	if err != nil {
		return nil, fmt.Errorf("read the cluster CA: %w", err)
	}
	t, err := newTrust(string(clusterCA))
	if err != nil {
		return nil, err
	}
	n := &NodeCertificate{path: filepath.Join(dir, installstate.NodeCertificateFile), caPath: filepath.Join(dir, installstate.CAFile), trustPath: filepath.Join(dir, installstate.TrustFile)}
	// Without trust.json the node knows no cluster and accepts no node peer.
	switch data, err := os.ReadFile(n.trustPath); {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return nil, fmt.Errorf("read the node's trust: %w", err)
	default:
		var f trustlists.File
		if err := json.Unmarshal(data, &f); err != nil {
			return nil, fmt.Errorf("parse %s: %w", installstate.TrustFile, err)
		}
		b := trustBundleOf(f, clusterCA)
		if t, err = trustOf(b); err != nil && len(b.CrossSigned) > 0 {
			// trust.json is written before ca.crt. A node that stopped between the two writes, at
			// the accept step of a cluster CA's rotation, has a cross certificate for a CA that is
			// not in ca.crt yet. The node starts without the cross certificate, and the next
			// delivery of the trust brings it back.
			b.CrossSigned = nil
			if t, err = trustOf(b); err == nil {
				log.Printf("starting without the cross certificate of %s, which no cluster CA of %s signs; a delivery of the node's trust brings it", installstate.TrustFile, installstate.CAFile)
			}
		}
		if err != nil {
			return nil, fmt.Errorf("the node's trust: %w", err)
		}
	}
	n.trust.Store(t)
	// A crash during a replacement leaves its temporary file behind, which contains a key.
	stale, _ := filepath.Glob(filepath.Join(dir, "."+installstate.NodeCertificateFile+".*"))
	for _, path := range stale {
		if err := os.Remove(path); err != nil {
			return nil, fmt.Errorf("remove an interrupted write of the node certificate: %w", err)
		}
	}
	data, err := os.ReadFile(n.path)
	if err != nil {
		return nil, fmt.Errorf("read the node certificate: %w", err)
	}
	// The file has both the chain and the key. Each parser reads only its own blocks.
	cred, err := pki.VerifyNode(string(data), string(data), t.bundle, time.Time{})
	if err != nil {
		return nil, fmt.Errorf("load the node certificate: %w", err)
	}
	n.current.Store(&cred)
	return n, nil
}

// Current returns the certificate served now.
func (n *NodeCertificate) Current() *pki.NodeCredential {
	return n.current.Load()
}

// ClusterCA returns the PEM certificates of the cluster CAs the node trusts. The first one is the
// one that issues.
func (n *NodeCertificate) ClusterCA() string {
	return n.trust.Load().bundle
}

// Cluster returns the cluster the node belongs to, or "" if the node trusts no node issuer.
func (n *NodeCertificate) Cluster() string {
	return n.trust.Load().cluster
}

// NodeIssuers returns the node issuers of the node's cluster. A peer with a certificate from one of
// them is a node of the cluster.
func (n *NodeCertificate) NodeIssuers() []*x509.Certificate {
	return n.trust.Load().nodeIssuers
}

// Trust returns the node's trust as a TrustBundle.
func (n *NodeCertificate) Trust() *nodev1.TrustBundle {
	return n.trust.Load().proto()
}

// ClientCAs returns the pool of cluster CAs that chalkd verifies clients against.
func (n *NodeCertificate) ClientCAs() *x509.CertPool {
	return n.trust.Load().pool
}

// CheckNodePeer refuses a node peer whose certificate is not from a node issuer of the node's own
// cluster. Each cluster has its own cluster CA, so a node of another cluster already fails the
// chain check. This is a second line of defence. chain is the verified chain, starting with the
// peer's certificate.
func (n *NodeCertificate) CheckNodePeer(chain []*x509.Certificate) error {
	t := n.trust.Load()
	if t.cluster == "" {
		return errors.New("the node knows no cluster, so it accepts no node peer")
	}
	if len(chain) < 2 || !t.issues(chain[1]) {
		return fmt.Errorf("a node of cluster %s must present a certificate from node issuer %s", t.cluster, t.cluster)
	}
	return nil
}

// ReplaceTrust makes the node trust the bundle. It refuses a bundle that would lock the node out or
// move it to another cluster:
//   - The cluster CAs do not verify the node's certificate, or one of keep, such as the caller's
//     client certificate.
//   - The bundle is for another cluster.
//   - None of the node issuers issued the node's certificate.
//   - No cluster CA in the bundle signed one of its lists, or a newer list that the node keeps.
//   - A list has the same version as the node's but other contents, so it comes from a diverged
//     secrets file.
//
// For each list and the trust generation, the node keeps the newer of its own and the bundle's. The
// trust is written to STATE before it is used, so it survives a restart. The cluster, node issuers
// and lists are written first, then the cluster CAs.
func (n *NodeCertificate) ReplaceTrust(b *nodev1.TrustBundle, keep ...*x509.Certificate) error {
	changed, err := n.replaceTrust(b, keep...)
	if changed {
		n.notify(false)
	}
	return err
}

// replaceTrust does the work of ReplaceTrust and reports whether the trust changed.
func (n *NodeCertificate) replaceTrust(b *nodev1.TrustBundle, keep ...*x509.Certificate) (bool, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	t, err := n.verifyTrust(b, keep...)
	if err != nil {
		return false, refusedTrust{err}
	}
	file, err := installstate.TrustJSON(t.proto())
	if err != nil {
		return false, err
	}
	old := n.trust.Load()
	if held, err := installstate.TrustJSON(old.proto()); err == nil && t.bundle == old.bundle && bytes.Equal(file, held) {
		return false, nil
	}
	// Write trust.json first. A node that stops between the two writes then loads the new node
	// issuers with the old cluster CAs. That works in every phase of a rotation, because the old
	// CAs issued them: when a cluster CA's rotation finishes, the old set already contains the new
	// CA. In the other order, the node could have a node issuer of the old cluster CA with only the
	// new CA, and chalkd refuses to start with that.
	if err := n.writeFile(n.trustPath, file, 0o644); err != nil {
		return false, fmt.Errorf("record the node's trust: %w", err)
	}
	if err := n.writeFile(n.caPath, []byte(t.bundle), 0o644); err != nil {
		return false, fmt.Errorf("record the cluster CAs: %w", err)
	}
	n.trust.Store(t)
	return true, nil
}

// writeFile writes a file on STATE atomically. Tests can make it fail.
func (n *NodeCertificate) writeFile(path string, data []byte, perm fs.FileMode) error {
	if n.write != nil {
		return n.write(path, data, perm)
	}
	return atomicfile.WriteFile(path, data, perm)
}

// CheckTrust makes the checks of ReplaceTrust without changing the node's trust.
func (n *NodeCertificate) CheckTrust(b *nodev1.TrustBundle, keep ...*x509.Certificate) error {
	if _, err := n.verifyTrust(b, keep...); err != nil {
		return refusedTrust{err}
	}
	return nil
}

// refusedTrust means that verifyTrust refused a bundle. A failure to record the trust is a
// different error.
type refusedTrust struct{ error }

func (r refusedTrust) Unwrap() error { return r.error }

// isRefusedTrust reports whether ReplaceTrust or CheckTrust refused the trust bundle itself.
func isRefusedTrust(err error) bool {
	_, ok := errors.AsType[refusedTrust](err)
	return ok
}

func (n *NodeCertificate) verifyTrust(b *nodev1.TrustBundle, keep ...*x509.Certificate) (*trust, error) {
	t, err := trustOf(b)
	if err != nil {
		return nil, err
	}
	// The node keeps the newer of its own lists and the bundle's. A bundle from an older secrets
	// file therefore cannot take back a revocation. One from a diverged file with the same version
	// is refused.
	held := n.trust.Load()
	came := t.lists
	if t.lists, err = t.lists.newer(held.lists); err != nil {
		return nil, err
	}
	t.generation = max(t.generation, held.generation)
	// If the node keeps its own newer list, the bundle's cluster CAs must verify it too. The end of
	// a cluster CA's rotation drops the CA that signed the old list. trust.json stores both
	// together, and a node can only load it if they match.
	if t.revocations != came.revocations || t.retired != came.retired {
		if _, err := trustOf(t.proto()); err != nil {
			return nil, fmt.Errorf("the node keeps newer lists than the bundle's: %w", err)
		}
	}
	if cluster := n.Cluster(); cluster != "" && t.cluster != cluster {
		return nil, fmt.Errorf("the node belongs to cluster %s; a node moves to another cluster by a reinstall", cluster)
	}
	if _, err := pki.NodeFile(*n.Current(), t.bundle); err != nil {
		return nil, fmt.Errorf("the cluster CAs do not verify the node's certificate: %w", err)
	}
	if !t.issues(n.issuer()) {
		return nil, errors.New("the node issuer of the trust bundle does not issue this node's certificate")
	}
	for _, cert := range keep {
		if _, err := cert.Verify(x509.VerifyOptions{Roots: t.pool, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}); err != nil {
			return nil, fmt.Errorf("the cluster CAs do not verify the certificate of %s, which would lose access: %w", cert.Subject.CommonName, err)
		}
	}
	return t, nil
}

// issuer returns the node issuer's certificate, which follows the node's in its chain.
func (n *NodeCertificate) issuer() *x509.Certificate {
	chain := n.Current().TLS.Certificate
	issuer, err := x509.ParseCertificate(chain[1])
	if err != nil {
		// Cannot happen: VerifyNode parsed it when the certificate was loaded or replaced.
		panic(err)
	}
	return issuer
}

// Fingerprint returns the SHA-256 of the certificate served now.
func (n *NodeCertificate) Fingerprint() string {
	return pki.Fingerprint(n.Current().Leaf.Raw)
}

// GetCertificate serves the current certificate with its chain. During a rotation of the cluster CA
// it adds the cross certificates. A client that trusts only the old cluster CA can then verify a
// node certificate of the new one.
func (n *NodeCertificate) GetCertificate(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	cert := n.Current().TLS
	if cross := n.trust.Load().cross; len(cross) > 0 {
		cert.Certificate = append(slices.Clip(cert.Certificate), cross...)
	}
	return &cert, nil
}

// GetClientCertificate presents the current certificate with its chain to another node.
func (n *NodeCertificate) GetClientCertificate(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
	return &n.Current().TLS, nil
}

// Replace switches to a new certificate. It must chain through a node issuer to a cluster CA and be
// valid now. It must also have the same name as the current one, so a node never serves another
// node's certificate. It is written to STATE before it is served, so it survives a restart.
func (n *NodeCertificate) Replace(chain, key string, now time.Time) error {
	_, err := n.ReplaceFrom(nil, chain, key, now)
	return err
}

// ReplaceFrom is Replace for a certificate that was requested while from was current. If from was
// replaced in the meantime, for example by chalkctl, the delivered certificate is the newer one.
// ReplaceFrom then changes nothing and returns false. A nil from replaces any current certificate.
func (n *NodeCertificate) ReplaceFrom(from *x509.Certificate, chain, key string, now time.Time) (bool, error) {
	replaced, err := n.replaceFrom(from, chain, key, now)
	if replaced {
		n.notify(true)
	}
	return replaced, err
}

func (n *NodeCertificate) replaceFrom(from *x509.Certificate, chain, key string, now time.Time) (bool, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if from != nil && n.Current().Leaf != from {
		return false, nil
	}
	cred, err := n.check(chain, key, now)
	if err != nil {
		return false, err
	}
	file, err := pki.NodeFile(cred, n.ClusterCA())
	if err != nil {
		return false, err
	}
	if err := atomicfile.WriteFile(n.path, file, 0o600); err != nil {
		return false, fmt.Errorf("record the node certificate: %w", err)
	}
	n.current.Store(&cred)
	return true, nil
}

// Check makes the checks of Replace without switching to the certificate.
func (n *NodeCertificate) Check(chain, key string, now time.Time) error {
	_, err := n.check(chain, key, now)
	return err
}

func (n *NodeCertificate) check(chain, key string, now time.Time) (pki.NodeCredential, error) {
	cred, err := pki.VerifyNode(chain, key, n.ClusterCA(), now)
	if err != nil {
		return pki.NodeCredential{}, err
	}
	if name, want := cred.Leaf.Subject.CommonName, n.Current().Leaf.Subject.CommonName; name != want {
		return pki.NodeCredential{}, fmt.Errorf("the new node certificate is for %q, not for this node, %q", name, want)
	}
	// The issuer must be a node issuer of the node's own cluster, or its peers would refuse the
	// node. It need not be in the node's trust yet. A node that missed most of a node issuer's
	// rotation gets a certificate of the new issuer first, and only then the trust in that issuer.
	if t := n.trust.Load(); t.cluster != "" {
		issuer, err := x509.ParseCertificate(cred.TLS.Certificate[1])
		if err != nil || pki.NodeIssuerCluster(issuer) != t.cluster {
			return pki.NodeCredential{}, fmt.Errorf("the new node certificate is not from a node issuer of cluster %s", t.cluster)
		}
	}
	return cred, nil
}

// errNoCertificate is returned by StaticCertificate's function when it has no certificate.
var errNoCertificate = errors.New("chalkd has no certificate to serve")

// StaticCertificate returns a certificate source that always serves cert, for maintenance mode.
func StaticCertificate(cert *tls.Certificate) func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	return func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
		if cert == nil {
			return nil, errNoCertificate
		}
		return cert, nil
	}
}
