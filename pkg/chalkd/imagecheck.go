package chalkd

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"

	"connectrpc.com/connect/v2"

	checkv1 "github.com/chalkos-dev/chalkos/pkg/api/check/v1"
	"github.com/chalkos-dev/chalkos/pkg/chalkd/rpc"
	"github.com/chalkos-dev/chalkos/pkg/check"
	"github.com/chalkos-dev/chalkos/pkg/config"
	"github.com/chalkos-dev/chalkos/pkg/config/slot"
	"github.com/chalkos-dev/chalkos/pkg/contract"
	"github.com/chalkos-dev/chalkos/pkg/facts"
	"github.com/chalkos-dev/chalkos/pkg/imagecheck"
	"github.com/chalkos-dev/chalkos/pkg/reason"
	"github.com/chalkos-dev/chalkos/pkg/storage"
)

// imageStore is the store of an image that is not running, as upgrade.Store reads it, addressed by
// the image's own paths. Resolve returns where the file at such a path is on this node, following
// links within the image. Dir returns where the image's /nix/store is.
type imageStore interface {
	ReadFile(name string) ([]byte, error)
	Resolve(name string) (string, error)
	Dir() string
}

// imageCheck is config to check with the checker of an image that is not running.
type imageCheck struct {
	// delivered is the delivered config. The checker gets its Secret values as hashes. old is the
	// running slot's config, or empty for an install from the installer. Neither has defaults
	// filled in, so the checker compares them using its own defaults.
	delivered, old []config.Document
	// secret is the fallback secret. chalkd passes it only to facts that declare it.
	secret string
	// recorded, if set, replaces the storage recorded on STATE. It is the storage after a delivery
	// to the running image, before its slot is written.
	recorded *storage.Section
	// image is the root hash of the checking image, for its error messages. writing is the root
	// hash of the image whose slot is being written. A refusal of a storage change does not list
	// that image.
	image, writing []byte
	// install makes every fact null, as for an install in place. Data on STATE from an earlier
	// attempt does not belong to the node.
	install bool
}

// checkWithImage makes the image in the store st check c with its own chalkd. system is the image's
// NixOS system, and the check is for the node called name on platform. It returns the config slot
// for the image and the check's warnings. The caller holds s.mu.
//
// The running chalkd reads only facts.json of the image. The checker never sees Secret values, only
// their hashes. chalkd verifies that the hashes in the result match and then puts the delivered
// values back.
func (s *Server) checkWithImage(ctx context.Context, st imageStore, system, platform, name string, c imageCheck) (slot.Stored, []string, error) {
	res, err := s.runImageCheck(ctx, st, system, platform, name, c)
	if err != nil {
		return slot.Stored{}, nil, err
	}
	if r := res.GetRefusal(); r != nil {
		return slot.Stored{}, nil, s.imageRefusal(r, res.GetIdentity(), c.writing)
	}
	hashed, err := imagecheck.Decode(res.GetDocuments())
	if err != nil {
		return slot.Stored{}, nil, fmt.Errorf("the image's checker: %w", err)
	}
	docs, err := config.Restore(hashed, c.delivered)
	if err != nil {
		return slot.Stored{}, nil, fmt.Errorf("the image's checker gave back other documents than it got: %w", err)
	}
	version, err := config.Hash(c.delivered)
	if err != nil {
		return slot.Stored{}, nil, rpc.Errorf(connect.CodeInvalidArgument, "hash the config: %w", err)
	}
	return slot.Stored{Delivered: c.delivered, Documents: docs, Version: version, Identity: []byte(res.GetIdentity())}, res.GetWarnings(), nil
}

// runImageCheck runs the checker of the image in the store st on c and returns its result, which
// may be a refusal.
func (s *Server) runImageCheck(ctx context.Context, st imageStore, system, platform, name string, c imageCheck) (*checkv1.Result, error) {
	checker, err := st.Resolve(system + imagecheck.CheckerPath)
	if err != nil {
		return nil, fmt.Errorf("find the image's checker: %w", err)
	}
	f, err := s.stagedFacts(ctx, st, system, c)
	if err != nil {
		return nil, err
	}
	in := &checkv1.Input{Node: name, Platform: platform}
	if in.Delivered, err = imagecheck.Encode(config.Redact(c.delivered)); err != nil {
		return nil, rpc.Errorf(connect.CodeInvalidArgument, "encode the config: %w", err)
	}
	if in.Old, err = imagecheck.Encode(config.Redact(c.old)); err != nil {
		return nil, fmt.Errorf("encode the running config: %w", err)
	}
	run := s.CheckImage
	if run == nil {
		run = imagecheck.DefaultSandbox(filepath.Join(s.Paths.RunDir, "check"))
	}
	res, err := run.Run(ctx, imagecheck.Image{Store: st.Dir(), System: system, Checker: checker}, in, f)
	if err != nil {
		return nil, fmt.Errorf("run the image's checker: %w", err)
	}
	// An Error means that the checker could not do its work, for example because it cannot build
	// its system. Only a Refusal refuses the config.
	if e := res.GetError(); e != "" {
		return nil, fmt.Errorf("the image cannot check config: %s", e)
	}
	return res, nil
}

// imageRefusal returns the error for a config the image refused, in the same form as a refusal by
// the running image. On a node, a refusal by the rules also lists the volumes of the identity that
// other images' slots use, see elsewhere. The installer has neither volumes nor slots.
func (s *Server) imageRefusal(r *checkv1.Refusal, identity string, writing []byte) error {
	stage := check.Stage(r.GetStage())
	err := refusal(&check.Refusal{Stage: stage, Message: r.GetMessage(), Reason: reason.Reason{Domain: r.GetDomain(), Name: r.GetReason()}})
	if stage != check.StageRules || s.Installer {
		return err
	}
	if d, perr := s.parseIdentity(identity); perr == nil {
		return s.elsewhere(err, d.section, writing)
	}
	return err
}

// stagedFacts returns the facts that the image in the store st declares. chalkd loads them for the
// image's checker. They are files of this node, or commands from the image's store. The commands
// run in the facts sandbox with that store as /nix/store. Without a facts.json there are none.
func (s *Server) stagedFacts(ctx context.Context, st imageStore, system string, c imageCheck) (imagecheck.Facts, error) {
	defs := map[string]facts.Definition{}
	path := filepath.Join(system, contract.DefaultDir, contract.FactsFile)
	data, err := st.ReadFile(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return nil, fmt.Errorf("read the image's facts: %w", err)
	default:
		if defs, err = facts.Parse(path, data); err != nil {
			return nil, rpc.Errorf(connect.CodeFailedPrecondition, "the image's facts: %w", err)
		}
	}
	run := s.Facts
	if run == nil {
		run = facts.Sandbox{Store: st.Dir()}
	}
	l := facts.NewLoader(ctx, defs, run)
	l.Inputs = map[string]any{facts.FallbackSecret: c.secret}
	l.Install = c.install
	sf := servedFacts{l: l, overrides: map[string]any{}}
	if c.recorded != nil {
		sf.overrides["recorded"] = jsonValue(*c.recorded)
	}
	return sf, nil
}

// servedFacts loads the facts a checker asks for, each with the input from the checker. The
// overrides replace the node's own values. imagecheck asks for one fact at a time, which the Loader
// requires.
type servedFacts struct {
	l         *facts.Loader
	overrides map[string]any
}

func (f servedFacts) Fact(name string, input map[string]any) (any, error) {
	l := f.l.For(input)
	for k, v := range f.overrides {
		l.Override(k, v)
	}
	return l.Fact(name)
}
