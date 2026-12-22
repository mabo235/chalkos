// Package systemctl queries systemd about units by running systemctl through a tool.Runner.
package systemctl

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/chalkos-dev/chalkos/pkg/tool"
)

// Show returns the properties props of the given units in the same order, or of the manager if
// there are no units. For a glob it returns the units that match. The caller must therefore check
// that each result is for the unit it asked for, for example by its Names.
func Show(ctx context.Context, r tool.Runner, units []string, props ...string) ([]map[string]string, error) {
	args := []string{"show"}
	if len(props) > 0 {
		args = append(args, "--property="+strings.Join(props, ","))
	}
	out, err := tool.Run(ctx, r, "systemctl", append(args, units...)...)
	if err != nil {
		return nil, err
	}
	return parseShow(out), nil
}

// parseShow parses the output of systemctl show. Each unit has lines of name=value, and a blank
// line separates two units.
func parseShow(out []byte) []map[string]string {
	text := strings.TrimSpace(string(out))
	if text == "" {
		return nil
	}
	var units []map[string]string
	for block := range strings.SplitSeq(text, "\n\n") {
		props := map[string]string{}
		for line := range strings.SplitSeq(block, "\n") {
			if k, v, ok := strings.Cut(line, "="); ok {
				props[k] = v
			}
		}
		units = append(units, props)
	}
	return units
}

// UnitStart is a unit's state and the time when it last began to start.
type UnitStart struct {
	Unit        string
	ActiveState string
	// Since is when the unit last left the inactive or failed state, on CLOCK_MONOTONIC with
	// microsecond precision. A unit reads its credentials after that. Since is zero for a unit that
	// never started.
	Since time.Duration
}

// Started returns the state of each of the units and when it last began to start, in the same
// order. It does not start any unit.
func Started(ctx context.Context, r tool.Runner, units []string) ([]UnitStart, error) {
	out, err := tool.Run(ctx, r, "systemctl", append([]string{"show", "--property=Names,ActiveState,InactiveExitTimestampMonotonic"}, units...)...)
	if err != nil {
		return nil, err
	}
	shown := parseShow(out)
	if len(shown) != len(units) {
		return nil, fmt.Errorf("systemctl show answered for %d units, not the %d asked for", len(shown), len(units))
	}
	starts := make([]UnitStart, len(units))
	for i, unit := range units {
		props := shown[i]
		if !slices.Contains(strings.Fields(props["Names"]), unit) {
			return nil, fmt.Errorf("systemctl show answered for %s, not %s", props["Names"], unit)
		}
		us, err := strconv.ParseInt(props["InactiveExitTimestampMonotonic"], 10, 64)
		if err != nil {
			return nil, fmt.Errorf("%s: read when it started: %w", unit, err)
		}
		starts[i] = UnitStart{Unit: unit, ActiveState: props["ActiveState"], Since: time.Duration(us) * time.Microsecond}
	}
	return starts, nil
}

// ActiveState returns the ActiveState of unit, such as "active", "inactive" or "failed".
func ActiveState(ctx context.Context, r tool.Runner, unit string) (string, error) {
	out, err := tool.Run(ctx, r, "systemctl", "show", "--property=ActiveState", "--value", unit)
	return strings.TrimSpace(string(out)), err
}

// IsActive checks with systemctl is-active whether unit is active. err is nil only if it is. A unit
// that is reloading also counts as active. state is what systemctl printed, such as "failed". It is
// empty if systemctl printed nothing, for example because it did not run. IsActive may be called
// often, so systemctl's standard error goes only into err and not to the console.
func IsActive(ctx context.Context, r tool.Runner, unit string) (state string, err error) {
	out, err := r.Exec(ctx, tool.Cmd{Name: "systemctl", Args: []string{"is-active", unit}, Quiet: true})
	return strings.TrimSpace(string(out)), err
}

// FailedUnits returns the names of the failed units.
func FailedUnits(ctx context.Context, r tool.Runner) ([]string, error) {
	out, err := tool.Run(ctx, r, "systemctl", "list-units", "--state=failed", "--plain", "--no-legend", "--no-pager")
	if err != nil {
		return nil, err
	}
	return unitNames(out), nil
}

// Units returns the names of the units loaded in systemd that match one of patterns, such as
// "getty@*.service". Inactive units are included.
func Units(ctx context.Context, r tool.Runner, patterns ...string) ([]string, error) {
	out, err := tool.Run(ctx, r, "systemctl", append([]string{"list-units", "--all", "--plain", "--no-legend", "--no-pager"}, patterns...)...)
	if err != nil {
		return nil, err
	}
	return unitNames(out), nil
}

// Dependencies returns the names of units and of all their dependencies, recursively.
func Dependencies(ctx context.Context, r tool.Runner, units ...string) ([]string, error) {
	out, err := tool.Run(ctx, r, "systemctl", append([]string{"list-dependencies", "--all", "--plain", "--no-legend", "--no-pager"}, units...)...)
	if err != nil {
		return nil, err
	}
	return unitNames(out), nil
}

// unitNames returns the unit names in the lines of a systemctl list. The name is the first word
// that contains a dot. Some systemd versions print a mark before it, such as ● for a failed unit.
func unitNames(out []byte) []string {
	var names []string
	for line := range strings.Lines(string(out)) {
		for _, f := range strings.Fields(line) {
			if strings.Contains(f, ".") {
				names = append(names, f)
				break
			}
		}
	}
	return names
}
