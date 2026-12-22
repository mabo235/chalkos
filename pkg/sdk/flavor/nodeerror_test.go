package flavor

import (
	"errors"
	"fmt"
	"testing"

	"connectrpc.com/connect/v2"
)

// TestNamed proves that an error has its node's name once. An error that already has it is printed
// unchanged, even if it was wrapped again. For any other error the name replaces <node> or comes
// first, whatever the text starts with.
func TestNamed(t *testing.T) {
	named := &NodeError{Node: "r1", Err: errors.New("r1 runs config v2 on trial"), Named: true}
	for _, tc := range []struct {
		err  error
		want string
	}{
		{named, "r1 runs config v2 on trial"},
		{&NodeError{Node: "r1", Err: errors.New("x")}, "r1: x"},
		{fmt.Errorf("wrapped: %w", named), "wrapped: r1 runs config v2 on trial"},
		{errors.New("r1: the config is refused: x"), "r1: r1: the config is refused: x"},
		{errors.New("roll back with chalkctl config rollback <node>"), "r1: roll back with chalkctl config rollback r1"},
	} {
		if got := Named("r1", tc.err).Error(); got != tc.want {
			t.Errorf("Named(%q) = %q, want %q", tc.err, got, tc.want)
		}
	}
	// An error about another node gets the name as well.
	if got := Named("r2", Named("r1", errors.New("x"))).Error(); got != "r2: r1: x" {
		t.Errorf("Named for another node = %q", got)
	}
	if Named("r1", nil) != nil {
		t.Error("Named(nil) is not nil")
	}
	// The connect code can still be read.
	if code := connect.CodeOf(Named("r1", connect.NewError(connect.CodeFailedPrecondition, "x"))); code != connect.CodeFailedPrecondition {
		t.Errorf("code = %v, want failed_precondition", code)
	}
}

// TestUnnamed proves that a message that starts with a node's name does not repeat the name from an
// error about the same node.
func TestUnnamed(t *testing.T) {
	inner := Named("cp2", errors.New("its control plane: kube-apiserver is not Ready"))
	got := (&NodeError{Node: "cp2", Err: fmt.Errorf("config v2 was not confirmed within its trial: %w", Unnamed("cp2", inner))}).Error()
	if want := "cp2: config v2 was not confirmed within its trial: its control plane: kube-apiserver is not Ready"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	if other := Named("cp1", errors.New("x")); Unnamed("cp2", other) != other {
		t.Error("Unnamed dropped the name of another node")
	}
}
