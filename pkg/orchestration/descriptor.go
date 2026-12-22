// Package orchestration reads a flavor's orchestration descriptor, the checked JSON of the image's
// chalkos.orchestration option. It also has the CEL environment in which the descriptor's
// expressions are checked and evaluated, and the checks that run in an image's build.
//
// chalkd uses it for those checks and for the health hooks of its boot. The engine uses it for
// runs. It must not import any part of the SDK.
package orchestration

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"time"
)

// APIVersion is the version of the descriptor's schema. It may change freely until chalkos is
// public.
const APIVersion = "orchestration.chalkos.dev/v1alpha1"

// File is the file name of the descriptor in an image's contract directory and contract layer.
const File = "orchestration.json"

// Descriptor is a flavor's orchestration descriptor. Every string called Expr, When, Select or Rule
// is CEL. It is checked in the environment of its place (see Env).
type Descriptor struct {
	APIVersion string `json:"apiVersion"`
	Flavor     string `json:"flavor"`
	// Facts is the hook whose answer becomes node.status.<flavor>. It is polled on each node once
	// per engine step. Plan is the hook that splits a change into stages.
	Facts *HookRef `json:"facts,omitempty"`
	Plan  *HookRef `json:"plan,omitempty"`
	// Changes are CEL expressions over the running and desired config and image. Other expressions
	// read them as change.<flavor>.<name>.
	Changes map[string]string `json:"changes,omitempty"`
	// Roles maps each role to a CEL expression. A node has the role if the expression is true.
	Roles map[string]string `json:"roles,omitempty"`
	// Coordinator and Member are the roles the engine treats as coordinator and member. They
	// default to "coordinator" and "member". HoldNote describes the state of a held member, such as
	// "cordoned".
	Coordinator string   `json:"coordinator,omitempty"`
	Member      string   `json:"member,omitempty"`
	HoldNote    string   `json:"holdNote,omitempty"`
	Messages    Messages `json:"messages,omitzero"`
	Order       []Wave   `json:"order,omitempty"`
	Health      *Health  `json:"health,omitempty"`
	// Phases by name. The variable Phases lists the names.
	Phases      map[string]Phase `json:"phases,omitempty"`
	Constraints []Rule           `json:"constraints,omitempty"`
	Consistency []Rule           `json:"consistency,omitempty"`
	Flags       map[string]Flag  `json:"flags,omitempty"`
	Status      Status           `json:"status,omitzero"`
	// Commands configures the flavor's chalkctl commands, and Operations are their subcommands.
	Commands   *Commands            `json:"commands,omitempty"`
	Operations map[string]Operation `json:"operations,omitempty"`
	// Rotations say what the flavor does when its materials rotate, keyed by material or group. A
	// material or group without an entry gets the generic rotation.
	Rotations map[string]Rotation `json:"rotations,omitempty"`
	// Bootstrap initializes a new cluster on one node. Join then brings in the other nodes in
	// waves. Both must be set or neither.
	Bootstrap *Bootstrap `json:"bootstrap,omitempty"`
	Join      *Join      `json:"join,omitempty"`
	// MaxNodes is the cluster size that cost estimates assume. 0 means 100.
	MaxNodes int `json:"maxNodes,omitempty"`
}

// Phases are the phases a descriptor may name, sorted.
var Phases = []string{"afterReboot", "beforeDelivery", "beforeReboot", "delivered", "ready", "remove", "revoke"}

// actionPhases are the phases that have only actions. remove runs before chalkctl node remove
// retires a node's name. revoke runs for each entry of the revocation lists, with the variable
// entry (see PlaceRevoke).
var actionPhases = []string{"remove", "revoke"}

// Bootstrap says how a cluster is initialized. It happens on the first node by name for which
// Select is true. That node gets its materials first, then the Actions run. A DENIED answer with a
// reason in Done means the cluster is already initialized.
//
// ClusterID is CEL over steps and gives the ID that the secrets file records. ClusterIDOf is CEL
// over a running node and gives the ID the node reports, which a later run compares with the
// recorded one.
type Bootstrap struct {
	Select      string   `json:"select"`
	Actions     []Step   `json:"actions"`
	Done        []string `json:"done,omitempty"`
	ClusterID   string   `json:"clusterId"`
	ClusterIDOf string   `json:"clusterIdOf,omitempty"`
}

// Join says how nodes join an initialized cluster, in the waves of Order. A wave gets its materials
// once every endpoint in Endpoints answers. It is done once Joined is true for each of its nodes,
// which must happen within Timeout (20m when 0).
//
// Until then its nodes are joining. CountsForQuorum says whether a joining node counts for quorum,
// and ExpectDegraded is the degradation a join causes.
type Join struct {
	Order           []Wave          `json:"order"`
	Joined          string          `json:"joined"`
	CountsForQuorum string          `json:"countsForQuorum,omitempty"`
	ExpectDegraded  *ExpectDegraded `json:"expectDegraded,omitempty"`
	Endpoints       string          `json:"endpoints,omitempty"`
	Timeout         Duration        `json:"timeout,omitzero"`
}

// DefaultJoinTimeout is the time a node of a join wave has to join if Join.Timeout is 0.
const DefaultJoinTimeout = 20 * time.Minute

// Rotation says what happens in each phase when a material or group rotates, besides delivering the
// materials to their holders.
//
// The nodes selected by Each go through every phase one at a time, in the order the caller passes
// them. Before must pass before a node's turn. The node then gets its materials, Hooks run on it,
// and it counts as done once Gate passes. The other holders get their materials afterwards, in
// parallel.
//
// Refresh runs once every node has applied the refresh phase. The rotation finishes once
// FinishAfter, a CEL duration, has passed since the switch and all FinishGuards pass. A rotation
// never pauses for the operator.
//
// FinishAfter is CEL of PlaceRotationFinish. The other expressions, including the when and args of
// the steps, are CEL of PlaceRotation.
type Rotation struct {
	Each         string                 `json:"each,omitempty"`
	Before       *Step                  `json:"before,omitempty"`
	Gate         *Step                  `json:"gate,omitempty"`
	Hooks        []Step                 `json:"hooks,omitempty"`
	Refresh      *Step                  `json:"refresh,omitempty"`
	FinishAfter  string                 `json:"finishAfter,omitempty"`
	FinishGuards map[string]FinishGuard `json:"finishGuards,omitempty"`
}

// FinishGuard is a read hook that must pass before a rotation finishes. It runs on.anyOf or
// on.each, and passes once the hook answers OK, for on.each on every node.
//
// RETRY means the cluster will get there on its own, and DENIED means someone must act. Either
// answer, or no answer, keeps the guard waiting, but does not fail the rotation.
type FinishGuard struct {
	Step
	// ExpectWithin is how long the guard usually takes to pass after the refresh was applied. After
	// that it is reported as overdue, but the rotation still waits for it. With zero it is never
	// reported.
	ExpectWithin Duration `json:"expectWithin,omitzero"`
	// Timeout limits one call of the hook. Zero means DefaultGuardTimeout, and the driver's timeout
	// is the maximum. A call that times out counts as no answer.
	Timeout Duration `json:"timeout,omitzero"`
	// RefreshOnRetry runs the rotation's refresh again after a RETRY, at most once per driver
	// timeout. An example is rewriting objects that still use an old key.
	RefreshOnRetry bool `json:"refreshOnRetry,omitempty"`
	// Overridable says whether finishNow may skip the guard. It is true when unset. Set it to false
	// for a guard that keeps data readable, for example.
	Overridable *bool `json:"overridable,omitempty"`
}

// CanOverride reports whether finishNow may skip the guard.
func (g FinishGuard) CanOverride() bool { return g.Overridable == nil || *g.Overridable }

// DefaultGuardTimeout limits one call of a finish guard's hook if its Timeout is zero.
const DefaultGuardTimeout = time.Minute

// rotationStep is a step of a rotation with its option path below the rotation.
type rotationStep struct {
	Step
	path string
	// target is set for a step that concerns the node in turn. Such a step runs on that node if it
	// has no on.
	target bool
}

// steps returns the rotation's steps, sorted by path.
func (r Rotation) steps() []rotationStep {
	var out []rotationStep
	one := func(path string, s *Step, target bool) {
		if s != nil {
			out = append(out, rotationStep{*s, path, target})
		}
	}
	one("before", r.Before, true)
	for _, name := range slices.Sorted(maps.Keys(r.FinishGuards)) {
		g := r.FinishGuards[name]
		one("finishGuards."+name, &g.Step, false)
	}
	one("gate", r.Gate, true)
	for i, s := range r.Hooks {
		one(fmt.Sprintf("hooks[%d]", i), &s, true)
	}
	one("refresh", r.Refresh, false)
	return out
}

// HookRef refers to a hook in the image's hook table.
type HookRef struct {
	Hook string `json:"hook"`
}

// Messages replace the engine's default messages for a flavor.
type Messages struct {
	// NoCoordinator is the error when a run must hold a member but the cluster has no coordinator
	// to do it through. %s is the member.
	NoCoordinator string `json:"noCoordinator,omitempty"`
}

// Wave selects the nodes of a run's next waves: those for which Select is true and that no earlier
// wave took. At most MaxParallel nodes go at once; 0 means the run's --max-unavailable. When is CEL
// over change. If it is false for a run, the wave is skipped and its nodes go to later waves.
type Wave struct {
	Select      string `json:"select"`
	MaxParallel int    `json:"maxParallel,omitempty"`
	When        string `json:"when,omitempty"`
}

// Health says how to judge health. Node is for a node's boot and run by chalkd. The other fields
// are for the cluster and used by the engine.
type Health struct {
	Node     []Step   `json:"node,omitempty"`
	Cluster  []Step   `json:"cluster,omitempty"`
	Expect   string   `json:"expect,omitempty"`
	Settle   Duration `json:"settle,omitzero"`
	Interval Duration `json:"interval,omitzero"`
	Tolerate Tolerate `json:"tolerate,omitzero"`
}

// Tolerate is the degradation outside the current wave that a run accepts without pausing.
type Tolerate struct {
	MaxUnhealthyNodes int `json:"maxUnhealthyNodes,omitempty"`
}

// Phase has the gates and actions of a phase. Timeout is how long the gates are retried, and
// OnTimeout is what happens then. ExpectDegraded is the degradation the phase causes.
type Phase struct {
	Gates          []Step          `json:"gates,omitempty"`
	Actions        []Step          `json:"actions,omitempty"`
	Timeout        Duration        `json:"timeout,omitzero"`
	OnTimeout      string          `json:"onTimeout,omitempty"` // "pause" or "fail"; "fail" when empty
	ExpectDegraded *ExpectDegraded `json:"expectDegraded,omitempty"`
}

// Step is a call of a hook.
type Step struct {
	Hook string `json:"hook"`
	// On is where the step runs. It is empty for a node health hook, which runs on the booting
	// node.
	On On `json:"on,omitzero"`
	// When selects the targets the step runs for; every target when empty.
	When string `json:"when,omitempty"`
	// Args maps each argument to the CEL expression for its value.
	Args map[string]string `json:"args,omitempty"`
	// Completion marks an afterReboot action that also runs after a stop or failure.
	Completion bool        `json:"completion,omitempty"`
	Disruptive *Disruptive `json:"disruptive,omitempty"`
	// Done lists reasons for which a DENIED answer counts as OK.
	Done []string `json:"done,omitempty"`
	// MaxParallel limits the parallel calls of an on.each step. 0 means 1.
	MaxParallel int `json:"maxParallel,omitempty"`
}

// On is where a step runs: on the target, on one of the nodes AnyOf selects, or on every node Each
// selects. For AnyOf the engine picks the node and then stays with it.
type On struct {
	Target bool
	AnyOf  string
	Each   string
}

// IsZero reports whether On gives no place, as for a node health hook.
func (o On) IsZero() bool { return o == On{} }

// MarshalJSON writes "target", {"anyOf": …} or {"each": …}.
func (o On) MarshalJSON() ([]byte, error) {
	switch {
	case o.Target:
		return json.Marshal("target")
	case o.AnyOf != "":
		return json.Marshal(map[string]string{"anyOf": o.AnyOf})
	case o.Each != "":
		return json.Marshal(map[string]string{"each": o.Each})
	}
	return []byte("null"), nil
}

// UnmarshalJSON reads "target", {"anyOf": …} or {"each": …}.
func (o *On) UnmarshalJSON(data []byte) error {
	var s string
	if err := json.Unmarshal(data, &s); err == nil {
		if s != "target" {
			return fmt.Errorf("on: %q; it is \"target\", {\"anyOf\": …} or {\"each\": …}", s)
		}
		*o = On{Target: true}
		return nil
	}
	var m struct {
		AnyOf string `json:"anyOf"`
		Each  string `json:"each"`
	}
	if err := strict(data, &m); err != nil {
		return fmt.Errorf("on: %w", err)
	}
	if (m.AnyOf == "") == (m.Each == "") {
		return errors.New(`on: give one of anyOf and each`)
	}
	*o = On{AnyOf: m.AnyOf, Each: m.Each}
	return nil
}

// Disruptive makes a gate require --allow-disruption when When is true. Reason explains why.
type Disruptive struct {
	When   string `json:"when"`
	Reason string `json:"reason"`
}

// ExpectDegraded is the degradation a phase causes. Health results for which When is true do not
// pause the run. This applies for at most For, from the start of the phase to the end of the node's
// settle time.
type ExpectDegraded struct {
	When string   `json:"when"`
	For  Duration `json:"for"`
}

// Rule is a constraint or consistency rule. Rule is CEL that must be true. Message is CEL that
// gives the text shown when a run is refused.
type Rule struct {
	Name    string `json:"name"`
	Rule    string `json:"rule"`
	Message string `json:"message"`
}

// Flag is a run flag: --set <flavor>.<name>=<value>.
type Flag struct {
	Type    string `json:"type"` // "bool", "int" or "string"
	Default any    `json:"default"`
	Help    string `json:"help"`
}

// Status is what chalkctl status shows for the flavor. Columns are CEL over node. Hook and Admin
// are read hooks whose facts become the flavor's section of a node's status, in the display schema
// status.chalkos.dev/v1. Hook takes the reader role. Admin takes the admin role and adds what
// readers must not see.
type Status struct {
	Hook    string   `json:"hook,omitempty"`
	Admin   string   `json:"admin,omitempty"`
	Columns []Column `json:"columns,omitempty"`
}

// Column is a column of chalkctl status. Value is CEL over node.
type Column struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// Duration is a duration in the syntax of time.ParseDuration, such as "2m".
type Duration time.Duration

// MarshalJSON writes the duration in the format of time.Duration.String.
func (d Duration) MarshalJSON() ([]byte, error) {
	return json.Marshal(time.Duration(d).String())
}

// UnmarshalJSON reads a string in the syntax of time.ParseDuration.
func (d *Duration) UnmarshalJSON(data []byte) error {
	var s string
	if err := json.Unmarshal(data, &s); err != nil {
		return fmt.Errorf("a duration is a string such as \"2m\": %w", err)
	}
	v, err := time.ParseDuration(s)
	if err != nil {
		return err
	}
	*d = Duration(v)
	return nil
}

// Decode reads a descriptor. It refuses unknown fields and any other apiVersion.
func Decode(data []byte) (*Descriptor, error) {
	var head struct {
		APIVersion string `json:"apiVersion"`
	}
	// This decodes only the first JSON value, so that a wrong version is reported before any error
	// in the data after it.
	if err := json.NewDecoder(bytes.NewReader(data)).Decode(&head); err != nil {
		return nil, fmt.Errorf("%s: %w", File, err)
	}
	if head.APIVersion != APIVersion {
		return nil, fmt.Errorf("%s is of %s; this chalkos reads %s", File, head.APIVersion, APIVersion)
	}
	var d Descriptor
	if err := strict(data, &d); err != nil {
		return nil, fmt.Errorf("%s: %w", File, err)
	}
	if d.Flavor == "" {
		return nil, fmt.Errorf("%s names no flavor", File)
	}
	return &d, nil
}

// strict decodes one JSON value into v. It refuses unknown fields and data after the value.
func strict(data []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return err
	}
	if _, err := dec.Token(); err != io.EOF {
		return errors.New("data after the JSON value")
	}
	return nil
}
