package chalkd

import (
	"context"
	"crypto/x509"
	"log"

	"connectrpc.com/connect/v2"

	nodev1 "github.com/chalkos-dev/chalkos/pkg/api/node/v1"
	"github.com/chalkos-dev/chalkos/pkg/chalkd/rpc"
	"github.com/chalkos-dev/chalkos/pkg/pki"
)

// UpdateTrust gives the node a newer trust bundle without a config delivery, for example for an
// urgent revocation. The bundle is handled like the trust in a delivery: the node keeps the newer
// version of each list and the higher generation. It then closes the connections of
// peers that the node now refuses.
//
// The node issuer in the node's materials must be in the bundle, as in a delivery of only trust. An
// older bundle stores nothing new. The response has the trust state the node ends up with.
func (s *Server) UpdateTrust(ctx context.Context, req *nodev1.UpdateTrustRequest) (*nodev1.UpdateTrustResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	defer s.muBy.hold("a trust update")()
	if err := rpc.FenceStill(ctx); err != nil {
		return nil, err
	}
	if req.Trust == nil {
		return nil, rpc.Errorf(connect.CodeInvalidArgument, "the request carries no trust bundle")
	}
	if s.Certificate == nil {
		return nil, rpc.Errorf(connect.CodeFailedPrecondition, "the node serves no node certificate the cluster CAs would verify")
	}
	if err := s.checkHeldNodeIssuer(req.Trust); err != nil {
		return nil, err
	}
	if err := s.Certificate.ReplaceTrust(req.Trust, peerOf(ctx)...); err != nil {
		return nil, err
	}
	st := s.Certificate.TrustState()
	log.Printf("trust of cluster %s at generation %d: revocations v%d, retired v%d", st.GetCluster(), st.GetGeneration(),
		st.GetRevocationsVersion(), st.GetRetiredVersion())
	return &nodev1.UpdateTrustResponse{State: st, Closed: s.closeRefused()}, nil
}

// closeRefused closes the connections of peers that the node now refuses. It makes the checks of a
// request: the cluster CAs, the node issuers and the node's lists.
func (s *Server) closeRefused() []string {
	if s.CloseRefused == nil || s.Certificate == nil {
		return nil
	}
	return s.CloseRefused(func(presented []*x509.Certificate) error {
		chains, err := s.verifyClient(presented)
		if err != nil {
			return err
		}
		role, _ := pki.ClientRole(chains)
		return s.checkPeer(role, chains[0])
	})
}
