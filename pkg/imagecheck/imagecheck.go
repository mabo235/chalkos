// Package imagecheck runs the checker of an image that is not running, which is the image's own
// `chalkd check`, and serves it the node's facts.
//
// chalkd mounts the image's store read-only through dm-verity, for example during an upgrade. The
// checker runs in a transient systemd unit with that store as /nix/store. The checker, its
// renderers and all programs they use therefore come from the image.
//
// The checker reads its input on standard input and writes its result to standard output, both as
// protobuf JSON of chalkos.check.v1. It requests facts one at a time over a Unix socket. Secret
// values in the input's documents are hashed, so the checker never sees them.
package imagecheck

import (
	"context"
	"encoding/json"
	"fmt"

	checkv1 "github.com/chalkos-dev/chalkos/pkg/api/check/v1"
	"github.com/chalkos-dev/chalkos/pkg/config"
)

// Image is the image whose checker runs.
type Image struct {
	Store   string // where the image's /nix/store is on this node
	System  string // the image's NixOS system, a store path
	Checker string // where its chalkd is on this node: System's sw/bin/chalkd, links followed within the image
}

// CheckerPath is the path of the checker, the image's chalkd, in the image's system.
const CheckerPath = "/sw/bin/chalkd"

// Facts loads the node's facts for the checker, as the image declares them. Command facts read
// input on standard input, with config and oldConfig in the form that rules see. Calls are made one
// at a time, so an implementation need not be safe for concurrent use.
type Facts interface {
	Fact(name string, input map[string]any) (any, error)
}

// Runner runs an image's checker with the input in and returns its result. An error means that the
// checker could not run or did not answer. A refusal is part of the result.
type Runner interface {
	Run(ctx context.Context, img Image, in *checkv1.Input, f Facts) (*checkv1.Result, error)
}

// Encode encodes docs for the input or the result, each document as a JSON object. Only redacted
// documents are sent to a checker, and only those come back.
func Encode(docs config.Redacted) ([]string, error) {
	out := make([]string, docs.Len())
	for i, d := range docs.Documents() {
		data, err := json.Marshal(d.Object)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", d, err)
		}
		out[i] = string(data)
	}
	return out, nil
}

// Decode decodes the documents of an input or a result and keeps numbers exact. chalkd cannot trust
// the documents in a checker's result, so config.Restore compares them with what was delivered.
func Decode(objects []string) ([]config.Document, error) {
	docs := make([]config.Document, len(objects))
	for i, o := range objects {
		d, err := config.FromJSON([]byte(o))
		if err != nil {
			return nil, fmt.Errorf("document %d: %w", i+1, err)
		}
		docs[i] = d
	}
	return docs, nil
}

// DecodeRedacted is like Decode for the input of a checker. chalkd redacted these documents before
// it encoded them.
func DecodeRedacted(objects []string) (config.Redacted, error) {
	docs, err := Decode(objects)
	if err != nil {
		return config.Redacted{}, err
	}
	out := make([]map[string]any, len(docs))
	for i, d := range docs {
		out[i] = d.Object
	}
	return config.RedactedObjects(out), nil
}
