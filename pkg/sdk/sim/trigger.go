package sim

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/chalkos-dev/chalkos/pkg/sdk/simnode"
)

// Trigger says when something happens in a simulation: at a virtual time since the start, or some
// delay after an event that a Selector matches. Examples of its text form are "90s", "reboot db-1",
// "reboot db-1#2 +10s" and "hook drain on db-2: OK". The zero Trigger is the start.
type Trigger struct {
	// At is the virtual time since the start, for a trigger without an event.
	At time.Duration
	// Event is the event that the trigger waits for, or nil for a time. Delay is how long after the
	// event the trigger fires.
	Event *Selector
	Delay time.Duration
}

// IsZero reports whether t is the start of the simulation, which is also the value of an empty
// field.
func (t Trigger) IsZero() bool { return t.Event == nil && t.At == 0 }

// String returns the trigger's text form. ParseTrigger can read it.
func (t Trigger) String() string {
	if t.Event == nil {
		return t.At.String()
	}
	if t.Delay != 0 {
		return t.Event.String() + " +" + t.Delay.String()
	}
	return t.Event.String()
}

// ParseTrigger parses a trigger: a duration, or a selector with an optional "+<duration>".
func ParseTrigger(s string) (Trigger, error) {
	words := strings.Fields(s)
	if len(words) == 0 {
		return Trigger{}, nil
	}
	if len(words) == 1 {
		if d, err := time.ParseDuration(words[0]); err == nil {
			if d < 0 {
				return Trigger{}, fmt.Errorf("trigger %q: a negative time", s)
			}
			return Trigger{At: d}, nil
		}
	}
	var t Trigger
	if last := words[len(words)-1]; strings.HasPrefix(last, "+") {
		d, err := time.ParseDuration(last[1:])
		if err != nil || d < 0 {
			return Trigger{}, fmt.Errorf("trigger %q: the delay %s is not a duration", s, last)
		}
		t.Delay, words = d, words[:len(words)-1]
	}
	sel, err := parseSelector(words)
	if err != nil {
		return Trigger{}, fmt.Errorf("trigger %q: %w", s, err)
	}
	t.Event = &sel
	return t, nil
}

// UnmarshalText reads a trigger from a scenario file.
func (t *Trigger) UnmarshalText(b []byte) error {
	v, err := ParseTrigger(string(b))
	if err != nil {
		return err
	}
	*t = v
	return nil
}

// MarshalText writes the trigger as its text.
func (t Trigger) MarshalText() ([]byte, error) { return []byte(t.String()), nil }

// The kinds of events that do not come from a simulated node: changes of a run's state, waves and
// stages, and the faults that a scenario injects.
const (
	// KindRun is an event of a run R:
	//   - "run R started", and the other states that it reaches
	//   - "run R wave K" and "run R stage S"
	//   - "run R handed over N", for a disruption
	//   - "run R saved N STATE [STEP]", for a save that changed the state or step of node N
	KindRun simnode.Kind = "run"
	// KindDown and KindUp record that a fault took a node down and that it came back.
	KindDown simnode.Kind = "down"
	KindUp   simnode.Kind = "up"
	// KindResume records that another run resumed this one.
	KindResume simnode.Kind = "resume"
)

// nodeKinds are the kinds of events about one node, written as "<kind> [node]".
var nodeKinds = []simnode.Kind{
	simnode.KindPull, simnode.KindStage, simnode.KindActivate, simnode.KindDeactivate,
	simnode.KindReboot, simnode.KindBoot, simnode.KindFallback, simnode.KindHang,
	simnode.KindApply, simnode.KindConfirm, simnode.KindRollbackConfig, KindDown, KindUp,
}

// runEvents are the events that can follow the run in a "run R <event>" selector, besides wave and
// stage.
var runEvents = []string{"started", "paused", "resumed", "stopped", "failed", "succeeded", "fenced", "rolled-back"}

// results are the possible first words of a hook's answer.
var results = []string{"OK", "RETRY", "DENIED", "FAILED", "HANG"}

// Selector selects events. Every field that is set must match the event. "reboot db-1" selects any
// reboot of db-1, and "hook quorum: DENIED" any denied quorum call. Nth selects the nth matching
// event, as in "reboot db-1#2". Both 0 and 1 mean the first.
type Selector struct {
	Kind simnode.Kind
	// Node is the node that an event is about or that a hook runs on.
	Node string
	// Hook, Target and Result select hook calls: the hook, the node that a call is for, and the
	// first words of its answer, such as "DENIED" or "DENIED LAGGING".
	Hook, Target, Result string
	// Executor is the executor that crashed.
	Executor string
	// Run is the run of a run event or a resume. RunEvent is what happened to it, such as "paused",
	// "wave 2" or "stage upgrade".
	Run, RunEvent string
	Nth           int
}

// String returns the selector's text form.
func (s Selector) String() string {
	words := []string{string(s.Kind)}
	switch s.Kind {
	case simnode.KindHook:
		words = append(words, s.Hook)
		if s.Node != "" {
			words = append(words, "on", s.Node)
		}
		if s.Target != "" {
			words = append(words, "for", s.Target)
		}
		if s.Result != "" {
			words[len(words)-1] += ":"
			words = append(words, s.Result)
		}
	case simnode.KindCrash:
		words = append(words, s.Executor)
	case KindRun:
		words = append(words, s.Run, s.RunEvent)
	case KindResume:
		words = append(words, s.Run)
	default:
		if s.Node != "" {
			words = append(words, s.Node)
		}
	}
	text := strings.Join(words, " ")
	if s.Nth > 1 {
		text += "#" + strconv.Itoa(s.Nth)
	}
	return text
}

// parseSelector parses the words of a selector.
func parseSelector(words []string) (Selector, error) {
	var s Selector
	// The last word can end in #n.
	last := &words[len(words)-1]
	if word, n, ok := strings.Cut(*last, "#"); ok {
		nth, err := strconv.Atoi(n)
		if err != nil || nth < 1 || word == "" {
			return s, fmt.Errorf("%q: #n takes a number from 1", *last)
		}
		words = slices.Clone(words)
		words[len(words)-1], s.Nth = word, nth
	}
	s.Kind = simnode.Kind(words[0])
	args := words[1:]
	switch {
	case s.Kind == simnode.KindHook:
		return s, s.parseHook(args)
	case s.Kind == simnode.KindCrash:
		if len(args) != 1 {
			return s, fmt.Errorf("crash takes an executor")
		}
		s.Executor = args[0]
	case s.Kind == KindRun:
		if len(args) < 2 {
			return s, fmt.Errorf("run takes a run and what happened to it")
		}
		s.Run, s.RunEvent = args[0], strings.Join(args[1:], " ")
		switch ev := args[1:]; {
		case len(ev) == 1 && slices.Contains(runEvents, ev[0]):
		case len(ev) == 2 && ev[0] == "wave":
			if k, err := strconv.Atoi(ev[1]); err != nil || k < 1 {
				return s, fmt.Errorf("run %s wave %s: a wave is a number from 1", s.Run, ev[1])
			}
		case len(ev) == 2 && ev[0] == "stage":
		case len(ev) == 3 && ev[0] == "handed" && ev[1] == "over":
		case (len(ev) == 3 || len(ev) == 4) && ev[0] == "saved":
		default:
			return s, fmt.Errorf("run %s %s: not %s, wave K, stage S, handed over N or saved N STATE [STEP]", s.Run, s.RunEvent, strings.Join(runEvents, ", "))
		}
	case s.Kind == KindResume:
		if len(args) != 1 {
			return s, fmt.Errorf("resume takes a run")
		}
		s.Run = args[0]
	case slices.Contains(nodeKinds, s.Kind):
		if len(args) > 1 {
			return s, fmt.Errorf("%s takes one node", s.Kind)
		}
		if len(args) == 1 {
			s.Node = args[0]
		}
	default:
		return s, fmt.Errorf("no event %q", words[0])
	}
	return s, nil
}

// parseHook parses "H [on N] [for T]". Its last word may end in ":", and the words of the answer
// follow.
func (s *Selector) parseHook(args []string) error {
	var call []string
	for i, w := range args {
		if before, ok := strings.CutSuffix(w, ":"); ok {
			call = append(call, before)
			s.Result = strings.Join(args[i+1:], " ")
			if s.Result == "" || !slices.Contains(results, strings.Fields(s.Result)[0]) {
				return fmt.Errorf("hook: the answer %q is not %s", s.Result, strings.Join(results, ", "))
			}
			break
		}
		call = append(call, w)
	}
	if len(call) == 0 || call[0] == "" {
		return fmt.Errorf("hook takes a hook")
	}
	s.Hook = call[0]
	for rest := call[1:]; len(rest) > 0; rest = rest[2:] {
		if len(rest) < 2 {
			return fmt.Errorf("hook %s: %q takes a node", s.Hook, rest[0])
		}
		switch rest[0] {
		case "on":
			s.Node = rest[1]
		case "for":
			s.Target = rest[1]
		default:
			return fmt.Errorf("hook %s: %q is not on or for", s.Hook, rest[0])
		}
	}
	return nil
}

// Matches reports whether s selects the event e, without regard to Nth. e can be a node's event, or
// one that a simulation records about a run, a fault or a resume.
func (s Selector) Matches(e simnode.Event) bool {
	if e.Kind != s.Kind || s.Node != "" && e.Node != s.Node {
		return false
	}
	switch s.Kind {
	case KindRun:
		return e.Run == s.Run && e.Detail == s.RunEvent
	case KindResume:
		return e.Run == s.Run
	case simnode.KindHook:
		return e.Hook == s.Hook && (s.Target == "" || e.Target == s.Target) && wordsPrefix(e.Result, s.Result)
	case simnode.KindCrash:
		return e.Executor == s.Executor
	}
	return true
}

// wordsPrefix reports whether text begins with the words of prefix.
func wordsPrefix(text, prefix string) bool {
	p, t := strings.Fields(prefix), strings.Fields(text)
	return len(p) <= len(t) && slices.Equal(p, t[:len(p)])
}
