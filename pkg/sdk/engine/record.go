// Package engine runs rollouts. It plans a change of images or config for a cluster's nodes and
// takes each node through steps that are observed, recorded and fenced. chalkctl runs a rollout to
// completion.
//
// The engine does not depend on any particular flavor. A flavor's Policy decides its nodes' gates,
// actions and constraints, and its flavor.Roles decides their roles.
//
// Every command that changes nodes takes a fencing token with Take, which saves it in a Store's
// record. chalkctl's FileStore holds the cluster's run lock during this time.
package engine

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/chalkos-dev/chalkos/pkg/client"
	"github.com/chalkos-dev/chalkos/pkg/orchestration"
)

// APIVersion is the version of the run record's schema. The schema may change freely until chalkos
// is public.
const APIVersion = "engine.chalkos.dev/v1alpha2"

// mixedAPIVersion is the version of the record of a run over several architectures. Its resume needs
// what the run recorded per architecture. Releases that would drop those fields refuse the version.
const mixedAPIVersion = "engine.chalkos.dev/v1alpha3"

// Kind is what a run does.
type Kind string

const (
	KindUpgrade  Kind = "upgrade"
	KindRollback Kind = "rollback"
	KindReboot   Kind = "reboot"
	KindDeliver  Kind = "deliver"
	// KindDisrupt holds one node, hands it over to whoever interrupts it in place, and releases it
	// once it is back. It is like a reboot that someone else carries out.
	KindDisrupt Kind = "disrupt"
)

// RunState is the state of a run.
type RunState string

const (
	// Running means that the run is in progress, or that its executor stopped without recording
	// why.
	Running RunState = "Running"
	// Stopped means that the run reached its Until or was asked to stop.
	Stopped RunState = "Stopped"
	// Failed means that a node's error ended the run.
	Failed RunState = "Failed"
	// FencedOut means that a newer executor's fence ended the run.
	FencedOut RunState = "Fenced"
	// Succeeded means that the run took every node as far as requested.
	Succeeded RunState = "Succeeded"
	// Paused means that the run waits for its cluster's health at a safe point, or that it stopped
	// there after its --max-pause. --resume continues it.
	Paused RunState = "Paused"
	// RolledBack means that a delivery ended with a trial that was not confirmed and that the node
	// or the run rolled back. Its nodes run their previous config, and there is nothing to resume.
	RolledBack RunState = "RolledBack"
)

// Record is a cluster's run record. It describes the cluster's last run. If there was none, it has
// only the fence that the last command took.
type Record struct {
	APIVersion string `json:"apiVersion"`
	// ID identifies the run, for example "lab-20261202-43". It is empty if the record has only a
	// command's fence.
	ID       string      `json:"id,omitempty"`
	Cluster  string      `json:"cluster"`
	Kind     Kind        `json:"kind,omitempty"`
	Executor string      `json:"executor,omitempty"`
	Fence    RecordFence `json:"fence"`
	State    RunState    `json:"state,omitempty"`
	Started  time.Time   `json:"started,omitzero"`
	Updated  time.Time   `json:"updated,omitzero"`
	Inputs   Inputs      `json:"inputs,omitzero"`
	// Policies records, for each flavor, which orchestration policy the run follows. The empty key
	// stands for an image without a flavor. A resume needs this to check that the policy has not
	// changed.
	Policies map[string]PolicySelection `json:"policies,omitzero"`
	Plan     []Stage                    `json:"plan,omitempty"`
	// Plans counts the calls of the plan hooks of the run's descriptors. If a flavor plans the
	// run's stages, each start and each resume adds one.
	Plans   int      `json:"plans,omitempty"`
	Current []string `json:"current,omitempty"`
	// Settling is the wave after which the run settles. It is set from the first step that changes
	// one of the wave's nodes until the settle has ended. If a run stopped in that settle with the
	// wave's nodes done, a resume settles first.
	Settling []string     `json:"settling,omitempty"`
	Choices  []Choice     `json:"choices,omitempty"`
	Trail    TrailSummary `json:"trail,omitzero"`
	Resumes  []Resumed    `json:"resumes,omitempty"`
	// Reason says why the run is in its state:
	//
	//   - Stopped: "until" if it reached its Until, or "requested" if a stop was requested, for
	//     example with Ctrl-C.
	//   - Fenced: the newer token that a node accepted, for example "lab/44".
	//   - Paused: "ClusterDegraded" or "GateTimeout".
	//   - A disruption whose HandOver handed the node to nobody has ReasonNotHandedOver from then
	//     on, also once it has succeeded.
	Reason string `json:"reason,omitempty"`
	// Open lists what a stopped or failed run left open on its nodes, for example "w2: cordoned".
	Open []string `json:"open,omitempty"`
	// Health is what paused the run. This is the last unhealthy look at its cluster, or the last
	// answer of a gate that pauses on a timeout.
	Health *HealthObservation `json:"health,omitempty"`
	// Degraded is the reason given with --allow-degraded for starting the run on a cluster whose
	// health was not OK.
	Degraded string `json:"degraded,omitempty"`
	// Handover records that control of the cluster's runs moved to or from the chalkos controller.
	// chalkctl refuses to run a cluster that was handed over to a controller.
	Handover *Handover `json:"handover,omitempty"`
}

// mixed reports whether the record has fields per architecture that a resume needs.
func (r *Record) mixed() bool {
	if len(r.Inputs.RollbackImages) > 0 {
		return true
	}
	for _, p := range r.Policies {
		if p.mixed() {
			return true
		}
	}
	return false
}

// MarshalJSON sets the version that the record's fields need. It refuses to write a record that this
// engine could not read back.
func (r Record) MarshalJSON() ([]byte, error) {
	type plain Record
	switch r.APIVersion {
	case "", APIVersion, mixedAPIVersion:
	default:
		return nil, fmt.Errorf("unsupported run record version %q, expected %s", r.APIVersion, APIVersion)
	}
	r.APIVersion = APIVersion
	if r.mixed() {
		r.APIVersion = mixedAPIVersion
	}
	return json.Marshal(plain(r))
}

// UnmarshalJSON refuses records of another version. A writer would otherwise drop their unknown
// fields when it saves a new fence.
func (r *Record) UnmarshalJSON(data []byte) error {
	type plain Record
	var next plain
	if err := json.Unmarshal(data, &next); err != nil {
		return err
	}
	if next.APIVersion != APIVersion && next.APIVersion != mixedAPIVersion {
		return fmt.Errorf("unsupported run record version %q, expected %s", next.APIVersion, APIVersion)
	}
	*r = Record(next)
	return nil
}

// ReasonNotHandedOver is the Reason of a disruption whose HandOver handed the node to nobody.
const ReasonNotHandedOver = "not handed over"

// HealthObservation is an unhealthy look at a cluster's health. It has the answer's result, reason
// and message, and the time since when health has been like this.
type HealthObservation struct {
	Result  string    `json:"result"`
	Reason  string    `json:"reason,omitempty"`
	Message string    `json:"message,omitempty"`
	Since   time.Time `json:"since"`
}

// RecordFence is the token that the cluster's last command took, with the executor that took it.
type RecordFence struct {
	Cluster string `json:"cluster"`
	// Generation is written as decimal text, which keeps all 64 bits. It also stops older writers,
	// which expect a JSON number, from overwriting a newer record.
	Generation uint64 `json:"generation,string"`
	Executor   string `json:"executor,omitempty"`
}

// Handover records that control of a cluster's runs moved between chalkctl and the chalkos
// controller.
type Handover struct {
	// To is the location of the controller that now runs the cluster, for example
	// kubernetes://admin@lab/chalkos. It is empty once the cluster has come back.
	To string `json:"to,omitempty"`
	// From is the location that the cluster came back from. chalkctl cluster export writes it.
	From string    `json:"from,omitempty"`
	At   time.Time `json:"at"`
}

// String returns the token as cluster/generation.
func (f RecordFence) String() string {
	return client.Fence{Cluster: f.Cluster, Generation: f.Generation}.String()
}

// Unfinished reports whether r is a run that did not succeed: running, paused, stopped, failed or
// fenced.
// A delivery whose trial was rolled back is finished: resuming it would only try the config again.
func (r *Record) Unfinished() bool {
	return r != nil && r.ID != "" && r.State != Succeeded && r.State != RolledBack
}

// FailedAtReleasedHold reports whether an upgrade failed at a single pre-reboot
// hold and left no node held, on trial or partway through another step. A caller
// considering a new plan must still check the live nodes and the run's fence.
func (r *Record) FailedAtReleasedHold() bool {
	if r == nil || r.Kind != KindUpgrade || r.State != Failed {
		return false
	}
	found := false
	for _, stage := range r.Plan {
		for _, node := range stage.Nodes {
			if node.Held || (node.Trial != nil && node.State != Done) {
				return false
			}
			switch node.State {
			case Pending, Done:
				continue
			case NodeFailed:
				if found || node.Step != "hold" {
					return false
				}
				found = true
			default:
				return false
			}
		}
	}
	return found
}

// Until is how far a run takes its nodes.
type Until string

const (
	// UntilStage stops once a node's image is staged.
	UntilStage Until = "stage"
	// UntilActivate stops once the image boots next.
	UntilActivate Until = "activate"
	// UntilReboot reboots the node into the image, held by its policy, and waits until it is
	// healthy.
	UntilReboot Until = "reboot"
	// UntilDeliver delivers the config on trial to the first node that does not run it, and leaves
	// the trial open.
	UntilDeliver Until = "deliver"
	// UntilConfirm delivers to every node and confirms each trial.
	UntilConfirm Until = "confirm"
)

// Inputs are what a run was asked to do. --resume continues with the same inputs.
type Inputs struct {
	Command string `json:"command,omitempty"`
	// Nodes are the nodes given to the command, or empty for every node. Image is the image given
	// to it.
	Nodes          []string `json:"nodes,omitempty"`
	Image          string   `json:"image,omitempty"`
	Until          Until    `json:"until,omitempty"`
	MaxUnavailable int      `json:"maxUnavailable,omitempty"`
	Timeout        string   `json:"timeout,omitempty"`
	Try            string   `json:"try,omitempty"`
	Recover        bool     `json:"recover,omitempty"`
	RetryFailed    bool     `json:"retryFailed,omitempty"`
	NoHold         bool     `json:"noHold,omitempty"`
	NoConfirm      bool     `json:"noConfirm,omitempty"`
	Options        Options  `json:"options,omitempty"`
	// Set are the values given for descriptor flags, by flavor.
	Set Options `json:"set,omitempty"`
	// AllowDisruption lets gates pass even if they find that the cluster would lose availability.
	AllowDisruption bool `json:"allowDisruption,omitempty"`
	// AllowDegraded is the reason why the run may start on a cluster whose health is not OK.
	// MaxPause is how long a pause may last before the run stops.
	AllowDegraded string `json:"allowDegraded,omitempty"`
	MaxPause      string `json:"maxPause,omitempty"`
	// Images are the images that an upgrade stages, by name. If a name stands for images of several
	// architectures, the keys are such as "node-metal (arm64)".
	Images map[string]ImageInput `json:"images,omitempty"`
	// Documents are the versions of the config that each node gets, by node.
	Documents      map[string]string `json:"documents,omitempty"`
	ConfigWithheld bool              `json:"configWithheld,omitempty"`
	// RollbackTo is the root hash, in hex, of the image that a rollback boots.
	RollbackTo string `json:"rollbackTo,omitempty"`
	// RollbackImages are the root hashes by architecture, in place of RollbackTo, if the nodes have
	// several architectures.
	RollbackImages map[string]string `json:"rollbackImages,omitempty"`
	// Flags are the front end's flags, such as "--ignore-unit", that were given to the run but
	// whose values are not kept. A resume cannot repeat them.
	Flags []string `json:"flags,omitempty"`
}

// ImageInput is an image that an upgrade stages.
type ImageInput struct {
	Nodes []string `json:"nodes"`
	// To is the root hash of the image's store, in hex. Source is where the front end read the
	// image, such as an image directory or a registry reference.
	To     string `json:"to"`
	Source string `json:"source,omitempty"`
	// Architecture is the architecture the image is built for.
	Architecture string `json:"architecture,omitempty"`
}

// Stage is a stage of a run's plan, with its waves of nodes and the state of each node. A run
// normally has one stage, named after its kind. If a flavor's plan hook returned stages, the run
// has those, followed by the rest stage for the remaining nodes.
//
// A stage from a plan keeps what the hook returned for it. A stage that has not started has no
// state. A stage that was skipped because its done condition held says "done".
type Stage struct {
	Stage    string                 `json:"stage"`
	Delivery string                 `json:"delivery"`
	State    RunState               `json:"state,omitempty"`
	Skipped  string                 `json:"skipped,omitempty"`
	Waves    [][]string             `json:"waves"`
	Nodes    map[string]*NodeRecord `json:"nodes"`
	Select   string                 `json:"select,omitempty"`
	Requires string                 `json:"requires,omitempty"`
	Done     string                 `json:"done,omitempty"`
	Versions map[string]any         `json:"versions,omitempty"`
	// Config and Image are what the stage gives its nodes. Image is "running" or "desired".
	Config *orchestration.StageConfig `json:"config,omitempty"`
	Image  string                     `json:"image,omitempty"`
	// Order is the stage's own order, from which its waves were made. If empty, the descriptor's
	// order was used.
	Order []orchestration.Wave `json:"order,omitempty"`
	// first are the nodes that the stage's order takes one at a time. A delivery holds them and
	// puts their config on trial. It is nil for a stage that is not from a plan.
	first map[string]bool
}

// These are the values of NodeRecord.Delivery.
const (
	DeliveryReboot = "reboot"
	DeliveryLive   = "live"
)

// NodeState is the state of a node in a run.
type NodeState string

const (
	Pending    NodeState = "Pending"
	Staging    NodeState = "Staging"
	Staged     NodeState = "Staged"
	Holding    NodeState = "Holding"
	Activating NodeState = "Activating"
	Rebooting  NodeState = "Rebooting"
	// HandedOver means that a disruption held the node and handed it over. The infrastructure may
	// interrupt it, and the run waits for it to come back.
	HandedOver NodeState = "HandedOver"
	NodeReady  NodeState = "Ready"
	Releasing  NodeState = "Releasing"
	Delivering NodeState = "Delivering"
	Trial      NodeState = "Trial"
	Confirming NodeState = "Confirming"
	Done       NodeState = "Done"
	FellBack   NodeState = "FellBack"
	NodeFailed NodeState = "Failed"
)

// NodeRecord is the state of a node in a run and what the run last sent to it.
type NodeRecord struct {
	// Role is "coordinator", "member" or empty.
	Role string `json:"role,omitempty"`
	// Architecture is what the node reported when the run was planned, or empty if it did not.
	Architecture string `json:"architecture,omitempty"`
	// Delivery is how the node's stage of a plan changes it, set once the stage has started. It is
	// "reboot" for another image, or "live" for config only.
	Delivery string `json:"delivery,omitempty"`
	// Stage is the number of the plan's stage in which the node's steps started. The node keeps it
	// if a resume moves it to the rest stage. The names of its steps have the number from 2 on.
	Stage int       `json:"stage,omitempty"`
	State NodeState `json:"state"`
	// Step is the node's current ensure step, for example "ensure-booted".
	Step string `json:"step,omitempty"`
	// Held is set while the node's policy holds it, from the hold until the release.
	Held bool `json:"held,omitempty"`
	// Holds counts the holds of the node that the run started. The current hold's steps have the
	// count in their names.
	Holds int `json:"holds,omitempty"`
	// Unreleased says that a live delivery of the run still needs its delivered actions. It is set
	// once the beforeDelivery gates passed.
	Unreleased bool `json:"unreleased,omitempty"`
	// Releases counts how often the node's delivered actions ended, with success or not. The names of
	// the delivery phases' steps have the next number from 2 on.
	Releases   int          `json:"releases,omitempty"`
	Dispatched time.Time    `json:"dispatched,omitzero"`
	Expect     *Expect      `json:"expect,omitempty"`
	Trial      *TrialRecord `json:"trial,omitempty"`
	Error      string       `json:"error,omitempty"`
}

// Expect is what the node reports once the side effect that was sent last has taken effect.
type Expect struct {
	RootHash  string `json:"rootHash,omitempty"`
	NotBootID string `json:"notBootId,omitempty"`
	Version   string `json:"version,omitempty"`
	// Certificate is the fingerprint of the node certificate that the run delivered.
	Certificate string `json:"certificate,omitempty"`
}

// TrialRecord is a config that the run delivered on trial.
type TrialRecord struct {
	Version  string    `json:"version"`
	Previous string    `json:"previous"`
	Deadline time.Time `json:"deadline"`
}

// Choice is a node that a hook chose with Exec.Via. It is pinned for the run and its resumes. For a
// write, Sent is set before the call and cleared only if the call is known never to have left.
// While it is set, the node may have run the write, so no other node is asked.
type Choice struct {
	Step string `json:"step"`
	Node string `json:"node"`
	Sent bool   `json:"sent,omitempty"`
}

// TrailSummary is the last line of a run's trail and the number of its lines.
type TrailSummary struct {
	Last    string `json:"last,omitempty"`
	Entries int    `json:"entries,omitempty"`
}

// Resumed records a resume of a run under a new fence.
type Resumed struct {
	// PreviousPolicies is set if a rollback first followed the running image's policy, and the
	// resume then found the same policy in the target's contract, which had become available.
	PreviousPolicies map[string]PolicySelection `json:"previousPolicies,omitempty"`
	At               time.Time                  `json:"at"`
	Fence            RecordFence                `json:"fence"`
	Executor         string                     `json:"executor,omitempty"`
}
