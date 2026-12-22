package flavor_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"connectrpc.com/connect/v2"

	"github.com/chalkos-dev/chalkos/pkg/client"
	"github.com/chalkos-dev/chalkos/pkg/config"
	"github.com/chalkos-dev/chalkos/pkg/sdk/flavor"
)

type named string

func (n named) Name() string { return string(n) }

// filtering keeps only the documents of its kind, and issues one payload per node.
type filtering struct {
	named
	kind string
}

func (f filtering) NodeDocuments(docs []config.Document) []config.Document {
	var kept []config.Document
	for _, d := range docs {
		if d.Kind == f.kind {
			kept = append(kept, d)
		}
	}
	return kept
}

// TestSetCheck proves that Check refuses two flavors with the same name.
func TestSetCheck(t *testing.T) {
	if err := (flavor.Set{named("a"), named("b")}).Check(); err != nil {
		t.Errorf("distinct names refused: %v", err)
	}
	err := (flavor.Set{named("a"), named("a")}).Check()
	if err == nil || !strings.Contains(err.Error(), "two flavors are called a") {
		t.Errorf("Check = %v", err)
	}
}

// TestSetDocuments proves that NodeDocuments runs every flavor's filter in order, and that Hooks
// finds the flavors that have a part.
func TestSetDocuments(t *testing.T) {
	docs := []config.Document{{Kind: "Node"}, {Kind: "Addon"}}
	s := flavor.Set{named("plain"), filtering{named("k"), "Node"}}
	if got := s.NodeDocuments(docs); len(got) != 1 || got[0].Kind != "Node" {
		t.Errorf("NodeDocuments = %v", got)
	}
	if got := flavor.Hooks[flavor.Documents](s); len(got) != 1 {
		t.Errorf("Hooks[Documents] = %v", got)
	}
}

// TestViaFirst proves that ViaFirst moves on to the next node if next accepts the error. An error
// at which it stops has the node's name. If every node failed, the error says that none answered.
func TestViaFirst(t *testing.T) {
	down := connect.NewError(connect.CodeUnavailable, "down")
	answers := map[string]error{"a": down, "b": nil, "c": errors.New("refused")}
	call := func(_ context.Context, name string, fn func(*client.Conn) error) error {
		if err := answers[name]; err != nil {
			return err
		}
		return fn(nil)
	}
	next := func(err error) bool { return connect.CodeOf(err) == connect.CodeUnavailable }
	ok := func(*client.Conn) error { return nil }
	ctx := context.Background()
	if got, err := flavor.ViaFirst(ctx, call, []string{"a", "b"}, next, ok); got != "b" || err != nil {
		t.Errorf("a down, b answers: %q, %v", got, err)
	}
	if _, err := flavor.ViaFirst(ctx, call, []string{"c", "b"}, next, ok); err == nil || err.Error() != "c: refused" {
		t.Errorf("c refuses: %v", err)
	}
	if _, err := flavor.ViaFirst(ctx, call, []string{"a"}, next, ok); err == nil || !strings.HasPrefix(err.Error(), "none of a answered: a: ") {
		t.Errorf("a down alone: %v", err)
	}
	if _, err := flavor.ViaFirst(ctx, call, nil, next, ok); err == nil {
		t.Error("no names answers")
	}
}
