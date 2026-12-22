package chalkd

import (
	"context"
	"crypto/tls"
	"encoding/hex"
	"fmt"
	"strings"

	"connectrpc.com/connect/v2"
	"github.com/google/go-containerregistry/pkg/name"

	nodev1 "github.com/chalkos-dev/chalkos/pkg/api/node/v1"
	"github.com/chalkos-dev/chalkos/pkg/chalkd/rpc"
	"github.com/chalkos-dev/chalkos/pkg/config"
	"github.com/chalkos-dev/chalkos/pkg/config/slot"
	"github.com/chalkos-dev/chalkos/pkg/ociimage"
	"github.com/chalkos-dev/chalkos/pkg/pki"
	"github.com/chalkos-dev/chalkos/pkg/upgrade"
)

// pullParts returns the stream of the store, hash tree and UKI of the image h describes, pulled
// from ref. The pull uses the Mirror and Registry documents that registryDocuments chooses: those
// in text, or in the pending or running config if text is empty. It reads registries as the node
// does now, see registryReader.
//
// A pull that cannot start and config text that does not parse are errors of the request. A failure
// to read the pending config, the running config or the cluster CAs is an error of the node.
func (s *Server) pullParts(ctx context.Context, ref string, h upgrade.Header, text string) (*ociimage.Pull, error) {
	docs, err := s.registryDocuments(ref, text)
	if err != nil {
		return nil, err
	}
	reader, err := s.registryReader()
	if err != nil {
		return nil, err
	}
	pull, err := newPull(ctx, ref, h, docs, reader)
	if err != nil {
		return nil, rpc.Errorf(connect.CodeInvalidArgument, "%w", err)
	}
	return pull, nil
}

// newPull returns the stream of the store, hash tree, UKI and, if h has one, boot loader of the
// image h describes. It pulls from ref through the Mirror of ref's registry, with the Registry
// documents in docs, as ociimage.RegistrySources returns them for reader. Nothing is fetched until
// the stream or its contract is read.
func newPull(ctx context.Context, ref string, h upgrade.Header, docs []config.Document, reader ociimage.Reader) (*ociimage.Pull, error) {
	if _, err := name.NewDigest(ref, name.StrictValidation); err != nil {
		return nil, fmt.Errorf("%q is no image reference by digest, repository@sha256:…: %w", ref, err)
	}
	regs, err := config.RegistriesOf(docs, config.Documents(docs).Secrets().Lookup)
	if err != nil {
		return nil, fmt.Errorf("pull %s: the Registry and Mirror documents: %w", ref, err)
	}
	sources, err := ociimage.RegistrySources(ref, regs, reader)
	if err != nil {
		return nil, fmt.Errorf("pull %s: %w", ref, err)
	}
	want := ociimage.Header{
		ImageID: h.ImageID, RootHash: hex.EncodeToString(h.RootHash), Architecture: h.Architecture, Platform: h.Platform,
		Revision: h.Provenance.Revision, Tag: h.Provenance.Tag,
	}
	parts := []ociimage.Part{
		{MediaType: ociimage.StoreType, Part: h.Store},
		{MediaType: ociimage.HashTreeType, Part: h.Verity},
		{MediaType: ociimage.UKIType, Part: h.UKI},
	}
	if h.BootLoader.Size > 0 {
		parts = append(parts, ociimage.Part{MediaType: ociimage.BootLoaderType, Part: h.BootLoader})
	}
	return ociimage.NewPull(ctx, ref, sources, want, parts)
}

// registryDocuments returns the config whose Mirror and Registry documents are used to pull ref.
// That is text if set, else the pending config, else the running config as delivered. upgradeConfig
// chooses the image's config in the same order. The registry of a new image may only be in the
// pending config, and the image will boot with that config.
func (s *Server) registryDocuments(ref, text string) ([]config.Document, error) {
	if text != "" {
		docs, err := config.Parse(strings.NewReader(text))
		if err != nil {
			return nil, rpc.Errorf(connect.CodeInvalidArgument, "pull %s: parse the config: %w", ref, err)
		}
		return docs, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	pending, held, err := slot.Read(slot.Pending(s.Loader.Slots))
	if err != nil {
		return nil, fmt.Errorf("pull %s: read the pending config: %w", ref, err)
	}
	if held {
		// An admin stored the pending config, and chalkd has only parsed it. The image checks it
		// right after the pull, before the image can boot next.
		return pending.Delivered, nil
	}
	_, running, _, err := s.runningSlot()
	if err != nil {
		return nil, fmt.Errorf("pull %s: %w", ref, err)
	}
	return running.Delivered, nil
}

// registryReader returns the node's credentials for reading registries. It uses the current node
// certificate at each handshake, so a renewal during a pull does no harm. It has the cluster CAs
// the node trusts now, which are the old and new ones during a rotation. Without cluster CAs, a
// Registry with ca: cluster cannot be verified. It has no keychain, because chalkd authenticates
// only with Registry documents.
func (s *Server) registryReader() (ociimage.Reader, error) {
	var r ociimage.Reader
	if cas := s.clusterCAs(); strings.TrimSpace(cas) != "" {
		pool, err := pki.BundlePool(cas)
		if err != nil {
			return ociimage.Reader{}, fmt.Errorf("the cluster CAs: %w", err)
		}
		r.ClusterCAs = pool
	}
	if s.Certificate != nil {
		r.Certificate = s.Certificate.GetClientCertificate
	}
	return r, nil
}

// installReader returns the credentials for an install's pull. A node in maintenance mode has none
// of its own, so they are the cluster CAs of h's trust bundle and h's node certificate and key. The
// install checks them only after the pull. CAs that do not parse verify nothing, and a key that
// does not match fails the handshake with a host that asks for the certificate.
func installReader(h *nodev1.InstallHeader) ociimage.Reader {
	var r ociimage.Reader
	if pool, err := pki.BundlePool(string(h.GetTrust().GetClusterCa())); err == nil {
		r.ClusterCAs = pool
	}
	r.Certificate = func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
		cert, err := tls.X509KeyPair(h.GetNodeCertificate(), h.GetNodeKey())
		if err != nil {
			return nil, fmt.Errorf("the install's node certificate: %w", err)
		}
		return &cert, nil
	}
	return r
}
