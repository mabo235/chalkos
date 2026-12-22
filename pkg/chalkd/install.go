package chalkd

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strings"
	"time"

	"connectrpc.com/connect/v2"

	nodev1 "github.com/chalkos-dev/chalkos/pkg/api/node/v1"
	"github.com/chalkos-dev/chalkos/pkg/api/node/v1/nodev1connect"
	"github.com/chalkos-dev/chalkos/pkg/chalkd/rpc"
	"github.com/chalkos-dev/chalkos/pkg/config"
	"github.com/chalkos-dev/chalkos/pkg/config/slot"
	"github.com/chalkos-dev/chalkos/pkg/hook"
	"github.com/chalkos-dev/chalkos/pkg/identity"
	"github.com/chalkos-dev/chalkos/pkg/install"
	"github.com/chalkos-dev/chalkos/pkg/installstate"
	"github.com/chalkos-dev/chalkos/pkg/ociimage"
	"github.com/chalkos-dev/chalkos/pkg/pki"
	"github.com/chalkos-dev/chalkos/pkg/reason"
	"github.com/chalkos-dev/chalkos/pkg/storage"
	"github.com/chalkos-dev/chalkos/pkg/uki"
	"github.com/chalkos-dev/chalkos/pkg/upgrade"
)

// Install installs the node, either in place or from the installer onto a disk. The installer's
// image follows the header in chunks, or is pulled from a registry.
//
// A pulled image is identified by the digest in the header. The pull uses the credentials of the
// delivered config's Registry for that host, and the image is checked against the header like a
// streamed one. Its contract layer has the repart definitions, schemas and flavor facts.
//
// In place, the node installs the image it runs or one it pulls. A pulled image goes into the
// inactive slot, as in an upgrade, and boots after the node is installed. Its own checker checks
// the config.
func (s *Server) Install(ctx context.Context, stream nodev1connect.NodeServiceInstallServerStream) (*nodev1.InstallResponse, error) {
	return s.install(ctx, boundIdle(ctx, stream, s.idleBound()))
}

// install implements Install for the requests of stream. It reads and checks the header before it
// takes s.mu, so a client that sends nothing holds no lock.
func (s *Server) install(ctx context.Context, stream requests[*nodev1.InstallRequest]) (*nodev1.InstallResponse, error) {
	h, err := readHeader(stream, (*nodev1.InstallRequest).GetHeader, "install")
	if err != nil {
		return nil, err
	}
	// Check that the target fits the mode before translating the config for its image.
	switch h.Target.(type) {
	case *nodev1.InstallHeader_InPlace:
		if s.Installer {
			return nil, rpc.Errorf(connect.CodeFailedPrecondition, "the installer installs nodes onto a disk; name the target disk")
		}
		// In place, the node installs the image it runs or one it pulls from a registry.
		if h.Image != nil && h.GetSource() == nil {
			return nil, rpc.Errorf(connect.CodeInvalidArgument, "an install in place takes no streamed image: name the image in a registry, which the node pulls")
		}
		if h.GetSource() != nil && h.Image == nil {
			return nil, rpc.Errorf(connect.CodeInvalidArgument, "the header describes no image of the source it names")
		}
	case *nodev1.InstallHeader_Disk:
		if !s.Installer {
			return nil, rpc.Errorf(connect.CodeFailedPrecondition, "the node runs its image already; install it in place")
		}
		if h.Image == nil {
			return nil, rpc.Errorf(connect.CodeInvalidArgument, "the installer needs the node's image to write to the target disk")
		}
	default:
		return nil, rpc.Errorf(connect.CodeInvalidArgument, "the install header names no target")
	}
	if h.Config == "" {
		return nil, rpc.Errorf(connect.CodeInvalidArgument, "the header delivers no config")
	}
	fence, err := installFence(ctx)
	if err != nil {
		return nil, err
	}
	if !s.mu.TryLock() {
		return nil, rpc.Errorf(connect.CodeAborted, "another install is running")
	}
	defer s.mu.Unlock()
	defer s.muBy.hold("an install")()
	if s.installed {
		return nil, rpc.Reasonf(connect.CodeFailedPrecondition, reason.InstalledAndReboots, "the node is installed and reboots")
	}
	// A pulled image comes with the contract that the config is translated with.
	contract := h.GetContract()
	var pull *ociimage.Pull
	if h.GetSource() != nil {
		var err error
		if pull, contract, err = s.pullInstall(ctx, stream, h); err != nil {
			log.Printf("install failed: %v", err)
			return nil, err
		}
		defer pull.Close()
	}
	// An image pulled for an install in place goes into the inactive slot and checks the config
	// there. If the node already runs that image, the running image checks the config, as without a
	// pull.
	var running []byte
	placing := false
	if _, ok := h.Target.(*nodev1.InstallHeader_InPlace); ok {
		if running, err = uki.RunningHash(s.Paths.Cmdline); err != nil {
			return nil, err
		}
		placing = pull != nil && !bytes.Equal(h.Image.GetRootHash(), running)
		if pull != nil && !placing {
			// The running image checks the config against its own contract. The header has none,
			// because its origin is the source.
			contract = nil
		}
	}
	declared := s.installDeclarations(contract)
	name, err := headerName(h)
	if err != nil {
		return nil, err
	}
	trust, trustFile, err := headerTrust(h)
	if err != nil {
		return nil, err
	}
	stored, err := s.installConfig(ctx, h, name, contract, s.Installer || placing)
	if err != nil {
		return nil, err
	}
	var id identity.Identity
	if err := json.Unmarshal(stored.Identity, &id); err != nil {
		return nil, fmt.Errorf("parse the identity: %w", err)
	}
	req := install.Request{
		Section:         id.Storage,
		NodeCertificate: h.NodeCertificate,
		NodeKey:         h.NodeKey,
		CA:              []byte(trust.bundle),
		Trust:           trustFile,
		FallbackSecret:  h.FallbackSecret,
		Fence:           fence,
	}
	switch target := h.Target.(type) {
	case *nodev1.InstallHeader_InPlace:
		if placing {
			log.Printf("installing in place %q with the root hash %x, pulled from %s", h.Image.GetImageId(), h.Image.GetRootHash(), h.GetSource().GetOci().GetReference())
			err = s.placeInPlace(ctx, h, declared, name, stored, req, pull)
			break
		}
		req.Config = stored
		src, herr := s.inPlaceHooks()
		if herr != nil {
			return nil, herr
		}
		if err := s.checkInstall(ctx, src, h, name, stored); err != nil {
			return nil, err
		}
		log.Print("installing in place")
		err = s.InPlace(ctx, req, running)
	case *nodev1.InstallHeader_Disk:
		d := target.Disk
		ref := storage.Ref{Path: d.Path, Selector: storage.Selector{Model: d.Model, Serial: d.Serial, WWN: d.Wwn, Size: d.Size, Type: d.Type}}
		img := imageHeader(h.Image)
		parts := chunks(stream)
		from := ""
		if pull != nil {
			parts, from = pull, ", pulled from "+h.GetSource().GetOci().GetReference()
		}
		log.Printf("installing %q with the root hash %x onto %s%s", img.ImageID, img.RootHash, ref, from)
		// This image is the first entry in the node's record of installed images.
		if req.Images, err = (upgrade.Images{}).Record(img.RootHash, img.Provenance, nil).Encode(); err != nil {
			return nil, fmt.Errorf("the record of the image's provenance: %w", err)
		}
		err = s.FromParts(ctx, install.PartsRequest{
			Request:           req,
			Target:            ref,
			Image:             img,
			Parts:             parts,
			SystemDefinitions: contract.GetSystemDefinitions(),
			WipeDisk:          h.WipeDisk,
			Check: func(ctx context.Context, st install.Store, system string) (install.Checked, error) {
				return s.installCheck(ctx, st, system, h, declared, name, stored.Delivered)
			},
		})
	}
	if err != nil {
		log.Printf("install failed: %v", err)
		return nil, refused("install", err)
	}
	s.installed = true
	log.Print("installed; rebooting")
	s.rebootSoon()
	return &nodev1.InstallResponse{}, nil
}

// installCheck makes the image that an install writes check docs with its own checker, for the node
// name and without a running config. st is the image's store and system its NixOS system. The image
// is in the target's slot A for the installer, and in the inactive slot for an install in place.
//
// The installer's machine has no STATE or volumes, so facts about those are null, but its hardware
// is the node's. In place, every fact is null, as when the running image checks.
//
// The image's delivery check then runs from st and gets the config and the header's trust.
// installCheck returns the image's config slot with the Secret values restored. Install holds s.mu.
func (s *Server) installCheck(ctx context.Context, st imageStore, system string, h *nodev1.InstallHeader, declared []byte, name string, docs []config.Document) (install.Checked, error) {
	root := h.GetImage().GetRootHash()
	next, warnings, err := s.checkWithImage(ctx, st, system, h.GetImage().GetPlatform(), name, imageCheck{delivered: docs, secret: h.FallbackSecret, image: root, writing: root, install: !s.Installer})
	if err != nil {
		return install.Checked{}, err
	}
	logWarnings(root, warnings)
	src, err := imageHooks(st, system)
	if err != nil {
		return install.Checked{}, err
	}
	if err := s.checkInstall(ctx, src, h, name, next); err != nil {
		return install.Checked{}, err
	}
	return install.Checked{Config: next}, nil
}

// placeInPlace installs the node in place with a pulled image that it does not run yet. req has the
// header's credentials. stored is chalkd's own translation of the config with the pulled image's
// schemas. InPlace uses it to check the request before anything changes, but the pulled image's
// checker decides.
//
// The steps are:
//  1. The slot writer of an upgrade writes the image into the inactive slot.
//  2. installCheck checks the delivered config with the image's store, and the image is staged.
//  3. STATE gets the storage and config slot from that check, and the image's
//     provenance.
//  4. The image is activated, and then the node is marked installed.
//
// A failed install can be repeated. The slot writer skips what it already wrote, and an image that
// is already staged is checked again. Install holds s.mu.
func (s *Server) placeInPlace(ctx context.Context, h *nodev1.InstallHeader, declared []byte, name string, stored slot.Stored, req install.Request, pull *ociimage.Pull) error {
	img := imageHeader(h.Image)
	slots := s.imageSlots()
	req.Config = stored
	var err error
	if req.Images, err = (upgrade.Images{}).Record(img.RootHash, img.Provenance, nil).Encode(); err != nil {
		return fmt.Errorf("the record of the image's provenance: %w", err)
	}
	req.Place = func(ctx context.Context) (install.Checked, error) {
		var checked install.Checked
		res, err := slots.Place(ctx, img, func(st imageStore, system string) error {
			var err error
			checked, err = s.installCheck(ctx, st, system, h, declared, name, stored.Delivered)
			return err
		}, pull)
		if err != nil {
			return install.Checked{}, err
		}
		// Only the node's known-good image can be staged without a check, and an install in place
		// never stages that.
		if len(checked.Config.Identity) == 0 {
			return install.Checked{}, fmt.Errorf("the image %x staged as %s did not check the config, so the install cannot go on: an upgrade or a rollback must replace the image in the inactive slot first", img.RootHash, res.Entry)
		}
		log.Printf("%x is staged as %s", img.RootHash, res.Entry)
		return checked, nil
	}
	req.ActivateImage = func(ctx context.Context) error {
		res, err := slots.ActivatePlaced(ctx, img.RootHash)
		if err != nil {
			return fmt.Errorf("activate %x: %w", img.RootHash, err)
		}
		log.Printf("%x boots next as %s", img.RootHash, res.Entry)
		return nil
	}
	return s.InPlace(ctx, req, img.RootHash)
}

// installDeclarations returns the material declarations of the image an install writes. c is that
// image's contract. It is nil for an install in place without a separate image, which uses the
// running image's.
func (s *Server) installDeclarations(c *nodev1.ImageContract) []byte {
	if c != nil {
		return c.GetSecrets()
	}
	if s.Loader.Contract != nil {
		return s.Loader.Contract.Secrets
	}
	return nil
}

// checkInstall runs the delivery check of the image an install writes. src has the image's hooks.
// The check gets the config in stored and the header's trust, for the node called name. An install
// delivers no materials; the node gets them with its first config apply.
func (s *Server) checkInstall(ctx context.Context, src hookSource, h *nodev1.InstallHeader, name string, stored slot.Stored) error {
	warnings, err := s.checkDelivery(ctx, src, name, hook.Delivery{
		Phase:           hook.PhaseInstall,
		Config:          deliveryConfig(stored.Version, stored.Documents),
		Trust:           hook.DeliveryTrust{Cluster: h.GetTrust().GetCluster(), Replaced: true, ClusterCA: pki.Bundle(string(h.GetTrust().GetClusterCa()))},
		NodeCertificate: len(h.NodeCertificate) > 0,
	})
	logWarnings(h.GetImage().GetRootHash(), warnings)
	return err
}

// pullInstall prepares the pull of an image from a registry, so the client sends no chunks. For
// credentials it uses the Registry of the image's host in the header's config, because a node in
// maintenance mode has no other config. If that Registry asks for them, it also uses the header's
// cluster CAs and node certificate (see installReader).
//
// Before anything changes, it fetches the manifest, header and contract layer. It returns the
// contract, which is pinned by the manifest's digest. The installer writes the image's boot loader
// to the target's ESP. An install in place keeps the node's boot loader, so its header has none.
// Install logs each refusal returned here.
func (s *Server) pullInstall(ctx context.Context, stream requests[*nodev1.InstallRequest], h *nodev1.InstallHeader) (*ociimage.Pull, *nodev1.ImageContract, error) {
	ref := h.GetSource().GetOci().GetReference()
	img := imageHeader(h.Image)
	if ref == "" {
		return nil, nil, rpc.Errorf(connect.CodeInvalidArgument, "the header's source names no image in a registry")
	}
	if err := img.Validate(); err != nil {
		return nil, nil, rpc.Errorf(connect.CodeInvalidArgument, "the image: %w", err)
	}
	switch {
	case s.Installer && img.BootLoader.Size == 0:
		return nil, nil, rpc.Errorf(connect.CodeInvalidArgument, "the image brings no boot loader, which an install writes to the ESP")
	case !s.Installer && img.BootLoader.Size != 0:
		return nil, nil, rpc.Errorf(connect.CodeInvalidArgument, "an install in place keeps the node's boot loader: the header must describe none")
	}
	if err := noChunks(stream, "an install"); err != nil {
		return nil, nil, err
	}
	docs, err := config.Parse(strings.NewReader(h.Config))
	if err != nil {
		return nil, nil, rpc.Errorf(connect.CodeInvalidArgument, "install: pull %s: parse the config: %w", ref, err)
	}
	pull, err := newPull(ctx, ref, img, docs, installReader(h))
	if err != nil {
		return nil, nil, rpc.Errorf(connect.CodeInvalidArgument, "install: %w", err)
	}
	c, err := pull.Contract()
	if err != nil {
		pull.Close()
		return nil, nil, rpc.Errorf(connect.CodeFailedPrecondition, "install: %w", err)
	}
	contract := &nodev1.ImageContract{Schemas: c.Schemas, SystemDefinitions: make(map[string]string, len(c.Definitions)), Orchestration: c.Orchestration, Hooks: c.Hooks, Secrets: c.Secrets, FlavorFacts: c.FlavorFacts}
	for name, data := range c.Definitions {
		contract.SystemDefinitions[name] = string(data)
	}
	return pull, contract, nil
}

// chunkMessage is a request that can carry a chunk of an image after the stream's header.
type chunkMessage interface {
	GetChunk() *nodev1.ImageChunk
}

// requests is the request stream of an install or an upgrade.
type requests[M any] interface {
	// Receive returns the next request, or an error matching io.EOF after the client closed its
	// side.
	Receive() (M, error)
}

// idleStream is how long the client of an install or an upgrade may send nothing before chalkd
// ends the call. ReadHeaderTimeout and IdleTimeout do not bound an open HTTP/2 stream.
const idleStream = 2 * time.Minute

// idleBound returns how long the client of an install or an upgrade may send nothing.
func (s *Server) idleBound() time.Duration { return cmp.Or(s.streamIdle, idleStream) }

// boundIdle limits how long each read of stream waits for the client to idle. ctx is the call's
// context. Each Receive sets the request's read deadline, which works for HTTP/2 streams as well as
// HTTP/1 connections. It clears the deadline when it returns, because one that passes between reads
// would also end an HTTP/2 stream's next read.
func boundIdle[M any](ctx context.Context, stream requests[M], idle time.Duration) requests[M] {
	rc, ok := ctx.Value(responseKey{}).(*http.ResponseController)
	if !ok {
		return stream
	}
	return idleRequests[M]{stream: stream, rc: rc, idle: idle}
}

// idleRequests is a request stream with the idle limit of boundIdle.
type idleRequests[M any] struct {
	stream requests[M]
	rc     *http.ResponseController
	idle   time.Duration
}

func (r idleRequests[M]) Receive() (M, error) {
	// If the connection does not support deadlines, the read has no limit.
	_ = r.rc.SetReadDeadline(time.Now().Add(r.idle))
	msg, err := r.stream.Receive()
	// A long time may pass before the call reads again, if it reads at all.
	_ = r.rc.SetReadDeadline(time.Time{})
	if errors.Is(err, os.ErrDeadlineExceeded) {
		return msg, rpc.Errorf(connect.CodeDeadlineExceeded, "the client sent nothing for %v", r.idle)
	}
	return msg, err
}

// refused returns the error for an install (what) that failed with err. The code is
// FAILED_PRECONDITION, except that an exceeded idle limit keeps DEADLINE_EXCEEDED.
func refused(what string, err error) error {
	if rpc.CodeOf(err) == connect.CodeDeadlineExceeded {
		return fmt.Errorf("%s: %w", what, err)
	}
	return rpc.Errorf(connect.CodeFailedPrecondition, "%s: %w", what, err)
}

// chunks returns a reader of the image in the requests that follow the stream's header.
func chunks[M chunkMessage](stream requests[M]) io.Reader {
	return &chunkReader{next: func() (*nodev1.ImageChunk, error) {
		msg, err := stream.Receive()
		if err != nil {
			return nil, err
		}
		return msg.GetChunk(), nil
	}}
}

// readHeader reads the first message of an install or upgrade (what), which must have its header.
func readHeader[M any, H comparable](stream requests[M], get func(M) H, what string) (H, error) {
	var none H
	msg, err := stream.Receive()
	if errors.Is(err, io.EOF) {
		return none, rpc.Errorf(connect.CodeInvalidArgument, "the %s request has no header", what)
	}
	if err != nil {
		return none, err
	}
	h := get(msg)
	if h == none {
		return none, rpc.Errorf(connect.CodeInvalidArgument, "the first %s message must be the header", what)
	}
	return h, nil
}

// logWarnings logs the warnings from checking config with the image of this root hash. The
// responses of an install and an upgrade have no field for warnings.
func logWarnings(rootHash []byte, warnings []string) {
	for _, w := range warnings {
		log.Printf("the config of %x: %s", rootHash, w)
	}
}

// noChunks refuses any request after the header, for an install or upgrade (what) that pulls its
// image from a registry. It returns after the client closed its side.
func noChunks[M any](stream requests[M], what string) error {
	_, err := stream.Receive()
	switch {
	case err == nil:
		return rpc.Errorf(connect.CodeInvalidArgument, "%s that pulls its image carries no chunks", what)
	case errors.Is(err, io.EOF):
		return nil
	}
	return err
}

// chunkReader reads an image from the chunks that follow a header. next returns the next message's
// chunk, or nil if the message has none. At the stream's end it returns an error matching io.EOF.
type chunkReader struct {
	next func() (*nodev1.ImageChunk, error)
	buf  []byte
}

func (r *chunkReader) Read(p []byte) (int, error) {
	for len(r.buf) == 0 {
		chunk, err := r.next()
		if errors.Is(err, io.EOF) {
			return 0, io.EOF
		}
		if err != nil {
			return 0, err
		}
		if chunk == nil {
			return 0, errors.New("a second header follows the image")
		}
		r.buf = chunk.Data
	}
	n := copy(p, r.buf)
	r.buf = r.buf[n:]
	return n, nil
}

// headerTrust checks the header's trust bundle. One of its node issuers must be the certificate that
// follows the node certificate in its chain. It returns the trust and trust.json's content.
func headerTrust(h *nodev1.InstallHeader) (*trust, []byte, error) {
	if h.GetTrust() == nil {
		return nil, nil, rpc.Errorf(connect.CodeInvalidArgument, "the header delivers no trust bundle")
	}
	t, err := trustOf(h.GetTrust())
	if err != nil {
		return nil, nil, rpc.Errorf(connect.CodeInvalidArgument, "the header's trust bundle: %w", err)
	}
	// The install checks the key, and the chain against the cluster CAs, before it changes
	// anything.
	chain, err := pki.ParseBundle(string(h.NodeCertificate))
	if err != nil || len(chain) < 2 || !t.issues(chain[1]) {
		return nil, nil, rpc.Errorf(connect.CodeInvalidArgument, "the node issuer of the trust bundle does not issue the header's node certificate")
	}
	file, err := installstate.TrustJSON(h.GetTrust())
	if err != nil {
		return nil, nil, err
	}
	return t, file, nil
}
