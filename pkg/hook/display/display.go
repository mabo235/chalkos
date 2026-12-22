// Package display has the display schema status.chalkos.dev/v1. These are the facts of a flavor's
// status hook, which chalkctl status, statusview and the console show in the same way for every
// flavor. A status is a list of blocks. Each block has a line, an optional table under it, and a
// flag that marks it as a problem.
//
// A hook written in Go returns a Status. A hook in another language declares Schema as its facts
// schema, and the image's build checks this.
package display

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/chalkos-dev/chalkos/pkg/hook"
)

// APIVersion is the version of the display schema.
const APIVersion = "status.chalkos.dev/v1"

// Status is the facts of a status hook.
type Status struct {
	Blocks []Block `json:"blocks"`
}

// Block is a line of the status with an optional table under it. If Problem is set, chalkctl status
// counts the block as one of the node's problems, and the console shows it in its warning colour.
type Block struct {
	Line    string `json:"line"`
	Table   *Table `json:"table,omitempty"`
	Problem bool   `json:"problem,omitempty"`
}

// Table is the table under a block's line, with column headings and rows of cells.
type Table struct {
	Columns []string   `json:"columns"`
	Rows    [][]string `json:"rows"`
}

// schema is the facts schema of a hook that returns a Status.
var schema = hook.Describe(hook.Read("status", func(context.Context, hook.Call, hook.None) hook.Result[Status] {
	return hook.OK(Status{}, "")
})).Hooks[0].Facts

// Schema returns the JSON Schema of a status hook's facts, as Describe generates it for a hook that
// returns a Status.
func Schema() *structpb.Struct { return proto.CloneOf(schema) }

// IsSchema reports whether s, a hook's facts schema, is the display schema. s may lack the order of
// the properties.
func IsSchema(s *structpb.Struct) bool { return s != nil && hook.SameSchema(s, schema) }

// Decode decodes a status hook's facts from a decoded JSON object. It refuses fields that are not
// in the schema.
func Decode(facts map[string]any) (Status, error) {
	data, err := json.Marshal(facts)
	if err != nil {
		return Status{}, err
	}
	var s Status
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&s); err != nil {
		return Status{}, fmt.Errorf("the status is not of %s: %w", APIVersion, err)
	}
	return s, nil
}

// Hooks are the status hooks in a flavor's orchestration descriptor. A client with the reader role
// may call Hook. Admin is only called with the admin role or on the console. Each is empty if the
// descriptor does not have it.
type Hooks struct {
	Hook  string `json:"hook"`
	Admin string `json:"admin"`
}

// HooksOf returns the status hooks in an image's orchestration.json. They are empty without a
// descriptor. It only reads this part, so that a renderer does not link the code that checks
// descriptors.
func HooksOf(orchestration []byte) (Hooks, error) {
	if len(orchestration) == 0 {
		return Hooks{}, nil
	}
	var d struct {
		Status Hooks `json:"status"`
	}
	if err := json.Unmarshal(orchestration, &d); err != nil {
		return Hooks{}, fmt.Errorf("orchestration.json: %w", err)
	}
	return d.Status, nil
}
