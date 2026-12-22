package hook

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"path/filepath"
	"slices"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	hookv1 "github.com/chalkos-dev/chalkos/pkg/api/hook/v1"
)

// TableAPIVersion is the version of an image's hooks.json.
const TableAPIVersion = "hooks.chalkos.dev/v1"

// TableFile is the name of the hook table in an image's contract directory.
const TableFile = "hooks.json"

// The roles that a hook can require, with pki's names. The node role is for the other nodes of the
// cluster. The peer in a ProgramRequest says which node calls.
const (
	RoleReader   = "reader"
	RoleOperator = "operator"
	RoleAdmin    = "admin"
	RoleNode     = "node"
)

// Table is an image's hook table. It has every hook of the flavor and says which ones chalkd calls
// itself.
type Table struct {
	APIVersion string           `json:"apiVersion"`
	Flavor     string           `json:"flavor"`
	Hooks      map[string]Entry `json:"hooks"`
	Points     Points           `json:"points,omitzero"`

	schemas map[string]*hookv1.HookSchema
}

// Points names the hooks of a table that chalkd calls itself. A name is empty if there is no such
// hook.
type Points struct {
	// DeliveryCheck is the hook that chalkd calls before a delivery changes the node. See the
	// function DeliveryCheck.
	DeliveryCheck string `json:"deliveryCheck,omitempty"`
}

// Entry is a hook in a table: a program with its sandbox, the role that a caller needs, and the
// hook's schema.
type Entry struct {
	Program []string `json:"program,omitempty"`
	Role    string   `json:"role"`
	// Sandbox has the hook's systemd service settings, which are added to chalkd's hardened ones.
	// chalkosLib.sandbox generates them. A value is a string, a number, a bool or a list of
	// strings.
	Sandbox map[string]any  `json:"sandbox,omitempty"`
	Schema  json.RawMessage `json:"schema"`
	// Materials are the materials that a program hook gets as its credentials
	// material_<material>.<file>. The name node stands for the node's own certificate.
	Materials []string `json:"materials,omitempty"`
}

// ParseTable parses a hook table. It refuses another version, unknown fields and malformed entries.
func ParseTable(data []byte) (*Table, error) {
	var t Table
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&t); err != nil {
		return nil, fmt.Errorf("hooks.json: %w", err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New("hooks.json: data after the JSON value")
	}
	if t.APIVersion != TableAPIVersion {
		return nil, fmt.Errorf("hooks.json is of %s; this chalkd reads %s", t.APIVersion, TableAPIVersion)
	}
	if t.Flavor == "" {
		return nil, errors.New("hooks.json names no flavor")
	}
	t.schemas = make(map[string]*hookv1.HookSchema, len(t.Hooks))
	// Sorted, so that a table with several problems always reports the same one.
	for _, name := range slices.Sorted(maps.Keys(t.Hooks)) {
		s, err := t.Hooks[name].check(name)
		if err != nil {
			return nil, fmt.Errorf("hooks.json: hook %s: %w", name, err)
		}
		t.schemas[name] = s
	}
	if err := t.checkPoints(); err != nil {
		return nil, fmt.Errorf("hooks.json: %w", err)
	}
	return &t, nil
}

// checkPoints checks that each point names a hook in the table with the effect, arguments and
// timeout that the point needs.
func (t *Table) checkPoints() error {
	name := t.Points.DeliveryCheck
	if name == "" {
		return nil
	}
	s, ok := t.schemas[name]
	switch {
	case !ok:
		return fmt.Errorf("the delivery check %s is no hook of the table", name)
	case s.Effect != hookv1.HookSchema_EFFECT_READ:
		return fmt.Errorf("the delivery check %s writes; a delivery check reads alone", name)
	case !SameSchema(s.Args, DeliverySchema()):
		return fmt.Errorf("the delivery check %s takes arguments of its own; it takes %s, as hook.DeliveryCheck declares them", name, DeliveryAPIVersion)
	case s.Timeout.AsDuration() > MaxDeliveryTimeout:
		return fmt.Errorf("the delivery check %s may run %v; a delivery check runs %v at most", name, s.Timeout.AsDuration(), MaxDeliveryTimeout)
	}
	return nil
}

// check checks the entry of the hook name and returns its schema.
func (e Entry) check(name string) (*hookv1.HookSchema, error) {
	switch {
	case len(e.Program) == 0:
		return nil, fmt.Errorf("it names no program")
	case !filepath.IsAbs(e.Program[0]):
		return nil, fmt.Errorf("the program %q is not an absolute path", e.Program[0])
	}
	switch e.Role {
	case RoleReader, RoleOperator, RoleAdmin, RoleNode:
	default:
		return nil, fmt.Errorf("the role %q is none of reader, operator, admin and node", e.Role)
	}
	var s hookv1.HookSchema
	if err := protojson.Unmarshal(e.Schema, &s); err != nil {
		return nil, fmt.Errorf("its schema: %w", err)
	}
	switch {
	case s.Name != name:
		return nil, fmt.Errorf("its schema is of hook %q", s.Name)
	case s.Effect != hookv1.HookSchema_EFFECT_READ && s.Effect != hookv1.HookSchema_EFFECT_WRITE:
		return nil, fmt.Errorf("its schema names no effect")
	}
	if err := checkSchema(&s); err != nil {
		return nil, err
	}
	return &s, nil
}

// Hook returns the entry of the hook name and a copy of its schema. It returns false if there is
// none or the table is nil.
func (t *Table) Hook(name string) (Entry, *hookv1.HookSchema, bool) {
	if t == nil {
		return Entry{}, nil, false
	}
	e, ok := t.Hooks[name]
	if !ok {
		return Entry{}, nil, false
	}
	return e, proto.CloneOf(t.schemas[name]), true
}
