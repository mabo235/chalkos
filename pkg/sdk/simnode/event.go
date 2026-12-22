package simnode

import (
	"fmt"
	"strings"
	"time"
)

// Kind is the kind of an event.
type Kind string

const (
	// KindRequest is a request that arrived at a node, recorded before the node handles it.
	KindRequest Kind = "request"
	// KindHook is a hook call that a node answered, including one answered from its recorded
	// result.
	KindHook Kind = "hook"
	// Changes on a node: the pull and stage of an upgrade, changes of the slots, a reboot, and a
	// config that is applied, confirmed or rolled back.
	KindPull       Kind = "pull"
	KindStage      Kind = "stage"
	KindActivate   Kind = "activate"
	KindDeactivate Kind = "deactivate"
	// KindReboot is a node that goes down for a reboot. One of these follows after its boot time:
	// KindBoot if the node is up on the expected image, KindFallback if it is up on its previous
	// image instead of the activated one, or KindHang if it never comes up.
	KindReboot   Kind = "reboot"
	KindBoot     Kind = "boot"
	KindFallback Kind = "fallback"
	KindHang     Kind = "hang"
	// KindCrash is an executor that View.Crash cut off. It has no node.
	KindCrash          Kind = "crash"
	KindApply          Kind = "apply"
	KindConfirm        Kind = "confirm"
	KindRollbackConfig Kind = "rollback-config"
)

// Event is something that happened on a node, with the bubble's virtual time.
type Event struct {
	At   time.Time
	Kind Kind
	Node string
	// Run is the run that an event is about, for events that a simulator records, such as a run's
	// change of state.
	Run string
	// Fence is the generation of the fence with which the node accepted a side effect. Side effects
	// are changes by an executor and calls of write hooks. Zero for all other events.
	Fence uint64
	// Executor is the executor that sent the request, made the change or hook call, or crashed. It
	// is empty for the cluster's own calls. It is also empty for what a node does by itself, such
	// as a boot, or the rollback of a trial at its deadline.
	Executor string
	// Procedure is the method of a request, such as "Status".
	Procedure string
	// These fields describe a hook call. Target is the node that the call is for, Args are its
	// arguments as JSON, and Attempt is the caller's attempt. Staged is set if the staged image's
	// hook ran. Replayed is set if the node returned the recorded result of a write hook without
	// running it again.
	Hook, Target, Args string
	Staged, Replayed   bool
	Attempt            uint32
	// Result is the answer of a hook call as in the script, such as "OK" or "RETRY 2s". For a
	// replayed call it is the recorded result, such as "OK".
	Result string
	// Detail adds to a change: "on trial" for an apply, or "at the trial's deadline" for a
	// rollback-config.
	Detail string
}

// String returns the event's text form, such as "reboot cp1", "apply cp1 on trial", "hook drain on
// cp1 for w1: OK", "request cp1 Status", "crash alice" or "run upgrade paused". It leaves out the
// executor of a change.
func (e Event) String() string {
	switch e.Kind {
	case KindCrash:
		return "crash " + e.Executor
	case KindRequest:
		return fmt.Sprintf("request %s %s", e.Node, e.Procedure)
	case KindHook:
		if e.Replayed {
			return fmt.Sprintf("hook %s on %s (replayed): %s", e.Hook, e.Node, e.Result)
		}
		return fmt.Sprintf("hook %s: %s", e.call(), e.Result)
	}
	words := []string{string(e.Kind)}
	for _, w := range []string{e.Node, e.Run, e.Detail} {
		if w != "" {
			words = append(words, w)
		}
	}
	return strings.Join(words, " ")
}

// call returns a hook call's text form, such as "quorum on cp2 (staged) for cp1 with {...}".
func (e Event) call() string {
	s := e.Hook + " on " + e.Node
	if e.Staged {
		s += " (staged)"
	}
	if e.Target != "" {
		s += " for " + e.Target
	}
	if e.Args != "" {
		s += " with " + e.Args
	}
	return s
}
