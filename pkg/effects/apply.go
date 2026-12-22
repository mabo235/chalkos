package effects

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log"
	"maps"
	"os"
	"slices"
	"strings"

	"github.com/chalkos-dev/chalkos/pkg/tool"
	"github.com/chalkos-dev/chalkos/pkg/tool/systemctl"
)

// Actions are the combined actions of the due effects. Run is in the order of the effects' names.
// Hints has the hint for every unit that any effect of the image restarts, even if that effect is
// not due.
type Actions struct {
	Reload, Restart []string
	Start           map[string]bool
	Run             [][]string
	Hints           map[string]Hint
}

// ActionsOf returns the combined actions of the due effects. defs are all effects of the image.
func ActionsOf(defs map[string]Definition, due []string) Actions {
	a := Actions{Start: map[string]bool{}, Hints: map[string]Hint{}}
	for _, name := range slices.Sorted(maps.Keys(defs)) {
		if d := defs[name]; d.Hint != nil {
			for _, unit := range d.Restart {
				a.Hints[unit] = *d.Hint
			}
		}
	}
	for _, name := range due {
		d := defs[name]
		a.Reload = append(a.Reload, d.Reload...)
		a.Restart = append(a.Restart, d.Restart...)
		for _, unit := range d.Restart {
			a.Start[unit] = a.Start[unit] || d.Start
		}
		if len(d.Run) > 0 && !slices.ContainsFunc(a.Run, func(run []string) bool { return slices.Equal(run, d.Run) }) {
			a.Run = append(a.Run, d.Run)
		}
	}
	slices.Sort(a.Reload)
	slices.Sort(a.Restart)
	a.Reload, a.Restart = slices.Compact(a.Reload), slices.Compact(a.Restart)
	return a
}

// ByHand returns the text that tells the operator which actions are still to be done.
func (a Actions) ByHand() string {
	var todo []string
	if len(a.Reload) > 0 {
		todo = append(todo, "reload "+strings.Join(a.Reload, " "))
	}
	for _, argv := range a.Run {
		quoted := make([]string, len(argv))
		for i, arg := range argv {
			quoted[i] = shellQuote(arg)
		}
		todo = append(todo, "run "+strings.Join(quoted, " "))
	}
	if len(a.Restart) > 0 {
		todo = append(todo, "restart "+strings.Join(a.Restart, " "))
	}
	if len(todo) == 0 {
		return ""
	}
	return "; the delivery is applied, so " + strings.Join(todo, " and ") + " by hand once that is fixed, or deliver it again"
}

// shellQuote puts an argument in single quotes if it is empty or a shell would split or expand it.
func shellQuote(arg string) string {
	if arg != "" && !strings.ContainsAny(arg, " \t\n\"'\\$`;&|<>()*?[]{}~#!") {
		return arg
	}
	return "'" + strings.ReplaceAll(arg, "'", `'\''`) + "'"
}

// ApplyError is the error of Apply. Err has the joined failures, and ByHand the actions that are
// still to be done. Why comes from the hint of a unit that did not restart. It explains why the
// unit may fail to start, which systemctl's error does not. It is empty without a hint.
type ApplyError struct {
	Err    error
	Why    string
	ByHand Actions
}

func (e *ApplyError) Error() string {
	if e.Why != "" {
		return fmt.Sprintf("%v; %s%s", e.Err, e.Why, e.ByHand.ByHand())
	}
	return fmt.Sprintf("%v%s", e.Err, e.ByHand.ByHand())
}

func (e *ApplyError) Unwrap() error { return e.Err }

// Apply reloads the running units of a.Reload, runs the commands of a.Run and then restarts the
// units of a.Restart. It returns the restarted units.
//
// A unit that is restarted is not reloaded too, because the restart reads everything a reload
// would. A failed unit of a.Reload is restarted, because systemctl does not reload failed units.
//
// All restarts happen after the reloads, even if a reloaded unit is ordered after a restarted one.
// If a unit's reload depends on the work of such a unit, it must request that work itself, for
// example by restarting the unit.
//
// The restarts take one systemctl call per mode:
//   - try-restart for a normal restart, so that a unit that never started or was stopped stays
//     stopped;
//   - restart for a unit whose effect also starts it;
//   - reset-failed and restart for a failed unit. The new config may fix it, and try-restart would
//     skip it.
//
// If an action fails, the others are still done. The error is an *ApplyError.
func Apply(ctx context.Context, r tool.Runner, a Actions) ([]string, error) {
	states := map[string]string{}
	for _, unit := range append(slices.Clone(a.Reload), a.Restart...) {
		if _, ok := states[unit]; ok {
			continue
		}
		state, err := systemctl.ActiveState(ctx, r, unit)
		if err != nil {
			log.Printf("the state of %s: %v; acting on it as if it ran", unit, err)
		}
		states[unit] = state
	}
	var errs []error
	var reload, failedUnits []string
	for _, unit := range a.Reload {
		if slices.Contains(a.Restart, unit) {
			continue
		}
		// A unit that is not running reads its config when it starts. A failed unit is restarted.
		if states[unit] == "failed" {
			failedUnits = append(failedUnits, unit)
			continue
		}
		if states[unit] == "inactive" {
			continue
		}
		reload = append(reload, unit)
	}
	var start, try []string
	for _, unit := range a.Restart {
		switch {
		case states[unit] == "failed":
			failedUnits = append(failedUnits, unit)
		case a.Start[unit]:
			start = append(start, unit)
		default:
			try = append(try, unit)
		}
	}
	slices.Sort(failedUnits)
	slices.Sort(start)
	inOrder := unitOrder(ctx, r, reload, append(slices.Clone(failedUnits), start...), try)
	byHand := Actions{}
	reload = inOrder(reload)
	if len(reload) > 0 {
		if _, err := tool.Run(ctx, r, "systemctl", append([]string{"reload"}, reload...)...); err != nil {
			byHand.Reload = reload
			errs = append(errs, fmt.Errorf("reload %s: %w", strings.Join(reload, " "), err))
		}
	}
	for _, argv := range a.Run {
		if _, err := tool.Run(ctx, r, argv[0], argv[1:]...); err != nil {
			byHand.Run = append(byHand.Run, argv)
			errs = append(errs, fmt.Errorf("run %s: %w", strings.Join(argv, " "), err))
		}
	}
	var restarted []string
	run := func(verb string, units []string) {
		if len(units) == 0 {
			return
		}
		if _, err := tool.Run(ctx, r, "systemctl", append([]string{verb}, units...)...); err != nil {
			byHand.Restart = append(byHand.Restart, units...)
			errs = append(errs, fmt.Errorf("%s %s: %w", verb, strings.Join(units, " "), err))
			return
		}
		restarted = append(restarted, units...)
	}
	if len(failedUnits) > 0 {
		// The earlier failures count towards the units' start limit, which could refuse the
		// restart.
		if _, err := tool.Run(ctx, r, "systemctl", append([]string{"reset-failed"}, failedUnits...)...); err != nil {
			byHand.Restart = append(byHand.Restart, failedUnits...)
			errs = append(errs, fmt.Errorf("reset-failed %s: %w", strings.Join(failedUnits, " "), err))
			failedUnits = nil
		}
	}
	start = append(failedUnits, start...)
	slices.Sort(start)
	run("restart", inOrder(start))
	run("try-restart", inOrder(try))
	if len(errs) > 0 {
		slices.Sort(byHand.Restart)
		e := &ApplyError{Err: errors.Join(errs...), ByHand: byHand}
		for _, unit := range byHand.Restart {
			if h, ok := a.Hints[unit]; ok {
				if why := hintText(h); why != "" {
					e.Why = why
					break
				}
			}
		}
		return nil, e
	}
	slices.Sort(restarted)
	return restarted, nil
}

// unitOrder returns a function that sorts the units of lists by their After= ordering.
//
// The order of the arguments matters because systemctl queues each unit's job in a separate
// transaction, and systemd only makes a job wait for jobs that are already queued. This only works
// within one systemctl call, so all reloads run before any restart.
//
// Details of the sorting:
//
//   - Before= of other units counts too, because systemd shows it as After=;
//   - a unit given by an alias is matched through its Names;
//   - units without an ordering between them keep their place;
//   - units in a cycle keep their order and come last;
//   - every list keeps its order if systemctl fails or answers for other units, as it does for a glob.
func unitOrder(ctx context.Context, r tool.Runner, lists ...[]string) func([]string) []string {
	keep := func(units []string) []string { return units }
	var units []string
	ask := false
	for _, l := range lists {
		ask = ask || len(l) > 1
		for _, u := range l {
			if !slices.Contains(units, u) {
				units = append(units, u)
			}
		}
	}
	if !ask {
		return keep
	}
	shown, err := systemctl.Show(ctx, r, units, "Names", "After")
	if err == nil && len(shown) != len(units) {
		err = fmt.Errorf("systemctl showed %d units", len(shown))
	}
	names := map[string][]string{}
	after := map[string][]string{}
	if err == nil {
		for i, props := range shown {
			names[units[i]] = strings.Fields(props["Names"])
			after[units[i]] = strings.Fields(props["After"])
			// For a glob, which an effect may use, systemctl shows the matching units instead.
			if !slices.Contains(names[units[i]], units[i]) {
				err = fmt.Errorf("systemctl showed %s where %s was asked for", cmp.Or(strings.Join(names[units[i]], " "), "no unit"), units[i])
				break
			}
		}
	}
	if err != nil {
		log.Printf("the order of %s: %v; acting on them in the order given", strings.Join(units, " "), err)
		return keep
	}
	// follows reports whether the unit u is ordered after the unit v.
	follows := func(u, v string) bool {
		return u != v && slices.ContainsFunc(after[u], func(d string) bool { return d == v || slices.Contains(names[v], d) })
	}
	return func(list []string) []string {
		rest := slices.Clone(list)
		sorted := make([]string, 0, len(list))
		for len(rest) > 0 {
			i := slices.IndexFunc(rest, func(u string) bool {
				return !slices.ContainsFunc(rest, func(v string) bool { return follows(u, v) })
			})
			if i < 0 {
				return append(sorted, rest...)
			}
			sorted = append(sorted, rest[i])
			rest = slices.Delete(rest, i, i+1)
		}
		return sorted
	}
}

// hintText returns a hint's text followed by the content of its file. If the hint has a file that
// is missing or has no text, the result is empty.
func hintText(h Hint) string {
	if h.File == "" {
		return h.Text
	}
	data, err := os.ReadFile(h.File)
	if why := strings.TrimSpace(string(data)); err == nil && why != "" {
		return h.Text + ": " + why
	}
	return ""
}
