package engine

import (
	"context"
	"errors"
	"time"

	"github.com/chalkos-dev/chalkos/pkg/client"
	"github.com/chalkos-dev/chalkos/pkg/config"
	"github.com/chalkos-dev/chalkos/pkg/sdk/flavor"
)

// Phase is the point in a node's steps at which a policy's hooks run.
type Phase string

const (
	// BeforeReboot holds a node before it boots the image that a run activated. It has gates, then
	// actions.
	BeforeReboot Phase = "beforeReboot"
	// Ready checks that a rebooted node serves its cluster again. Its gates run on every look of
	// the wait.
	Ready Phase = "ready"
	// AfterReboot releases a node once it is ready. Its completion actions also run after a stop
	// request or another node's failure.
	AfterReboot Phase = "afterReboot"
	// BeforeDelivery holds a coordinator before an ordered delivery changes what it runs.
	BeforeDelivery Phase = "beforeDelivery"
	// Delivered checks that a node serves its cluster with the config on trial. Its gates are
	// retried until the trial's deadline. Its actions run once the config is kept.
	Delivered Phase = "delivered"
)

// Options are a run's flavor options, by flavor and then by name, for example {"acmedb":
// {"allowDowntime": "true"}}. A front end sets them from its flags.
type Options map[string]map[string]string

// PolicyParams are the parameters of a flavor's policy for a run.
type PolicyParams struct {
	// Options are the run's options for this flavor.
	Options map[string]string
	// Timeout limits each of the run's waits for a node and each action, such as a drain.
	Timeout time.Duration
	// GateWait is how long a phase's gates are retried, for example while etcd has no quorum.
	GateWait time.Duration
	// AllowDisruption lets gates pass even if they find that the cluster would lose availability.
	// chalkctl sets it with --allow-disruption.
	AllowDisruption bool
}

// Orchestrated is a flavor with a Policy, which a run uses to hold, check and order its nodes.
// Nodes of a flavor without one have no role, holds or gates, and go in batches by name.
type Orchestrated interface {
	Policy(p PolicyParams) Policy
}

// Policy is a flavor's part in a run. It has the hooks of the phases, the constraints on versions
// in its cluster, and the error for a held member without a coordinator to act through. The
// flavor's flavor.Roles reads the nodes' roles.
type Policy interface {
	Flavor() string
	Phase(p Phase) PhaseSpec
	Constraints() []Constraint
	// NoCoordinator returns the error of a run that must hold the member node through a coordinator
	// when the cluster has none.
	NoCoordinator(node string) error
}

// PhaseSpec describes a phase's hooks. The gates are retried until Timeout and must all pass. The
// actions then run, and each is retried while it returns a poll.Later error. If Timeout is 0,
// PolicyParams.GateWait applies. Rerun runs the gates again after an action ran. OnTimeout is
// OnTimeoutFail, the default if empty, or OnTimeoutPause.
type PhaseSpec struct {
	Gates, Actions []Hook
	Timeout        time.Duration
	Rerun          bool
	OnTimeout      string
}

// These are the values of PhaseSpec.OnTimeout.
const (
	OnTimeoutFail  = "fail"
	OnTimeoutPause = "pause"
)

// Hook is a gate or an action of a phase.
type Hook struct {
	// Name identifies the hook in the record's pinned choices and in the trail, for example
	// "etcd-quorum".
	Name string
	// Step, if set, identifies the hook's step instead of Name. A descriptor's step includes its
	// place in the phase, for example "actions[1]/drain", so that two steps with the same hook each
	// have their own result and pin.
	Step string
	// When selects by role the nodes that the hook runs for. If nil, it runs for every node. Go
	// policies set it.
	When func(flavor.Role) bool
	// Applies, if set, decides instead of When whether the hook runs for the target. For a
	// descriptor's step it evaluates the step's when over the target's facts, config and change.
	Applies func(ctx context.Context, x Exec, target string) (bool, error)
	// Completion marks an action that releases a node. It also runs after a stop request or another
	// node's failure, but never after another executor took over.
	Completion bool
	// Run runs the hook for the target. If a gate returns a poll.Permanent error, it is denied at
	// once. Any other error is retried until the phase's timeout, and a poll.Later error after its
	// delay. An action is retried only on a poll.Later error, until the run's timeout. Any other
	// error ends the run.
	Run func(ctx context.Context, x Exec, target string) error
}

// Constraint is a condition that a flavor's cluster must keep across its nodes, such as
// Kubernetes's version skew. A delivery that changes something it checks goes to the coordinators
// first, one at a time. Each is held and stays on trial until it serves.
type Constraint interface {
	Name() string
	// CheckImages refuses an upgrade if one of its images would violate the constraint, given what
	// the cluster's nodes run. facts are the facts of the image that each node installs, by node
	// name.
	CheckImages(ctx context.Context, x Exec, facts map[string][]byte) error
	// Changes describes how delivering the cluster's config to node changes what the constraint
	// checks, compared with running, the node's current config. An example is "the API server from
	// 1.37.1 to 1.37.2". It returns "" if nothing changes.
	Changes(x Exec, node string, running config.Redacted) (string, error)
	// CheckConfig refuses the delivery of the config to the nodes in named if it would violate the
	// constraint.
	CheckConfig(ctx context.Context, x Exec, named []string) error
	// Summary returns lines that say which nodes run which versions of what the constraint checks.
	// They are printed when a delivery stopped.
	Summary(ctx context.Context, x Exec) []string
}

// Exec gives a policy's hooks and constraints access to the cluster and the run.
type Exec interface {
	// Say prints a line of the run's progress and adds it to the trail.
	Say(format string, args ...any)
	// Call runs fn on a connection to node and adds the node's name to fn's error. If the run may
	// not send anything more, because its lease lapsed or it ended, Call fails without calling fn.
	Call(ctx context.Context, node string, fn func(conn *client.Conn) error) error
	// Via calls fn on a coordinator. It tries the one that the run pinned for this hook first, then
	// prefer if that is a coordinator, then the others. It moves on to the next one if next accepts
	// the error. Before each call it pins the coordinator in the record.
	//
	// If the cluster has no coordinator, Via fails with ErrNoCoordinator. If the run may not send
	// anything more or cannot save its choice, it fails and asks no other coordinator.
	Via(ctx context.Context, prefer string, next func(error) bool, fn func(conn *client.Conn) error) (string, error)
	// Option returns the run's value of the flavor's option, for example "true", or "" if it is not
	// set.
	Option(name string) string
	// Poll returns the time between two looks at what a hook waits for.
	Poll() time.Duration
	// Cluster returns the cluster that the run changes.
	Cluster() flavor.Cluster
	// Each runs fn, one node after the other, on each node of names whose image has the policy's
	// flavor. If names is nil, it covers every node of the cluster. A node that cannot be reached
	// is returned with its error. Once the run has started, a node to which the run may not send
	// anything more, for example after its lease lapsed, is also returned with an error, and fn is
	// not called.
	Each(ctx context.Context, names []string, fn func(ctx context.Context, conn *client.Conn) (any, error)) []NodeResult
}

// NodeResult is what Each read from a node.
type NodeResult struct {
	Node  string
	Value any
	Err   error
}

// ErrNoCoordinator is the error of Exec.Via if the cluster has no coordinator to ask.
var ErrNoCoordinator = errors.New("the cluster has no coordinator to ask; pass --file")
