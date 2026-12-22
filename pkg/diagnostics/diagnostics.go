// Package diagnostics reads the diagnostics that an image declares in diagnostics.json. These are
// read-only commands from the image's store. chalkd runs them for clients of the node API, each in
// a sandboxed transient systemd unit.
package diagnostics

import (
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"time"

	"github.com/chalkos-dev/chalkos/pkg/command"
	"github.com/chalkos-dev/chalkos/pkg/jsonfile"
)

// MaxOutput is the most bytes of a run's output that chalkd sends, for standard output and error
// together.
const MaxOutput = 1 << 20

// MaxTimeout is the longest timeout that a diagnostic can declare.
const MaxTimeout = 10 * time.Minute

// The types of a parameter.
const (
	TypeAddress   = "address"
	TypePrefix    = "prefix"
	TypeHostname  = "hostname"
	TypeInterface = "interface"
	TypeInt       = "int"
	TypeEnum      = "enum"
	TypePattern   = "pattern"
)

var parameterTypes = []string{TypeAddress, TypePrefix, TypeHostname, TypeInterface, TypeInt, TypeEnum, TypePattern}

// roles are the client roles that a diagnostic can require, with pki's names.
var roles = []string{"reader", "operator", "admin"}

// nameForm is the pattern for the name of a diagnostic or a parameter.
const nameForm = "[a-z][a-z0-9-]*"

// MaxName is the longest name of a diagnostic. The name is part of the unit names of its runs.
const MaxName = 64

// groupForm is the pattern for a group of a diagnostic's process.
const groupForm = "[a-z_][a-z0-9_-]*"

// NamespaceDir is the directory of the named network namespaces in which a diagnostic may run.
const NamespaceDir = "/run/netns"

// namespaceForm is the pattern for a diagnostic's network namespace. It allows letters, digits, _,
// ., - and placeholders, but no . or - at the start. After the placeholders are replaced, the name
// is checked again with filledNamespace.
const namespaceForm = `([A-Za-z0-9_]|\{` + nameForm + `\})([A-Za-z0-9_.-]|\{` + nameForm + `\})*`

// capabilities are the names of the Linux capabilities.
var capabilities = []string{
	"CAP_CHOWN", "CAP_DAC_OVERRIDE", "CAP_DAC_READ_SEARCH", "CAP_FOWNER", "CAP_FSETID", "CAP_KILL",
	"CAP_SETGID", "CAP_SETUID", "CAP_SETPCAP", "CAP_LINUX_IMMUTABLE", "CAP_NET_BIND_SERVICE",
	"CAP_NET_BROADCAST", "CAP_NET_ADMIN", "CAP_NET_RAW", "CAP_IPC_LOCK", "CAP_IPC_OWNER",
	"CAP_SYS_MODULE", "CAP_SYS_RAWIO", "CAP_SYS_CHROOT", "CAP_SYS_PTRACE", "CAP_SYS_PACCT",
	"CAP_SYS_ADMIN", "CAP_SYS_BOOT", "CAP_SYS_NICE", "CAP_SYS_RESOURCE", "CAP_SYS_TIME",
	"CAP_SYS_TTY_CONFIG", "CAP_MKNOD", "CAP_LEASE", "CAP_AUDIT_WRITE", "CAP_AUDIT_CONTROL",
	"CAP_SETFCAP", "CAP_MAC_OVERRIDE", "CAP_MAC_ADMIN", "CAP_SYSLOG", "CAP_WAKE_ALARM",
	"CAP_BLOCK_SUSPEND", "CAP_AUDIT_READ", "CAP_PERFMON", "CAP_BPF", "CAP_CHECKPOINT_RESTORE",
}

// adminCapabilities are the capabilities that reach beyond the sandbox. They give access to files
// regardless of their modes, such as the units' credentials, to other processes, raw devices,
// kernel modules, BPF, mounts, other users' identities and device nodes. Only a diagnostic for the
// admin role may have them.
var adminCapabilities = []string{
	"CAP_DAC_OVERRIDE", "CAP_DAC_READ_SEARCH", "CAP_SYS_ADMIN", "CAP_SYS_PTRACE", "CAP_SYS_RAWIO",
	"CAP_SYS_MODULE", "CAP_SETUID", "CAP_SETGID", "CAP_SETPCAP", "CAP_BPF", "CAP_MKNOD",
}

var (
	namePattern = regexp.MustCompile("^" + nameForm + "$")
	// placeholder matches a parameter in an argument of a command.
	placeholder  = regexp.MustCompile(`\{(` + nameForm + `)\}`)
	groupPattern = regexp.MustCompile("^" + groupForm + "$")
	// timeoutPattern matches a timeout in seconds or minutes, the format of the image's option.
	timeoutPattern   = regexp.MustCompile(`^[1-9][0-9]*[sm]$`)
	namespacePattern = regexp.MustCompile("^" + namespaceForm + "$")
	// filledNamespace matches the name of a file below NamespaceDir, as `ip netns` uses it. It
	// excludes . and .., slashes, and names that a program could read as an option.
	filledNamespace = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,254}$`)
)

// Definition is a diagnostic in diagnostics.json: the command to run, the parameters for its
// placeholders, the lowest client role that may run it, its timeout, the capabilities and groups of
// its process, and its network namespace.
type Definition struct {
	Description  string               `json:"description"`
	Command      []string             `json:"command"`
	Parameters   map[string]Parameter `json:"parameters"`
	Role         string               `json:"role"`
	Timeout      string               `json:"timeout"`
	Capabilities []string             `json:"capabilities"`
	Groups       []string             `json:"groups"`
	// NetworkNamespace is the name below NamespaceDir of the network namespace to run in. It can
	// have placeholders like the command. If it is empty, the diagnostic runs in the host's
	// network.
	NetworkNamespace string `json:"networkNamespace"`
}

// Parameter is a value that a call passes to a diagnostic. An int is limited by Min and Max, an
// enum must be one of Values, and a pattern must match all of Regex. A call may leave out a
// parameter that is Optional or has a Default. In the first case the arguments that contain it are
// dropped, in the second the default is used.
type Parameter struct {
	Type        string   `json:"type"`
	Description string   `json:"description"`
	Optional    bool     `json:"optional"`
	Default     string   `json:"default"`
	Min         *int64   `json:"min"`
	Max         *int64   `json:"max"`
	Values      []string `json:"values"`
	Regex       string   `json:"regex"`
}

// Read reads the image's diagnostics.json and refuses a diagnostic that chalkd could not run. If
// the file is missing, the image has no diagnostics.
func Read(path string) (map[string]Definition, error) {
	return jsonfile.ReadDefs(path, "diagnostic", func(name string, d Definition) error {
		switch {
		case !namePattern.MatchString(name):
			return fmt.Errorf("the name is not of the form %s", nameForm)
		case len(name) > MaxName:
			return fmt.Errorf("the name is longer than %d characters", MaxName)
		}
		return d.Check()
	})
}

// Check returns an error if chalkd could not run the diagnostic as declared:
//
//   - the command is outside the image's store;
//   - chalkd does not know the role, timeout, capability or group;
//   - a role below admin has one of adminCapabilities;
//   - no call could turn the namespace into a name below NamespaceDir;
//   - placeholders and parameters do not match;
//   - the namespace uses an optional parameter;
//   - a parameter's declaration does not fit its type.
func (d Definition) Check() error {
	if len(d.Command) == 0 {
		return errors.New("its command is empty")
	}
	if !command.InStore(d.Command[0]) || placeholder.MatchString(d.Command[0]) {
		return fmt.Errorf("its command runs %s, which is no program of the image's store", d.Command[0])
	}
	if !slices.Contains(roles, d.Role) {
		return fmt.Errorf("its role is %q, not reader, operator or admin", d.Role)
	}
	if t, err := time.ParseDuration(d.Timeout); !timeoutPattern.MatchString(d.Timeout) || err != nil || t < time.Second || t > MaxTimeout {
		return fmt.Errorf("its timeout is %q, not a duration from 1s to 10m", d.Timeout)
	}
	for _, c := range d.Capabilities {
		if !slices.Contains(capabilities, c) {
			return fmt.Errorf("%q is no capability, such as CAP_NET_RAW", c)
		}
		if d.Role != "admin" && slices.Contains(adminCapabilities, c) {
			return fmt.Errorf("%s reaches past the sandbox, so only a diagnostic of the admin role takes it, not one of the %s role", c, d.Role)
		}
	}
	for _, g := range d.Groups {
		if !groupPattern.MatchString(g) {
			return fmt.Errorf("group %q is not of the form %s", g, groupForm)
		}
	}
	if ns := d.NetworkNamespace; ns != "" && (!namespacePattern.MatchString(ns) || !filledNamespace.MatchString(placeholder.ReplaceAllString(ns, "x"))) {
		return fmt.Errorf("its network namespace %q is no name of letters, digits, _, . and - with parameters in braces that starts with neither . nor - and fills to at most 255 characters", ns)
	}
	named := d.named()
	for _, p := range named {
		if _, ok := d.Parameters[p]; !ok {
			return fmt.Errorf("its command or network namespace names {%s}, which is no parameter", p)
		}
	}
	for _, p := range slices.Sorted(maps.Keys(d.Parameters)) {
		if !namePattern.MatchString(p) {
			return fmt.Errorf("parameter %q: the name is not of the form %s", p, nameForm)
		}
		if !slices.Contains(named, p) {
			return fmt.Errorf("parameter %s: its command names no {%s}", p, p)
		}
		if d.Parameters[p].Optional && slices.Contains(placeholders(d.NetworkNamespace), p) {
			return fmt.Errorf("parameter %s: the network namespace names it, so it is not optional", p)
		}
		if err := d.Parameters[p].check(); err != nil {
			return fmt.Errorf("parameter %s: %w", p, err)
		}
	}
	return nil
}

// RunTime returns Timeout as a duration. Check must have accepted it.
func (d Definition) RunTime() time.Duration {
	t, _ := time.ParseDuration(d.Timeout)
	return t
}

// named returns the parameters used in the command's arguments and the network namespace, in the
// order of their first use.
func (d Definition) named() []string {
	var names []string
	for _, arg := range append(slices.Clone(d.Command[1:]), d.NetworkNamespace) {
		for _, p := range placeholders(arg) {
			if !slices.Contains(names, p) {
				names = append(names, p)
			}
		}
	}
	return names
}

// placeholders returns the names of the parameters used in s.
func placeholders(s string) []string {
	var names []string
	for _, m := range placeholder.FindAllStringSubmatch(s, -1) {
		names = append(names, m[1])
	}
	return names
}
