package chalkd

import (
	"context"
	"encoding/json"

	"github.com/chalkos-dev/chalkos/pkg/config"
	"github.com/chalkos-dev/chalkos/pkg/facts"
	"github.com/chalkos-dev/chalkos/pkg/jsonfile"
	"github.com/chalkos-dev/chalkos/pkg/rules"
)

// factsFor returns a loader for the facts the running image declares, for one delivery to that
// image or for an install. Commands get next and old in the form the rules see them, and the
// fallback secret if they declare it. An image that is not running has its own facts, see
// stagedFacts.
func (s *Server) factsFor(ctx context.Context, next, old config.Redacted, secret string) *facts.Loader {
	run := s.Facts
	if run == nil {
		run = facts.Sandbox{}
	}
	l := facts.NewLoader(ctx, s.Loader.Contract.Facts, run)
	l.Input = rules.FactInput(next, old)
	l.Inputs = map[string]any{facts.FallbackSecret: secret}
	return l
}

// jsonValue converts v to the form a fact read from JSON has. It is for facts that replace a file,
// such as the storage after a change that is not made yet.
func jsonValue(v any) any {
	data, err := json.Marshal(v)
	if err != nil {
		return nil
	}
	var out any
	if err := jsonfile.DecodeExact(data, &out); err != nil {
		return nil
	}
	return out
}
