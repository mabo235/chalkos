package chalkd

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"io/fs"
	"time"

	"connectrpc.com/connect/v2"

	nodev1 "github.com/chalkos-dev/chalkos/pkg/api/node/v1"
	"github.com/chalkos-dev/chalkos/pkg/materials"

	"github.com/chalkos-dev/chalkos/pkg/chalkd/rpc"
	"github.com/chalkos-dev/chalkos/pkg/pki"
)

// trustFor returns the cluster CAs the node will trust after the request. These are the ones in the
// delivered trust bundle, after the same checks as in NodeCertificate.ReplaceTrust. Without a
// delivered bundle, they are the node's current ones.
func (s *Server) trustFor(ctx context.Context, delivered *nodev1.TrustBundle) (string, error) {
	switch {
	case delivered == nil:
		return s.clusterCAs(), nil
	case s.Certificate == nil:
		return "", rpc.Errorf(connect.CodeFailedPrecondition, "the node serves no node certificate the cluster CAs would verify")
	}
	if err := s.Certificate.CheckTrust(delivered, peerOf(ctx)...); err != nil {
		return "", err
	}
	return pki.Bundle(string(delivered.GetClusterCa())), nil
}

// checkMaterialsTrust refuses materials of a cluster other than the one the node belongs to after
// the delivery. It also refuses a node issuer in the materials that the node does not trust,
// because a node may only have the key of its own cluster's node issuer. delivered is the request's
// trust bundle, or nil to use the node's own.
func (s *Server) checkMaterialsTrust(m *nodev1.Materials, delivered *nodev1.TrustBundle) error {
	if m == nil {
		return s.checkHeldNodeIssuer(delivered)
	}
	var t *trust
	switch {
	case delivered != nil:
		var err error
		if t, err = trustOf(delivered); err != nil {
			return rpc.Errorf(connect.CodeInvalidArgument, "%w", err)
		}
	case s.Certificate != nil:
		t = s.Certificate.trust.Load()
	default:
		return nil
	}
	return t.checkMaterials(m)
}

// checkHeldNodeIssuer refuses a trust bundle that was delivered without materials and lacks the
// node issuer in the node's materials. Otherwise the node would keep issuing node certificates that
// its peers no longer accept. Node issuers are compared by their keys.
func (s *Server) checkHeldNodeIssuer(delivered *nodev1.TrustBundle) error {
	if delivered == nil {
		return nil
	}
	held, err := materials.Read(materialsDir(s.Paths.StateDir), materials.NodeIssuer)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	cert, err := pki.ParseCertificate(held.Cert)
	if err != nil {
		return fmt.Errorf("the node issuer the node's materials hold: %w", err)
	}
	t, err := trustOf(delivered)
	if err != nil {
		return rpc.Errorf(connect.CodeInvalidArgument, "%w", err)
	}
	if !t.issues(cert) {
		return rpc.Errorf(connect.CodeInvalidArgument, "the node's materials hold the node issuer %s, which the trust bundle leaves out; deliver its new node issuer first, with chalkctl config apply --materials", cert.Subject.CommonName)
	}
	return nil
}

// checkMaterials refuses materials of a cluster other than the trust's, and a node issuer in them
// that is not one of the trust's node issuers.
func (t *trust) checkMaterials(m *nodev1.Materials) error {
	if m == nil || t.cluster == "" {
		return nil
	}
	if m.GetCluster() != t.cluster {
		return rpc.Errorf(connect.CodeFailedPrecondition, "the materials are of cluster %s, but the node belongs to cluster %s", m.GetCluster(), t.cluster)
	}
	for _, mat := range m.GetMaterials() {
		if mat.GetName() != materials.NodeIssuer {
			continue
		}
		cert, err := pki.ParseCertificate(mat.GetCurrent())
		if err != nil {
			return rpc.Errorf(connect.CodeInvalidArgument, "the material nodeIssuer: %w", err)
		}
		if !t.issues(cert) {
			return rpc.Errorf(connect.CodeInvalidArgument, "the material nodeIssuer is %s, which is not a node issuer of cluster %s the node trusts", cert.Subject.CommonName, t.cluster)
		}
	}
	return nil
}

// peerOf returns the verified client certificate of the call, if there is one.
func peerOf(ctx context.Context) []*x509.Certificate {
	if peer := rpc.Peer(ctx); peer != nil {
		return []*x509.Certificate{peer}
	}
	return nil
}

// checkNodeCertificate refuses an invalid node certificate before anything changes, with the same
// checks as NodeCertificate.Replace. It accepts a request without one.
func (s *Server) checkNodeCertificate(chain, key []byte) error {
	if len(chain) == 0 && len(key) == 0 {
		return nil
	}
	if s.Certificate == nil {
		return rpc.Errorf(connect.CodeFailedPrecondition, "the node serves no node certificate to replace")
	}
	if err := s.Certificate.Check(string(chain), string(key), time.Now()); err != nil {
		return rpc.Errorf(connect.CodeInvalidArgument, "%w", err)
	}
	return nil
}
