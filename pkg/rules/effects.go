package rules

import (
	"fmt"

	"cel.dev/cel-go/cel"

	"github.com/chalkos-dev/chalkos/pkg/config"
)

// An EffectRule is the rule of an effect in the image's effects.json. It is a CEL expression that
// is true if a delivery triggers the effect. Effects have rules for triggers that no output
// renders.
type EffectRule struct {
	// Name is the name of the effect.
	Name, When string
	// Facts are the names of the facts the rule reads, sorted. The rule reads them as facts.<name>
	// after the delivery or oldFacts.<name> before it.
	Facts []string

	program cel.Program
}

// Where returns the effect of the rule, for messages.
func (e *EffectRule) Where() string {
	return "effect " + e.Name
}

// CompileEffect compiles when, the rule of the effect called name. The rule can read config,
// oldConfig and node. It can also read facts, as facts.<name> after the delivery and
// oldFacts.<name> before it.
func CompileEffect(name, when string) (*EffectRule, error) {
	e := &EffectRule{Name: name, When: when}
	fail := func(format string, args ...any) error {
		return fmt.Errorf("%s: rule %q: %s", e.Where(), when, fmt.Sprintf(format, args...))
	}
	base, err := newEnv("config", "oldConfig")
	if err != nil {
		return nil, err
	}
	env, parsed, facts, err := parseRule(base, []string{"facts", "oldFacts"}, when)
	if err != nil {
		return nil, fail("%v", err)
	}
	e.Facts = facts
	if e.program, _, err = program(env, parsed[0], cel.BoolType, estimator{}); err != nil {
		return nil, fail("%v", err)
	}
	return e, nil
}

// EffectInput is the input for evaluating effects after a delivery was applied. Documents is the
// config the node runs now, and Old is the one it ran before, both with their schema defaults.
// Facts are the node's facts after the delivery, and OldFacts those before it.
type EffectInput struct {
	Documents, Old config.Redacted
	// Node is the node's name, which effects read as node.name. node.addresses comes from the
	// static addresses in Documents.
	Node            string
	Facts, OldFacts Facts
}

// Due returns the effects that are due for in, in order. An effect whose rule fails to evaluate is
// due too, and errs says why. An unnecessary restart is better than a unit that runs on an outdated
// config.
func Due(effects []*EffectRule, in EffectInput) (due []*EffectRule, errs []error) {
	cfg, oldCfg := ConfigOf(in.Documents), ConfigOf(in.Old)
	node := nodeOf(in.Node, in.Documents.Documents())
	for _, e := range effects {
		ok, err := e.evaluate(cfg, oldCfg, node, in.Facts, in.OldFacts)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", e.Where(), err))
			ok = true
		}
		if ok {
			due = append(due, e)
		}
	}
	return due, errs
}

func (e *EffectRule) evaluate(cfg, oldCfg, node map[string]any, facts, oldFacts Facts) (bool, error) {
	vars := map[string]any{"config": cfg, "oldConfig": oldCfg, "node": node}
	var factErr error
	bindFacts(vars, "facts", e.Facts, facts, &factErr)
	bindFacts(vars, "oldFacts", e.Facts, oldFacts, &factErr)
	return evalBool(e.program, vars, "a rule", nil, &factErr)
}
