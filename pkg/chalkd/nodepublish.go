package chalkd

import (
	"context"
	"log"
	"path/filepath"
	"strings"
	"time"

	"github.com/chalkos-dev/chalkos/pkg/nodetrust"
	"github.com/chalkos-dev/chalkos/pkg/pki"
)

// publishTimeout limits the restarts that follow a new node certificate.
const publishTimeout = 2 * time.Minute

// nodeDir returns the directory with the node's public trust and certificate for the flavor's
// services. It is below the loader's run directory, which makes it /run/chalkos/node on a node.
func (s *Server) nodeDir() string {
	return filepath.Join(s.Loader.RunDir, filepath.Base(nodetrust.Dir))
}

// PublishNode writes the node's public trust and certificate for the flavor's services. It also
// registers nodeChanged to run whenever either changes. In maintenance mode the node has no
// certificate, and nothing is published.
func (s *Server) PublishNode() error {
	if s.Certificate == nil {
		return nil
	}
	s.Certificate.OnChange(s.nodeChanged)
	return s.writePublicTrust()
}

// writePublicTrust writes the node's cluster CAs, trust and certificate chain to nodeDir.
func (s *Server) writePublicTrust() error {
	var chain strings.Builder
	for _, der := range s.Certificate.Current().TLS.Certificate {
		chain.WriteString(pki.EncodeCertificate(der))
	}
	return nodetrust.Write(s.nodeDir(), s.Certificate.ClusterCA(), s.Certificate.PublicTrust(), chain.String())
}

// nodeChanged publishes the node's new trust or certificate. For a new certificate it also updates
// the copies of the units that are granted node. It then restarts those units, because a unit reads
// its credentials only when it starts.
func (s *Server) nodeChanged(certificate bool) {
	if err := s.writePublicTrust(); err != nil {
		log.Printf("publish the node's trust: %v", err)
	}
	if !certificate {
		return
	}
	changed, err := s.Loader.GrantMaterials()
	if err != nil {
		log.Printf("grant the node certificate: %v", err)
		return
	}
	if len(changed) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), publishTimeout)
	defer cancel()
	s.restartGranted(ctx, changed, nil)
}
