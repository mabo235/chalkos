// Package check checks a node's config in the same way as the image that will run it, without
// changing anything. A check has four stages, each a method of Image, in this order:
//
//  1. Translate: checks the documents against the schemas and the rules for the whole set, and
//     translates them into the node's identity;
//  2. Rules: evaluates the image's change rules against the config that the new one replaces;
//  3. Validate: runs the image's validators;
//  4. Render: runs the image's renderers and their checks.
//
// Each stage returns a *Refusal for a config it refuses. Any other error is a failure of the image
// or of the check itself. A check never sees a Secret's value. Rules, validators and renderers read
// config.Redacted, and the checks of secret references only need the Secrets' keys.
package check

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/chalkos-dev/chalkos/pkg/config"
	"github.com/chalkos-dev/chalkos/pkg/outputs"
	"github.com/chalkos-dev/chalkos/pkg/reason"
	"github.com/chalkos-dev/chalkos/pkg/rules"
	"github.com/chalkos-dev/chalkos/pkg/schema"
)

// Image has the parts of an image that a check needs: its schemas and the target its config
// translates for, its change rules, effects and validators, and its outputs with the renderer that
// runs their programs. A stage whose part is nil checks nothing.
type Image struct {
	Schemas     *schema.Schemas
	Target      config.Target
	ChangeRules *rules.Set
	Effects     Effects
	Validators  Validators
	Outputs     map[string]outputs.Definition
	Renderer    outputs.Renderer
}

// Validators are the validators that an image runs on a config. A node uses Programs. Where a
// program can only run validators that are linked into it, it uses Linked.
type Validators interface {
	// Validate runs each validator on in. It returns the failures of the validators that refused
	// the config or did not complete. An error means that the runner itself failed.
	Validate(ctx context.Context, in outputs.Input) ([]outputs.Failure, error)
}

// Programs are the validators that an image declares, by name. Render runs their programs.
type Programs struct {
	Defs   map[string]outputs.Validator
	Render outputs.Renderer
}

// Validate runs the programs of p.
func (p Programs) Validate(ctx context.Context, in outputs.Input) ([]outputs.Failure, error) {
	return p.Render.Validate(ctx, p.Defs, in)
}

// Linked are validators that are linked into the checking program and run in-process.
type Linked []outputs.LinkedValidator

// Validate runs the validators in the order given. Its error is always nil.
func (l Linked) Validate(_ context.Context, in outputs.Input) ([]outputs.Failure, error) {
	return outputs.RunLinked(l, in), nil
}

// Stage is the step of a check that refused a config.
type Stage string

const (
	// StageConfig is the translation, with the checks of the schemas and of the whole set.
	StageConfig Stage = "config"
	// StageRules is the image's change rules. A rule that cannot be evaluated also refuses the
	// config.
	StageRules Stage = "rules"
	// StageValidators is the image's validators. One that fails also refuses the config.
	StageValidators Stage = "validators"
	// StageOutputs is the image's renderers and their checks.
	StageOutputs Stage = "outputs"
)

// Refusal says which stage refused a config and why. Failures has the change rules that were not
// met (StageRules). Failed has the validators or outputs that failed.
//
// Reason is the reason reported to the client. It is the reason of the first failed rule that has
// one. For a refusal reported by an image's checker, it is the reason that ReasonDetail returned
// there.
type Refusal struct {
	Stage    Stage
	Message  string
	Failures []rules.Failure
	Failed   []outputs.Failure
	Reason   reason.Reason
}

func (r *Refusal) Error() string { return r.Message }

// Lasting reports whether the image refuses the config itself, so that the refusal stands until the
// config or the image changes. This is the case for a set that the translation refuses, for change
// rules that are not met, and for a validator or output that reports refusals of the documents.
//
// A refusal is not lasting if a rule could not be evaluated, a fact could not be loaded, or a
// program failed without saying what it refuses.
func (r *Refusal) Lasting() bool {
	return r.Stage == StageConfig || len(r.Failures) > 0 ||
		slices.ContainsFunc(r.Failed, func(f outputs.Failure) bool { return len(f.Refusals) > 0 })
}

// ReasonDetail returns the reason to report to the client, and metadata with configRefused "true".
// The reason is Reason if it is set, or reason.ConfigRefused for another lasting refusal. Otherwise
// both are empty.
func (r *Refusal) ReasonDetail() (reason.Reason, map[string]string) {
	switch {
	case !r.Reason.IsZero():
		return r.Reason, reason.ConfigRefusedMetadata()
	case r.Lasting():
		return reason.ConfigRefused, reason.ConfigRefusedMetadata()
	}
	return reason.Reason{}, nil
}

// Rules checks in.Documents against the image's change rules, which compare it with in.Old. The
// config is also refused if a rule cannot be evaluated or a fact it reads cannot be loaded. Without
// in.Facts, the rules that read facts do not run.
func (img Image) Rules(in rules.Input) error {
	if img.ChangeRules == nil {
		return nil
	}
	failures, err := img.ChangeRules.Evaluate(in)
	if err != nil {
		return &Refusal{Stage: StageRules, Message: err.Error()}
	}
	if len(failures) > 0 {
		r := &Refusal{Stage: StageRules, Message: rules.Refusal(failures, in.Node), Failures: failures}
		if i := slices.IndexFunc(failures, func(f rules.Failure) bool { return !f.Reason.IsZero() }); i >= 0 {
			r.Reason = failures[i].Reason
		}
		return r
	}
	return nil
}

// Validate runs the image's validators for the given node on docs, a config set with its defaults.
// The config is refused if a validator refuses it or fails.
func (img Image) Validate(ctx context.Context, node string, docs config.Redacted) error {
	if img.Validators == nil {
		return nil
	}
	failed, err := img.Validators.Validate(ctx, img.input(node, docs))
	if err != nil {
		return fmt.Errorf("the image's validators: %w", err)
	}
	if len(failed) > 0 {
		return &Refusal{Stage: StageValidators, Message: outputs.Message(failed), Failed: failed}
	}
	return nil
}

// Render renders, checks and stages every output of the image from docs, without changing anything
// that a service reads. If an output fails and refuse is true, everything staged is discarded. If
// refuse is false, Render returns the outputs that passed along with the refusal, so that a
// delivery can apply them.
func (img Image) Render(ctx context.Context, node string, docs config.Redacted, refuse bool) (*outputs.Staged, error) {
	staged, failed := img.Renderer.Render(ctx, img.Outputs, img.input(node, docs))
	if len(failed) == 0 {
		return staged, nil
	}
	err := &Refusal{Stage: StageOutputs, Message: outputs.Message(failed), Failed: failed}
	if refuse {
		staged.Discard()
		return nil, err
	}
	return staged, err
}

// input returns the input for the image's programs: docs for the given node.
func (img Image) input(node string, docs config.Redacted) outputs.Input {
	return outputs.Input{Node: node, Documents: docs, Schemas: img.Schemas}
}

// Input is a config to check for the node Node.
//
// Old is the config that Delivered replaces, either as delivered or with the defaults of the
// checking image. It is empty at an install. Facts is required by Run, and loads each fact when a
// rule first reads it.
//
// Compare has the states that the effects compare the config with. This is the config the node
// runs, or a baseline and what later failed deliveries applied. If it is empty, no effects are
// planned.
type Input struct {
	Node      string
	Delivered config.Redacted
	Old       config.Redacted
	Facts     func(next, old config.Redacted) rules.Facts
	Compare   []Comparison
}

// Result is a config that passed: its documents with defaults, its identity as JSON, its staged
// outputs and the plan of its delivery. Warnings lists effect rules that could not be evaluated;
// the plan includes their effects anyway. The caller must discard Staged or swap it in.
type Result struct {
	Documents config.Redacted
	Identity  []byte
	Staged    *outputs.Staged
	Plan      Plan
	Warnings  []string
}

// errNoFacts is returned for an Input without Facts.
var errNoFacts = errors.New("the check has no facts to give the rules")

// Run runs every stage on in.Delivered and plans the effects. If the config is refused, the error
// is a *Refusal. If that happens after the translation, the result still has the documents and the
// identity, so that a caller can refer to them.
func Run(ctx context.Context, img Image, in Input) (Result, error) {
	if in.Facts == nil {
		return Result{}, errNoFacts
	}
	docs, id, err := img.TranslateRedacted(in.Node, in.Delivered)
	if err != nil {
		return Result{}, err
	}
	identity, err := encodeIdentity(id)
	if err != nil {
		return Result{}, err
	}
	res, err := RunTranslated(ctx, img, in, docs)
	res.Identity = identity
	return res, err
}

// RunTranslated runs the stages of Run that follow the translation, on docs and not on
// in.Delivered. The result has no identity. It is for documents that Image.CheckRedacted checked as
// a set, such as those in an image's tests.
func RunTranslated(ctx context.Context, img Image, in Input, docs config.Redacted) (Result, error) {
	if in.Facts == nil {
		return Result{}, errNoFacts
	}
	res := Result{Documents: docs}
	old := in.Old.Defaulted(img.Schemas)
	if err := img.Rules(rules.Input{Documents: docs, Old: old, Node: in.Node, Facts: in.Facts(docs, old)}); err != nil {
		return res, err
	}
	if err := img.Validate(ctx, in.Node, docs); err != nil {
		return res, err
	}
	staged, err := img.Render(ctx, in.Node, docs, true)
	if err != nil {
		return res, err
	}
	o, warnings, err := Due(img.Effects, Delivery{Node: in.Node, Documents: docs, Schemas: img.Schemas, Outputs: staged.States()}, in.Compare)
	if err != nil {
		staged.Discard()
		return res, err
	}
	plan, err := PlanOf(img.Effects, o)
	if err != nil {
		staged.Discard()
		return res, err
	}
	res.Staged, res.Plan, res.Warnings = staged, plan, warnings
	return res, nil
}
