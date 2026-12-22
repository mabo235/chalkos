package chalkd

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"

	"connectrpc.com/connect/v2"

	nodev1 "github.com/chalkos-dev/chalkos/pkg/api/node/v1"
	"github.com/chalkos-dev/chalkos/pkg/chalkd/rpc"
	"github.com/chalkos-dev/chalkos/pkg/check"
	"github.com/chalkos-dev/chalkos/pkg/config"
	"github.com/chalkos-dev/chalkos/pkg/config/slot"
	"github.com/chalkos-dev/chalkos/pkg/contract"
	"github.com/chalkos-dev/chalkos/pkg/outputs"
	"github.com/chalkos-dev/chalkos/pkg/pki"
	"github.com/chalkos-dev/chalkos/pkg/rules"
	"github.com/chalkos-dev/chalkos/pkg/schema"
)

// configure parses the YAML config documents in text into a config slot. The slot is for the node
// called name and the image t describes, as in check.Image.Stored.
func configure(name, text string, schemas *schema.Schemas, t config.Target) (slot.Stored, error) {
	docs, err := config.Parse(strings.NewReader(text))
	if err != nil {
		return slot.Stored{}, rpc.Errorf(connect.CodeInvalidArgument, "parse the config: %w", err)
	}
	c, err := check.Image{Schemas: schemas, Target: t}.Stored(name, docs)
	if err != nil {
		return slot.Stored{}, refusal(err)
	}
	return c, nil
}

// runningTarget returns the running image as a translation target, and its schemas.
func (s *Server) runningTarget() (config.Target, *schema.Schemas, error) {
	release := readOSRelease(s.Paths.OSRelease)
	return config.Target{Platform: release["CHALKOS_PLATFORM"]}, s.Loader.Contract.Schemas, nil
}

// runningImage returns the running image for checking config. The loader's renderer runs its
// programs. The image has no target, so a check that translates config must add the one from
// runningTarget.
func (s *Server) runningImage() (check.Image, error) {
	img, err := imageOf(s.Loader.Contract, s.Loader.Render)
	if err != nil {
		return check.Image{}, fmt.Errorf("the running image's rules: %w", err)
	}
	return img, nil
}

// imageOf returns the image of the contract c for checking config, with its schemas, change rules,
// validators and outputs. render runs its programs.
func imageOf(c *contract.Contract, render outputs.Renderer) (check.Image, error) {
	set, err := c.Rules()
	if err != nil {
		return check.Image{}, err
	}
	return check.Image{
		Schemas: c.Schemas, ChangeRules: set, Outputs: c.Outputs, Renderer: render,
		Validators: check.Programs{Defs: c.Validators, Render: render},
	}, nil
}

// refusal turns an image's refusal of config into the error chalkd answers with. A config set the
// image does not accept becomes "the config does not suit the image: ...", whichever image refused
// it. Other refusals keep the message of their stage. domainCodes provides the code, and
// check.Refusal.ReasonDetail the reason for the client, if there is one.
func refusal(err error) error {
	if r, ok := errors.AsType[*check.Refusal](err); ok && r.Stage == check.StageConfig {
		return fmt.Errorf("the config does not suit the image: %w", err)
	}
	return err
}

// refusalCode returns the code of an image's refusal of config. It is an invalid argument when the
// image does not accept the set, and a failed precondition when rules, validators or outputs refuse
// it.
func refusalCode(err error) (connect.Code, bool) {
	r, ok := err.(*check.Refusal)
	switch {
	case !ok:
		return 0, false
	case r.Stage == check.StageConfig:
		return connect.CodeInvalidArgument, true
	}
	return connect.CodeFailedPrecondition, true
}

// recordRefused records in the status which outputs refused a config, if err is such a refusal. A
// dry run must not call it.
func (s *Server) recordRefused(err error) {
	r, ok := errors.AsType[*check.Refusal](err)
	if !ok || r.Stage != check.StageOutputs {
		return
	}
	if err := outputs.RecordFailures(s.Loader.Render.Root, r.Failed); err != nil {
		log.Printf("record the outputs' failures: %v", err)
	}
}

// installConfig translates the config of an install header for the node called name. It returns the
// config slot of the installed image.
//
// For an install in place, the installed image is the running one. It checks the config with
// check.Run before anything changes. The check gets no old config and every fact is null, so a
// retried install does not read what an earlier attempt left on STATE. It plans no effects.
//
// byImage means that another image is installed, written by the installer or pulled by an install
// in place. The header and contract then describe that image, and this translation only provides
// the storage the install starts with. The image's own checker checks the config once its store is
// written, see installCheck.
func (s *Server) installConfig(ctx context.Context, h *nodev1.InstallHeader, name string, contract *nodev1.ImageContract, byImage bool) (slot.Stored, error) {
	var (
		t       config.Target
		schemas *schema.Schemas
		err     error
	)
	switch {
	case byImage:
		t, schemas, err = s.headerTarget(h, contract)
	case contract != nil:
		err = rpc.Errorf(connect.CodeInvalidArgument, "an install in place checks the config against the running image; the header must carry no schemas or flavor facts")
	default:
		t, schemas, err = s.runningTarget()
	}
	if err != nil {
		return slot.Stored{}, err
	}
	stored, err := configure(name, h.Config, schemas, t)
	if err != nil || byImage {
		return stored, err
	}
	img, err := s.runningImage()
	if err != nil {
		return slot.Stored{}, err
	}
	img.Target = t
	res, err := check.Run(ctx, img, check.Input{Node: name, Delivered: config.Redact(stored.Delivered), Facts: func(next, old config.Redacted) rules.Facts {
		f := s.factsFor(ctx, next, old, h.FallbackSecret)
		f.Install = true
		return f
	}})
	if err != nil {
		s.recordRefused(err)
		return slot.Stored{}, refusal(err)
	}
	// The node renders the outputs again at the next boot.
	if err := res.Staged.ClearFailures(); err != nil {
		log.Printf("clear the outputs' failures: %v", err)
	}
	res.Staged.Discard()
	return stored, nil
}

// headerName returns the name of the node that an install header installs. It is the subject of the
// node certificate in the header, which chalkctl issues to the node's name in the cluster files.
// The node has no certificate of its own yet, so this is the only source of the name. Every header
// has the certificate, because the install writes it as the node's credentials. The node issuer's
// certificate follows it in the same field.
func headerName(h *nodev1.InstallHeader) (string, error) {
	cert, err := pki.ParseCertificate(h.NodeCertificate)
	if err != nil {
		return "", rpc.Errorf(connect.CodeInvalidArgument, "the header's node certificate: %w", err)
	}
	if cert.Subject.CommonName == "" {
		return "", rpc.Errorf(connect.CodeInvalidArgument, "the header's node certificate names no node")
	}
	return cert.Subject.CommonName, nil
}

// headerTarget returns the image an install writes, and its schemas, as the header and contract
// describe them. chalkd translates the config with these before the image itself can check it,
// because the installer needs the result to lay out the target disk.
func (s *Server) headerTarget(h *nodev1.InstallHeader, contract *nodev1.ImageContract) (config.Target, *schema.Schemas, error) {
	if len(contract.GetSchemas()) == 0 {
		return config.Target{}, nil, rpc.Errorf(connect.CodeInvalidArgument, "the header carries config but not the schemas of the image it installs")
	}
	schemas, err := schema.LoadFiles(contract.GetSchemas())
	if err != nil {
		return config.Target{}, nil, rpc.Errorf(connect.CodeInvalidArgument, "the image's schemas: %w", err)
	}
	return config.Target{Platform: h.Image.GetPlatform()}, schemas, nil
}

// runningVersion returns the running image's config slot on STATE and the version of its config.
// The version is empty when the slot has none.
func (s *Server) runningVersion() (dir, version string, err error) {
	if dir, err = s.Loader.Slot(); err != nil {
		return "", "", fmt.Errorf("find the running image's config slot: %w", err)
	}
	if version, err = slot.Version(dir); err != nil {
		return "", "", fmt.Errorf("read the config's version: %w", err)
	}
	return dir, version, nil
}

// runningSlot returns the running image's config slot on STATE and its content. found is false when
// the slot is empty.
func (s *Server) runningSlot() (dir string, stored slot.Stored, found bool, err error) {
	if dir, err = s.Loader.Slot(); err != nil {
		return "", slot.Stored{}, false, fmt.Errorf("find the running image's config slot: %w", err)
	}
	if stored, found, err = slot.Read(dir); err != nil {
		return "", slot.Stored{}, false, fmt.Errorf("read the running image's config slot: %w", err)
	}
	return dir, stored, found, nil
}

// GetConfig returns the documents of a config slot as they were delivered. That is the slot of the
// running image, its previous one, or the staged image's. Without a staged image, the last is the
// pending config. Every secret value is replaced by its hash, so chalkctl can show what a delivery
// changes.
//
// GetConfig needs the same role as ApplyConfig. Names, addresses and the shape of the config tell
// an attacker as much as the values would.
func (s *Server) GetConfig(ctx context.Context, req *nodev1.GetConfigRequest) (*nodev1.GetConfigResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	dir, err := s.Loader.Slot()
	if err != nil {
		return nil, fmt.Errorf("find the running image's config slot: %w", err)
	}
	read, pending := slot.Read, false
	switch {
	case req.Staged && req.Previous:
		return nil, rpc.Errorf(connect.CodeInvalidArgument, "ask for the staged image's config or the running image's previous one, not both")
	case req.Staged:
		staged, err := s.stagedImage()
		if err != nil {
			return nil, fmt.Errorf("find the staged image: %w", err)
		}
		// Without a staged image, the next image is the one a later upgrade installs. It boots with
		// the pending config, if there is one.
		dir, pending = slot.Pending(s.Loader.Slots), staged == nil
		if staged != nil {
			dir = slot.Dir(s.Loader.Slots, staged)
		}
	case req.Previous:
		read = slot.ReadPrevious
	}
	stored, found, err := read(dir)
	if err != nil {
		return nil, fmt.Errorf("read the config slot: %w", err)
	}
	switch {
	case !found && req.Previous:
		return nil, rpc.Errorf(connect.CodeNotFound, "the node keeps no previous config of the running image")
	case !found && pending:
		return nil, rpc.Errorf(connect.CodeNotFound, "no image is staged, and the node holds no pending config")
	case !found:
		return nil, rpc.Errorf(connect.CodeNotFound, "STATE holds no config for the image")
	}
	e, err := config.Encode(config.Redact(stored.Delivered).Documents())
	if err != nil {
		return nil, fmt.Errorf("encode the config: %w", err)
	}
	return &nodev1.GetConfigResponse{Documents: e.Text, Version: stored.Version}, nil
}
