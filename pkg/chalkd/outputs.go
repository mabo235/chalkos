package chalkd

import (
	"context"
	"errors"
	"log"

	"github.com/chalkos-dev/chalkos/pkg/check"
	"github.com/chalkos-dev/chalkos/pkg/config"
	"github.com/chalkos-dev/chalkos/pkg/outputs"
)

// renderOutputs renders, checks and stages img's outputs from docs for the node called name. With
// refuse, any failure refuses the whole delivery, and the node keeps serving its current outputs.
// Without it, as for a delivery that keeps the node's documents, failures are logged and the
// successful outputs are staged. The status records the failures unless dry is set.
//
// As in the image's checker, renderers get redacted documents. Their standard error goes only to
// the journal.
func (s *Server) renderOutputs(ctx context.Context, img check.Image, name string, docs config.Redacted, refuse, dry bool) (*outputs.Staged, error) {
	staged, err := img.Render(ctx, name, docs, refuse)
	r, ok := errors.AsType[*check.Refusal](err)
	if !ok {
		return staged, err
	}
	if !dry {
		s.recordRefused(err)
	}
	switch {
	case refuse:
		return nil, err
	case dry:
		log.Printf("%s; a dry run of a delivery that keeps the node's documents plans it all the same", r.Message)
	default:
		log.Printf("%s; the delivery keeps the node's documents, so it goes ahead", r.Message)
	}
	return staged, nil
}
