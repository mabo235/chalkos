package chalkd

import (
	"context"
	"errors"
	"fmt"
	"log"
	"slices"
	"time"

	"connectrpc.com/connect/v2"

	"github.com/chalkos-dev/chalkos/pkg/atomicfile"
	"github.com/chalkos-dev/chalkos/pkg/chalkd/rpc"
	"github.com/chalkos-dev/chalkos/pkg/check"
	"github.com/chalkos-dev/chalkos/pkg/config"
	"github.com/chalkos-dev/chalkos/pkg/effects"
	"github.com/chalkos-dev/chalkos/pkg/facts"
	"github.com/chalkos-dev/chalkos/pkg/outputs"
	"github.com/chalkos-dev/chalkos/pkg/rules"
	"github.com/chalkos-dev/chalkos/pkg/schema"
)

// pendingEffects has the running image's effects and the old state a delivery is compared with.
// That is the config and facts from before the delivery changed anything. If earlier deliveries
// failed part way, it is the state from before the first of them, which the baseline has.
type pendingEffects struct {
	defs  map[string]effects.Definition
	rules []*rules.EffectRule
	// node is the node's name. Rules read it as node.name.
	node      string
	next, old config.Redacted
	// baselined is set when old and the other old state come from an earlier delivery's baseline.
	baselined bool
	// recorded is set when effectsOf wrote the baseline for this delivery.
	recorded bool
	before   rules.Facts
	// outputs maps each output to its state before the delivery.
	outputs map[string]outputs.State
	// kinds maps each kind to the hash of its documents before the delivery. schemas show which
	// fields are secretRefs.
	kinds   map[string]string
	schemas *schema.Schemas
	// attempts are the deliveries that failed part way since the baseline was recorded. The rules,
	// outputs and kinds are also compared with them.
	attempts []baselineAttempt
	// attempt is what this delivery applies. It is nil until recordAttempt adds it to the baseline.
	// withoutAttempt is the baseline from before that, which refused restores.
	attempt        *baselineAttempt
	withoutAttempt []byte
}

// effectsOf prepares the running image's effects and the old state they are compared with. It must
// run before the delivery to the node called name changes anything. next replaces old as the
// running slot's config; a delivery without config keeps old. schemas are the running image's, and
// may be nil only if there are no documents to read. A rule that does not compile is a fault of the
// node, because the image's build already compiled it.
//
// A partly failed delivery leaves a baseline. The rules are then compared with that and with each
// failed attempt since. Otherwise effectsOf records old, the facts, the outputs' states and the
// kinds' hashes as the new baseline, unless dry is set.
//
// consume removes the baseline after a delivery was applied completely, and refused removes it if
// the delivery was refused before it changed anything. Until then, every delivery also takes the
// effects of what the failed one changed.
func (s *Server) effectsOf(ctx context.Context, name string, next, old config.Redacted, schemas *schema.Schemas, secret string, dry bool) (*pendingEffects, error) {
	c := s.Loader.Contract
	defs := c.Effects
	compiled, err := c.EffectRules()
	if err != nil {
		return nil, fmt.Errorf("the running image's effects: %w", err)
	}
	e := &pendingEffects{defs: defs, rules: compiled, node: name, next: next, old: old, schemas: schemas}
	b, found, err := readBaseline(s.Paths.EffectsBaseline)
	if err != nil {
		// The unreadable baseline is replaced below with the current state.
		log.Printf("the baseline of the effects: %v; comparing with the running slot", err)
	}
	if found {
		e.old, e.baselined, e.before, e.outputs, e.kinds, e.attempts = b.documents(), true, b.Facts, b.Outputs, b.Kinds, b.Attempts
		return e, nil
	}
	if e.outputs, err = s.Loader.OutputStates(e.old, schemas); err != nil {
		return nil, fmt.Errorf("the outputs the node serves: %w", err)
	}
	if e.kinds, err = config.KindHashes(e.old, schemas); err != nil {
		return nil, fmt.Errorf("the kinds the node runs: %w", err)
	}
	before := s.factsFor(ctx, e.next, e.old, secret)
	e.before = before
	// A dry run compares with the current state and records nothing.
	if dry {
		return e, nil
	}
	// Load every fact the rules read now, before anything changes. If one cannot be loaded, its
	// error is recorded, and the rules that read it are due.
	if err := newBaseline(e.old, e.factNames(), before, e.outputs, e.kinds).write(s.Paths.EffectsBaseline); err != nil {
		return nil, fmt.Errorf("record the config, facts, outputs and kinds the effects compare with: %w", err)
	}
	e.recorded = true
	return e, nil
}

// factNames returns the sorted names of the facts the rules read.
func (e *pendingEffects) factNames() []string {
	var names []string
	for _, r := range e.rules {
		for _, n := range r.Facts {
			if !slices.Contains(names, n) {
				names = append(names, n)
			}
		}
	}
	slices.Sort(names)
	return names
}

// due returns the sorted names of the effects that are due after the delivery. It compares the new
// state with the one before the delivery and with each attempt that failed since. An effect is due
// if:
//   - one of its outputs in states differs;
//   - a document of one of its kinds, or a Secret it references, differs; or
//   - its rule holds on the current facts.
//
// A rule that cannot be evaluated counts as true. Its error goes to the journal and to warnings,
// without the values it read. The current facts are recorded on the delivery's attempt in the
// baseline.
func (s *Server) due(ctx context.Context, e *pendingEffects, states map[string]outputs.State, secret string) (due, warnings []string, err error) {
	o, warnings, err := s.outcome(ctx, e, states, secret)
	for _, f := range o.Effects {
		due = append(due, f.Name)
	}
	return due, warnings, err
}

// outcome does the work of due. It also returns the changed outputs and what fired each effect,
// which a dry run's plan shows.
func (s *Server) outcome(ctx context.Context, e *pendingEffects, states map[string]outputs.State, secret string) (check.Outcome, []string, error) {
	after := s.factsFor(ctx, e.next, config.Redacted{}, secret)
	// Command facts get the same old config as the rules.
	after.Input = rules.FactInput(e.next, e.old)
	if e.attempt != nil {
		// The delivery has changed the node by now, so its units read these facts.
		if err := setAttemptFacts(s.Paths.EffectsBaseline, *e.attempt, recordFacts(e.factNames(), after)); err != nil {
			// Without recorded facts, every rule that reads a fact is due when compared with this
			// attempt.
			log.Printf("record the facts of the delivery in the baseline of the effects: %v", err)
		}
	}
	o, warnings, err := check.Due(e.checkEffects(), check.Delivery{Node: e.node, Documents: e.next, Schemas: e.schemas, Outputs: states}, e.comparisons(after))
	if err != nil {
		return check.Outcome{}, nil, err
	}
	for _, w := range warnings {
		log.Print(w)
	}
	return o, warnings, nil
}

// checkEffects returns the effects in the form check.Due and check.PlanOf take.
func (e *pendingEffects) checkEffects() check.Effects {
	return check.Effects{Defs: e.defs, Rules: e.rules}
}

// comparisons returns the old states that due compares a delivery with. The first is the state
// before the delivery. The others are what each failed delivery since the baseline applied. after
// has the current facts, which are the new side of every comparison.
func (e *pendingEffects) comparisons(after *facts.Loader) []check.Comparison {
	olds := []check.Comparison{{Documents: e.old, Facts: after, OldFacts: e.before, Outputs: e.outputs, Kinds: e.kinds}}
	for _, a := range e.attempts {
		docs := a.documents()
		// For this comparison, command facts get the attempt's config as the old one.
		facts := after.For(rules.FactInput(e.next, docs))
		olds = append(olds, check.Comparison{Documents: docs, Facts: facts, OldFacts: a.Facts, Outputs: a.Outputs, Kinds: a.Kinds})
	}
	return olds
}

// recordAttempt adds what the delivery applies to the baseline, before anything changes. It records
// the documents, the states of the rendered outputs and the kinds' hashes; due adds the facts
// later.
//
// If the delivery fails or crashes part way, units it restarted already run its config. The next
// delivery must therefore compare with it too, even when it delivers the previous config again. The
// attempts are removed with the baseline after a delivery was applied completely.
func (s *Server) recordAttempt(e *pendingEffects, states map[string]outputs.State) error {
	kinds, err := config.KindHashes(e.next, e.schemas)
	if err != nil {
		// Without the hashes, every effect on a kind in the delivery is due.
		log.Printf("the kinds of the delivery: %v", err)
	}
	a := baselineAttempt{Documents: e.next.Objects(), Outputs: states, Kinds: kinds}
	previous, err := addAttempt(s.Paths.EffectsBaseline, a)
	if err != nil {
		return fmt.Errorf("record the delivery in the baseline of the effects: %w", err)
	}
	e.attempt, e.withoutAttempt = &a, previous
	return nil
}

// effectsTimeout limits the part of a delivery after it wrote the slot, which the client cannot
// cancel.
const effectsTimeout = 10 * time.Minute

// grantedRestartTimeout limits the restart of the granted units after a delivery's effects failed.
// A trial's rollback waits for it.
const grantedRestartTimeout = time.Minute

// deliveryContext returns the context for a delivery from the write of its slot on. The node then
// already has the new config, and skipping effects would leave units on the old one. The client
// disconnecting therefore does not cancel it.
//
// The context ends with lifetime, which is when chalkd stops. Its deadline is the earliest of ctx's
// deadline, until if set, such as a trial's deadline, and effectsTimeout from now.
func deliveryContext(ctx, lifetime context.Context, until time.Time) (context.Context, context.CancelFunc) {
	deadline := time.Now().Add(effectsTimeout)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	if !until.IsZero() && until.Before(deadline) {
		deadline = until
	}
	work, cancel := context.WithDeadline(context.WithoutCancel(ctx), deadline)
	stop := context.AfterFunc(lifetime, cancel)
	return work, func() {
		stop()
		cancel()
	}
}

// lifetime returns a context that ends when chalkd stops. It is the context given to ResumeTrial,
// or Background before that.
func (s *Server) lifetime() context.Context {
	if s.trial.ctx != nil {
		return s.trial.ctx
	}
	return context.Background()
}

// consume takes the effects of an applied delivery. It first writes the running slot's documents
// for the granted units, if stored says that the delivery wrote the slot. It also does so when
// comparing with a baseline, because a failed delivery may have written the slot but not the
// documents. It then swaps in the staged outputs and takes the effects.
//
// It returns the restarted units and the warnings of rules that could not be evaluated. The
// baseline is removed only after every effect was taken, so a retry after a failure takes them
// again.
func (s *Server) consume(ctx context.Context, e *pendingEffects, staged *outputs.Staged, activation *activation, stored bool, secret string, ignoreReadiness bool) ([]string, []string, error) {
	activation.step("plan runtime effects")
	states := staged.States()
	due, warnings, err := s.due(ctx, e, states, secret)
	if err != nil {
		return nil, nil, err
	}
	schedule, err := effects.PlanSchedule(e.defs, due)
	if err != nil {
		return nil, nil, err
	}
	activation.plan(due, states, ignoreReadiness)
	if stored || e.baselined {
		activation.step("publish unit config")
		if err := s.Loader.LoadConfig(); err != nil {
			return nil, nil, fmt.Errorf("write the config for the granted units: %w%s", err, effects.ActionsOf(e.defs, due).ByHand())
		}
	}
	// The outputs come after the documents. They were checked before the delivery changed anything.
	activation.step("publish rendered outputs")
	if err := staged.Swap(); err != nil {
		return nil, nil, fmt.Errorf("%w%s", err, effects.ActionsOf(e.defs, due).ByHand())
	}
	var warnReadiness func(error)
	if ignoreReadiness {
		warnReadiness = func(err error) {
			warning := fmt.Sprintf("ignored a failed runtime readiness check: %v", err)
			log.Print(warning)
			warnings = append(warnings, warning)
		}
	}
	// bound is the time the effects have. The error for effects that ran out of time shows it.
	var bound time.Duration
	if deadline, ok := ctx.Deadline(); ok {
		bound = time.Until(deadline).Round(time.Second)
	}
	restarted, err := schedule.Apply(ctx, s.Run, e.defs, warnReadiness, activation.hooks(ctx, e.defs))
	switch ctxErr := ctx.Err(); {
	case errors.Is(ctxErr, context.DeadlineExceeded):
		err = fmt.Errorf("effects did not finish within %v: %w", bound, err)
	case ctxErr != nil:
		err = fmt.Errorf("chalkd stopped before the effects finished: %w", err)
	}
	if ae, ok := errors.AsType[*effects.ApplyError](err); ok && ae.Why != "" {
		err = rpc.Errorf(connect.CodeFailedPrecondition, "%w", err)
	}
	if err != nil {
		return nil, nil, err
	}
	s.dropBaseline()
	return restarted, warnings, nil
}

// refused restores the baseline after a delivery was refused before it changed anything. It removes
// a baseline recorded for this delivery. A baseline from an earlier, partly failed delivery stays,
// without this delivery's attempt.
func (s *Server) refused(e *pendingEffects) {
	switch {
	case e.recorded:
		s.dropBaseline()
	case e.withoutAttempt != nil:
		if err := atomicfile.WriteFile(s.Paths.EffectsBaseline, e.withoutAttempt, 0o600); err != nil {
			// The attempt stays without facts, so every rule that reads a fact is due.
			log.Printf("remove the refused delivery from the baseline of the effects: %v", err)
		}
	}
}
