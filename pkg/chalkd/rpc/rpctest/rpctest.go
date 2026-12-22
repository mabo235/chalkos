// Package rpctest has checks for chalkd's tests. They compare the node API with the permissions of
// its procedures, and test which arguments chalkd's commands refuse.
package rpctest

import (
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"google.golang.org/protobuf/reflect/protoreflect"

	nodev1 "github.com/chalkos-dev/chalkos/pkg/api/node/v1"
	"github.com/chalkos-dev/chalkos/pkg/chalkd/rpc"
	"github.com/chalkos-dev/chalkos/pkg/pki"
)

// checkConsole fails t if perms let the console call a procedure of the admin or node role that is
// not one of its actions. It also fails if the console's actions differ from the given procedures.
// A person at the machine may read the node, act on it as an operator, and roll back its config.
func checkConsole(t *testing.T, perms map[string]rpc.Permission, actions ...string) {
	t.Helper()
	var got []string
	for procedure, p := range perms {
		switch {
		case p.Console == rpc.ConsoleAction:
			got = append(got, procedure)
		case p.Console != rpc.ConsoleDenied && (p.Role == pki.RoleAdmin || p.Role == pki.RoleNode):
			t.Errorf("the console may call %s, which needs the %s role", procedure, p.Role)
		}
	}
	slices.Sort(got)
	if want := slices.Sorted(slices.Values(actions)); !slices.Equal(got, want) {
		t.Errorf("the console's actions are %v, want %v", got, want)
	}
}

// CheckAPI fails t unless perms has exactly one entry for each RPC of the service in protoFile.
// chalkd refuses a procedure without an entry.
//
// Each RPC's comment is shown in the API reference, so it must state the modes, role and flavor of
// its permission. If the console may call the RPC, the comment must say "The console may call it."
// or "The console may call it while the image allows the console's actions.".
//
// flavorName is "" for the node API. consoleActions are the console's actions.
func CheckAPI(t *testing.T, protoFile string, service protoreflect.ServiceDescriptor, perms map[string]rpc.Permission, flavorName string, consoleActions ...string) {
	t.Helper()
	checkConsole(t, perms, consoleActions...)
	data, err := os.ReadFile(protoFile)
	if err != nil {
		t.Fatal(err)
	}
	available := regexp.MustCompile(`Available in (maintenance and normal|maintenance|normal) mode to (readers|operators|admins|nodes)(?:, on images with the (\w+) flavor)?\.`)
	console := regexp.MustCompile(`The console may call it( while the image allows the console's actions)?\.`)
	rpcLine := regexp.MustCompile(`^rpc (\w+)\(`)
	modes := map[string][]nodev1.Mode{"maintenance and normal": rpc.AnyMode, "maintenance": rpc.MaintenanceOnly, "normal": rpc.NormalOnly}
	roles := map[string]pki.Role{"readers": pki.RoleReader, "operators": pki.RoleOperator, "admins": pki.RoleAdmin, "nodes": pki.RoleNode}
	var comment []string
	rpcs := 0
	for line := range strings.Lines(string(data)) {
		line = strings.TrimSpace(line)
		if text, ok := strings.CutPrefix(line, "//"); ok {
			comment = append(comment, strings.TrimSpace(text))
			continue
		}
		if m := rpcLine.FindStringSubmatch(line); m != nil {
			rpcs++
			p := perms["/"+string(service.FullName())+"/"+m[1]]
			joined := strings.Join(comment, " ")
			a := available.FindStringSubmatch(joined)
			switch {
			case a == nil:
				t.Errorf("the comment of %s names no modes and role", m[1])
			case !slices.Equal(modes[a[1]], p.Modes) || roles[a[2]] != p.Role || strings.ToLower(a[3]) != flavorName:
				t.Errorf("the comment of %s says %q, the permission is %v to %s of the flavor %q", m[1], a[0], p.Modes, p.Role, flavorName)
			}
			said := rpc.ConsoleDenied
			if c := console.FindStringSubmatch(joined); c != nil {
				said = rpc.ConsoleAllowed
				if c[1] != "" {
					said = rpc.ConsoleAction
				}
			}
			if said != p.Console {
				t.Errorf("the comment of %s gives the console %v, the permission %v", m[1], said, p.Console)
			}
		}
		comment = nil
	}
	if rpcs != len(perms) {
		t.Errorf("%s declares %d RPCs, the permissions have %d", protoFile, rpcs, len(perms))
	}
}

// Refused reports whether cmd refuses args before it runs, which chalkd reports as a usage error.
// The reason can be an unknown flag, a missing required flag, or positional arguments that its Args
// refuses. cmd's flags keep the values from args.
func Refused(cmd *cobra.Command, args []string) bool {
	if err := cmd.ParseFlags(args); err != nil {
		return true
	}
	return cmd.ValidateRequiredFlags() != nil || cmd.ValidateFlagGroups() != nil || cmd.ValidateArgs(cmd.Flags().Args()) != nil
}
