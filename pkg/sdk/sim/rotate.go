package sim

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/chalkos-dev/chalkos/pkg/clustersecrets"
	"github.com/chalkos-dev/chalkos/pkg/config"
	"github.com/chalkos-dev/chalkos/pkg/materials"
	"github.com/chalkos-dev/chalkos/pkg/orchestration"
	"github.com/chalkos-dev/chalkos/pkg/sdk/rotation"
	"github.com/chalkos-dev/chalkos/pkg/sdk/rotation/rotationtest"
)

// The kinds of runs that do not use the engine. KindRotate rotates the material or group in Target
// with the rotation driver, as chalkctl rotate does. KindBringUp brings its cluster up from nothing
// through the descriptor's bootstrap and join, as chalkctl config apply does.
const (
	KindRotate  = "rotate"
	KindBringUp = "bring-up"
)

// maxRotationSteps limits the steps of a rotation, so that one that never finishes still ends.
const maxRotationSteps = 200

// rotationLab is an in-process cluster of rotationtest nodes, for a rotation or a bring-up. Its
// secrets are generated at the start from the bundle's secrets.json. The scenario's answers script
// the hooks. Triggers, models and faults have no effect on it.
type rotationLab struct {
	b     *orchestration.Bundle
	decl  *materials.Declarations
	sec   clustersecrets.Secrets
	c     *rotationtest.Cluster
	nodes []rotation.Node
}

// newLab returns the rotationLab for cluster c. A node's facts are the answer of its facts hook,
// and its hookFacts the answers of the hooks listed there. Its documents come from its config.
func (sc Scenario) newLab(t *testing.T, w *world, c Cluster) (*rotationLab, error) {
	t.Helper()
	b, err := orchestration.Load(w.under.orch, w.under.hooks)
	if err != nil {
		return nil, err
	}
	decl, err := materials.Decode(w.under.secrets)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	sec, err := clustersecrets.Generate(c.Name, b.Hooks.Flavor, now)
	if err != nil {
		return nil, err
	}
	if _, err := sec.Sync(decl, now); err != nil {
		return nil, err
	}
	names, _ := c.names()
	var specs []rotationtest.Spec
	for _, name := range names {
		specs = append(specs, rotationtest.Spec{Name: name})
	}
	rc := rotationtest.NewInProcess(t, sec, specs)
	rc.Flavor, rc.Writes = b.Hooks.Flavor, map[string]bool{}
	for name := range b.Hooks.Hooks {
		rc.Writes[name] = b.Writes(name)
	}
	for _, a := range sc.Hooks {
		for name, n := range rc.Nodes {
			if a.On == "" || a.On == name {
				if n.Script == nil {
					n.Script = map[string][]string{}
				}
				n.Script[a.Hook] = a.Answers
			}
		}
	}
	for _, name := range names {
		entry := c.entryOf(name)
		n := rc.Nodes[name]
		n.HookFacts = map[string]map[string]any{}
		for h, f := range entry.HookFacts {
			n.HookFacts[h] = f
		}
		if fh := b.Descriptor.Facts; fh != nil && entry.Facts != nil {
			n.HookFacts[fh.Hook] = entry.Facts
		}
	}
	nodes := rc.RotationNodes(names...)
	for i := range nodes {
		text, err := read(cmpOr(c.entryOf(nodes[i].Name).Config, c.Config))
		if err != nil {
			return nil, err
		}
		docs, err := config.Parse(strings.NewReader(text))
		if err != nil {
			return nil, fmt.Errorf("node %s: config: %w", nodes[i].Name, err)
		}
		nodes[i].Documents, nodes[i].Declarations = docs, decl
	}
	return &rotationLab{b: b, decl: decl, sec: sec, c: rc, nodes: nodes}, nil
}

// rotate runs the rotation of r's target on cluster c and returns the trail. The trail has the
// driver's lines, the guards that the finish waits for, and how the rotation ended. All waits use
// the bubble's time. If a guard never passes, the rotation ends after maxRotationSteps.
func (sc Scenario) rotate(t *testing.T, w *world, c Cluster, r Run) (string, error) {
	t.Helper()
	l, err := sc.newLab(t, w, c)
	if err != nil {
		return "", err
	}
	var lines []string
	say := func(format string, args ...any) { lines = append(lines, fmt.Sprintf(format, args...)) }
	d := &rotation.Driver{Say: say, Call: l.c.Call}
	req := rotation.Request{Target: clustersecrets.Target{Cluster: c.Name, Name: r.Target}, Declarations: l.decl, Bundle: l.b, Begin: true}
	trail := func() string { return strings.Join(lines, "\n") + "\n" }
	for range maxRotationSteps {
		p, err := d.Step(t.Context(), secretsStore{&l.sec}, l.nodes, req)
		switch {
		case err != nil:
			say("rotation stopped: %v", err)
			return trail(), nil
		case p.Finished != nil:
			say("rotation %s is finished: %s", p.Finished.Target, p.Finished.State)
			return trail(), nil
		case len(p.WaitingFor.Guards) > 0:
			for _, g := range p.WaitingFor.Guards {
				say("the finish waits for %s: %s", g.Name, g.Reason)
			}
		}
		time.Sleep(p.RequeueAfter)
	}
	say("rotation did not end in %d steps", maxRotationSteps)
	return trail(), nil
}

// entryOf returns the entry in c.Nodes that declares the node name, by itself or through a group.
func (c Cluster) entryOf(name string) Node {
	names, _ := c.names()
	at := slices.Index(names, name)
	for _, n := range c.Nodes {
		count := 1
		if n.Group != nil {
			count = n.Group.Count
		}
		if at < count {
			return n
		}
		at -= count
	}
	return Node{}
}

// secretsStore keeps a lab's secrets in memory. There is only one driver, so the version never
// changes.
type secretsStore struct{ s *clustersecrets.Secrets }

func (s secretsStore) Load(context.Context) (clustersecrets.Secrets, string, error) {
	c, err := s.s.Clone()
	return c, "", err
}

func (s secretsStore) Save(_ context.Context, sec clustersecrets.Secrets, _ string, _ rotation.Transition) error {
	c, err := sec.Clone()
	*s.s = c
	return err
}
