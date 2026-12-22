package chalkd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"

	"google.golang.org/protobuf/encoding/protojson"

	checkv1 "github.com/chalkos-dev/chalkos/pkg/api/check/v1"
	"github.com/chalkos-dev/chalkos/pkg/check"
	"github.com/chalkos-dev/chalkos/pkg/config"
	"github.com/chalkos-dev/chalkos/pkg/contract"
	"github.com/chalkos-dev/chalkos/pkg/imagecheck"
	"github.com/chalkos-dev/chalkos/pkg/outputs"
)

// Check implements the chalkd check command. A running chalkd uses it to have another image check
// config before that image boots. Check reads a chalkos.check.v1 Input from stdin and writes the
// Result to stdout, both as protobuf JSON. It asks for facts on the Unix socket at socket.
//
// system is the image's NixOS system. Check uses only the etc in it, never the running image's
// /etc. Validators, renderers and checks run as child processes in the same sandbox. Their files
// are below dir, which Check removes afterwards.
//
// Refusals and faults of the image are part of the Result. Check returns an error only when its
// input or output fails.
func (s *Server) Check(ctx context.Context, system, socket, dir string, stdin io.Reader, stdout io.Writer) error {
	data, err := io.ReadAll(stdin)
	if err != nil {
		return fmt.Errorf("read the input: %w", err)
	}
	in := &checkv1.Input{}
	if err := protojson.Unmarshal(data, in); err != nil {
		return fmt.Errorf("the input: %w", err)
	}
	res := s.checkInput(ctx, system, dir, in, imagecheck.DialFacts(ctx, socket))
	out, err := protojson.Marshal(res)
	if err != nil {
		return err
	}
	_, err = stdout.Write(out)
	return err
}

// checkInput checks in with the files of the image at system.
func (s *Server) checkInput(ctx context.Context, system, dir string, in *checkv1.Input, f *imagecheck.RemoteFacts) *checkv1.Result {
	img, err := s.systemImage(system, in.GetPlatform(), dir)
	if err != nil {
		return &checkv1.Result{Error: err.Error()}
	}
	delivered, err := imagecheck.DecodeRedacted(in.GetDelivered())
	if err != nil {
		return &checkv1.Result{Error: fmt.Sprintf("the delivered documents: %v", err)}
	}
	old, err := imagecheck.DecodeRedacted(in.GetOld())
	if err != nil {
		return &checkv1.Result{Error: fmt.Sprintf("the old documents: %v", err)}
	}
	res, err := check.Run(ctx, img, check.Input{Node: in.GetNode(), Delivered: delivered, Old: old, Facts: f.For})
	refusal, refused := errors.AsType[*check.Refusal](err)
	switch {
	case refused:
		rr, _ := refusal.ReasonDetail()
		r := &checkv1.Refusal{Stage: string(refusal.Stage), Message: refusal.Message, Reason: rr.Name, Domain: rr.Domain}
		for _, f := range refusal.Failures {
			r.Failures = append(r.Failures, f.String())
		}
		return &checkv1.Result{Refusal: r, Identity: string(res.Identity)}
	case err != nil:
		return &checkv1.Result{Error: err.Error()}
	}
	// The rendered outputs are not needed, because the image renders them again when it boots.
	if res.Staged != nil {
		res.Staged.Discard()
	}
	docs, err := imagecheck.Encode(res.Documents)
	if err != nil {
		return &checkv1.Result{Error: err.Error()}
	}
	return &checkv1.Result{Documents: docs, Identity: string(res.Identity), Warnings: res.Warnings}
}

// systemImage returns the image at system, for checking config on platform. It reads the schemas
// with their rules, the validators and the outputs from the image's etc. Validators run and outputs
// are rendered below dir. No effects are planned, because the image is not running.
func (s *Server) systemImage(system, platform, dir string) (check.Image, error) {
	c, err := contract.Load(filepath.Join(system, contract.DefaultDir))
	if err != nil {
		return check.Image{}, err
	}
	img, err := imageOf(c, outputs.Renderer{Root: dir, Run: outputs.Direct{}, KeepOwner: true})
	if err != nil {
		return check.Image{}, fmt.Errorf("the image's rules: %w", err)
	}
	img.Target = config.Target{Platform: platform}
	return img, nil
}
