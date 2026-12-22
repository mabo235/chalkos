package chalkd

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/x509"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net"
	"strconv"
	"time"

	"connectrpc.com/connect/v2"

	nodev1 "github.com/chalkos-dev/chalkos/pkg/api/node/v1"
	"github.com/chalkos-dev/chalkos/pkg/chalkd/rpc"
	"github.com/chalkos-dev/chalkos/pkg/client"
	"github.com/chalkos-dev/chalkos/pkg/config"
	"github.com/chalkos-dev/chalkos/pkg/materials"
	"github.com/chalkos-dev/chalkos/pkg/pki"
	"github.com/chalkos-dev/chalkos/pkg/reason"
)

// errNoIssuer explains why a node cannot renew its own certificate: it has no node issuer, and its
// image does not configure a node to renew through. chalkctl node renew is then needed.
var errNoIssuer = errors.New("the node holds no node issuer and its image names no node to renew through; run chalkctl node renew")

// IssueNodeCertificate signs a node certificate for a calling node with this node's node issuer.
// The names come from the caller's own certificate.
func (s *Server) IssueNodeCertificate(ctx context.Context, req *nodev1.IssueNodeCertificateRequest) (*nodev1.IssueNodeCertificateResponse, error) {
	peer := rpc.Peer(ctx)
	if peer == nil {
		return nil, rpc.Errorf(connect.CodePermissionDenied, "IssueNodeCertificate signs for a calling node alone")
	}
	chain, err := s.issueFor(pki.NamesOf(peer), req.CertificateRequest, time.Now())
	if err != nil {
		return nil, err
	}
	log.Printf("issued a node certificate for %s", peer.Subject.CommonName)
	return &nodev1.IssueNodeCertificateResponse{CertificateChain: chain}, nil
}

// heldNodeIssuer returns the node issuer and its key from this node's materials. It returns false
// if there is none or if the node's trust issues with another one.
func (s *Server) heldNodeIssuer() (pki.CertKey, bool, error) {
	if s.Certificate == nil {
		return pki.CertKey{}, false, nil
	}
	f, err := materials.Read(materialsDir(s.Paths.StateDir), materials.NodeIssuer)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return pki.CertKey{}, false, nil
	case err != nil:
		return pki.CertKey{}, false, err
	case len(f.Key) == 0:
		return pki.CertKey{}, false, nil
	}
	held, err := pki.ParseCertificate(f.Cert)
	if err != nil {
		return pki.CertKey{}, false, fmt.Errorf("the node issuer the node holds: %w", err)
	}
	cas := s.Certificate.NodeIssuers()
	if len(cas) == 0 || !bytes.Equal(cas[0].RawSubjectPublicKeyInfo, held.RawSubjectPublicKeyInfo) {
		return pki.CertKey{}, false, nil
	}
	return pki.CertKey{Certificate: string(f.Cert), Key: string(f.Key)}, true, nil
}

// issueFor signs a node certificate for names with this node's node issuer. The key comes from the
// PKCS #10 request. The node's trust must allow issuing for the common name at now.
func (s *Server) issueFor(names pki.NodeNames, request []byte, now time.Time) (string, error) {
	nodeIssuer, ok, err := s.heldNodeIssuer()
	if err != nil {
		return "", err
	}
	if !ok {
		return "", rpc.Reasonf(connect.CodeFailedPrecondition, reason.NotAnIssuer, "%s holds no node issuer its trust issues with; ask a node that does", s.NodeName())
	}
	if err := s.Certificate.Issuable(names.CommonName, now); err != nil {
		return "", rpc.Reasonf(connect.CodePermissionDenied, reason.NotIssuable, "%w", err)
	}
	csr, err := x509.ParseCertificateRequest(request)
	if err != nil {
		return "", rpc.Reasonf(connect.CodeInvalidArgument, reason.BadCertificateRequest, "parse the certificate request: %w", err)
	}
	if err := csr.CheckSignature(); err != nil {
		return "", rpc.Reasonf(connect.CodeInvalidArgument, reason.BadCertificateRequest, "the certificate request is not signed with its key: %w", err)
	}
	pub, ok := csr.PublicKey.(*ecdsa.PublicKey)
	if !ok || pub.Curve != elliptic.P256() {
		return "", rpc.Reasonf(connect.CodeInvalidArgument, reason.BadCertificateRequest, "the certificate request's key is not ECDSA P-256")
	}
	chain, err := pki.SignNode(nodeIssuer, names, pub, now)
	if err != nil {
		return "", fmt.Errorf("issue the node certificate: %w", err)
	}
	return chain, nil
}

// IssueOwn obtains a renewed certificate for this node's key request. It uses the node's own node
// issuer, or else asks the node at the endpoint its image configures for renewals.
func (s *Server) IssueOwn(ctx context.Context, request []byte) (string, error) {
	_, held, err := s.heldNodeIssuer()
	if err != nil {
		return "", err
	}
	leaf := s.Certificate.Current().Leaf
	if held {
		// The authorizer checks callers for revocation, but this renewal has no caller. The node
		// must check its own certificate, so that a revoked node cannot renew itself.
		if err := s.Certificate.CheckRevoked(leaf); err != nil {
			return "", rpc.Reasonf(connect.CodePermissionDenied, reason.NotIssuable, "%s's certificate is refused: %w", leaf.Subject.CommonName, err)
		}
		return s.issueFor(pki.NamesOf(leaf), request, time.Now())
	}
	addrs, err := s.renewalAddresses()
	if err != nil {
		return "", err
	}
	var errs []error
	for _, addr := range addrs {
		chain, err := s.issueThrough(ctx, addr, request)
		if err == nil {
			return chain, nil
		}
		errs = append(errs, err)
	}
	return "", errors.Join(errs...)
}

// renewalAddresses returns the addresses where this node asks for a renewed certificate. They come
// from the Endpoint in the running config that the image's renewVia refers to. The port is the
// Endpoint's port with renewVia's port name, or chalkd's own port if none is set. Host names are
// not used, so a renewal needs no DNS.
func (s *Server) renewalAddresses() ([]string, error) {
	via := s.Loader.Contract.NodeCertificate.RenewVia
	if via == nil {
		return nil, errNoIssuer
	}
	_, running, found, err := s.runningSlot()
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, errors.New("the node runs no config, which names the Endpoint to renew through")
	}
	docs := config.Redact(running.Documents)
	name, err := via.Endpoint(docs, s.NodeName())
	if err != nil {
		return nil, err
	}
	e, err := config.Documents(running.Documents).Endpoint(name)
	if err != nil {
		return nil, fmt.Errorf("renew through the Endpoint %s: %w", name, err)
	}
	port := client.Port
	if p, ok := e.Port(via.Port); ok {
		port = strconv.Itoa(int(p))
	}
	var addrs []string
	for _, a := range e.Addresses {
		addrs = append(addrs, net.JoinHostPort(a.Unmap().String(), port))
	}
	if len(addrs) == 0 {
		return nil, fmt.Errorf("the Endpoint %s has no addresses to renew through", name)
	}
	return addrs, nil
}

// issueThrough asks the chalkd at addr for a node certificate, authenticating with this node's
// current one. The peer's certificate must come from a node issuer of this node's cluster. Any node
// of the cluster is accepted, because the endpoint may be a VIP or a name that is in no node
// certificate. renewNodeCertificate checks the returned certificate like any delivered one.
func (s *Server) issueThrough(ctx context.Context, addr string, request []byte) (string, error) {
	cert := s.Certificate
	roots, err := pki.BundlePool(cert.ClusterCA())
	if err != nil {
		return "", fmt.Errorf("the node's cluster CA: %w", err)
	}
	conn, err := client.Dial(addr, client.Options{Verify: client.NodeOfCluster(roots, cert.NodeIssuers()), GetClientCertificate: cert.GetClientCertificate})
	if err != nil {
		return "", err
	}
	// Renewals are months apart, so the connection is not kept open.
	defer conn.Close()
	resp, err := conn.IssueNodeCertificate(ctx, &nodev1.IssueNodeCertificateRequest{CertificateRequest: request})
	if err != nil {
		return "", fmt.Errorf("%s: %w", addr, err)
	}
	return resp.CertificateChain, nil
}

// Renews reports whether this node can renew its own certificate. It can if its image shares the
// node issuer's key with some of the cluster's nodes, or configures a node to renew through.
func (s *Server) Renews() (bool, error) {
	if s.Loader.Contract.NodeCertificate.RenewVia != nil {
		return true, nil
	}
	if s.Loader.Contract.Secrets == nil {
		return false, nil
	}
	d, err := materials.Decode(s.Loader.Contract.Secrets)
	if err != nil {
		return false, err
	}
	return d.SharesKey(materials.NodeIssuer), nil
}
