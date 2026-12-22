package engine

import (
	"bytes"
	"cmp"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	nodev1 "github.com/chalkos-dev/chalkos/pkg/api/node/v1"
	"github.com/chalkos-dev/chalkos/pkg/client"
	"github.com/chalkos-dev/chalkos/pkg/sdk/flavor"
	"github.com/chalkos-dev/chalkos/pkg/statusview"
)

// Resume starts the planned run as a resume of the unfinished run Request.Resume. It replaces
// Start. Before it sends anything, it refuses a plan whose images or config differ from those that
// the run recorded.
//
// Resume takes a new fence over every node of the cluster. It keeps the run's ID, start, inputs,
// pinned choices and trail, and records the resume. It then settles what the run sent, so that
// nothing is sent twice:
//
//   - A trial that the node still runs is confirmed once the delivered gates pass.
//   - A trial that the node ended by going back to the previous config is recorded as such, and the
//     node gets its delivery again.
//   - A trial that the run had started to roll back is rolled back. Its failure ends the resume.
//   - A node that took or answered its reboot is waited for and released, without a second hold or
//     reboot.
//
// The ensure steps themselves recognise a blessed boot of the target, and a node that fell back
// from it.
func (e *Engine) Resume(ctx context.Context, planned *Record) (context.Context, Taken, error) {
	old := e.req.Resume
	if old == nil {
		return ctx, Taken{}, errors.New("the request names no run to resume")
	}
	e.decidedInputs(planned)
	if err := samePolicies(old, planned); err != nil {
		return ctx, Taken{}, err
	}
	if err := sameInputs(old, planned); err != nil {
		return ctx, Taken{}, err
	}
	if err := e.allowed(ctx); err != nil {
		return ctx, Taken{}, err
	}
	ctx, taken, err := e.take(ctx, old.Cluster)
	if err != nil {
		return ctx, taken, err
	}
	now := time.Now().UTC()
	rec := planned
	rec.ID, rec.Cluster, rec.Started, rec.Updated = old.ID, taken.Record.Cluster, old.Started, now
	rec.Fence, rec.State = taken.Record.Fence, Running
	timeout := rec.Inputs.Timeout
	rec.Inputs = old.Inputs
	rec.Inputs.Timeout = timeout
	rec.Choices, rec.Trail, rec.Degraded, rec.Settling = old.Choices, old.Trail, old.Degraded, old.Settling
	attempt := Resumed{At: now, Fence: rec.Fence, Executor: e.Executor}
	if !maps.Equal(old.Policies, rec.Policies) {
		attempt.PreviousPolicies = old.Policies
	}
	rec.Resumes = append(slices.Clone(old.Resumes), attempt)
	rec.Plans = old.Plans
	if err := retainHookPlan(rec, old); err != nil {
		return ctx, taken, err
	}
	keepNodes(rec, old)
	e.mu.Lock()
	e.rec, e.version = rec, taken.Version
	e.mu.Unlock()
	if err := e.save(ctx); err != nil {
		return ctx, taken, err
	}
	if err := e.planStages(ctx, old); err != nil {
		return ctx, taken, e.fail(ctx, err)
	}
	if err := e.reconcile(ctx, old); err != nil {
		return ctx, taken, e.fail(ctx, err)
	}
	return ctx, taken, nil
}

// retainHookPlan keeps the old plan and its policies in rec until the plan hook accepts a
// replacement. After a crash or a refused plan, the original plan can then still be resumed.
func retainHookPlan(rec, old *Record) error {
	if !slices.ContainsFunc(old.Plan, func(st Stage) bool { return st.Select != "" }) {
		return nil
	}
	plan, err := clonePlan(old.Plan)
	if err != nil {
		return err
	}
	rec.Plan, rec.Policies = plan, old.Policies
	return nil
}

// sameInputs refuses a resume whose plan differs from the recorded run in one of these ways:
//
//   - It changes a node that the run did not plan. This happens to an upgrade of every node once
//     the cluster files have another one.
//   - It leaves out a node that the run did not finish.
//   - It gives a node another image or config than recorded, or no config where one was recorded.
//   - It rolls back to another image.
//   - It has another setting for disruption or other descriptor flags.
func sameInputs(old, now *Record) error {
	refuse := func(what, is, was string) error {
		return fmt.Errorf("%s %s now, and run %s recorded %s; rerun without --resume to plan afresh", what, is, old.ID, was)
	}
	if len(old.Plan) > 0 && len(now.Plan) > 0 {
		was, is := planNodes(old), planNodes(now)
		for _, name := range slices.Sorted(maps.Keys(is)) {
			if was[name] == nil {
				return fmt.Errorf("the run now changes %s, which run %s did not plan; rerun without --resume to plan afresh", name, old.ID)
			}
		}
		for _, name := range slices.Sorted(maps.Keys(was)) {
			if is[name] == nil && !untouched(was[name]) {
				return fmt.Errorf("the run now leaves out %s, which run %s did not finish; rerun without --resume to plan afresh", name, old.ID)
			}
		}
	}
	was, is := imagesByNode(old.Inputs), imagesByNode(now.Inputs)
	for _, name := range slices.Sorted(maps.Keys(is)) {
		if w, ok := was[name]; ok && w.root != is[name].root {
			return refuse(name+" gets", is[name].name, w.name)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(old.Inputs.Documents)) {
		w := old.Inputs.Documents[name]
		switch n, ok := now.Inputs.Documents[name]; {
		case ok && n != w:
			return refuse(name+" gets", "config "+n, "config "+w)
		case !ok && resumedNode(now, name) != nil:
			return refuse(name+" gets", "no config", "config "+w)
		}
	}
	if w, n := old.Inputs, now.Inputs; (w.RollbackTo != "" || len(w.RollbackImages) > 0) && !sameRollback(w, n) {
		return refuse("the nodes roll back to", rollbackRoots(n), rollbackRoots(w))
	}
	if w, n := old.Inputs.AllowDisruption, now.Inputs.AllowDisruption; w != n {
		return refuse("disruption is", allowed(n), allowed(w))
	}
	if !maps.EqualFunc(old.Inputs.Set, now.Inputs.Set, maps.Equal) {
		return refuse("the flags set are", setFlags(now.Inputs.Set), setFlags(old.Inputs.Set))
	}
	return nil
}

// rollbackRoots formats the root hashes a rollback boots, for the errors of sameInputs.
func rollbackRoots(in Inputs) string {
	if len(in.RollbackImages) == 0 {
		return short(in.RollbackTo)
	}
	roots := map[string]string{}
	for a, root := range in.RollbackImages {
		roots[a] = short(root)
	}
	return strings.ReplaceAll(joinPairs(roots), ",", ", ")
}

// setFlags formats the --set values for the errors of sameInputs.
func setFlags(set Options) string {
	var parts []string
	for _, fl := range slices.Sorted(maps.Keys(set)) {
		for _, name := range slices.Sorted(maps.Keys(set[fl])) {
			parts = append(parts, fl+"."+name+"="+set[fl][name])
		}
	}
	if len(parts) == 0 {
		return "none"
	}
	return strings.Join(parts, ", ")
}

// allowed formats whether a run allows disruption, for the errors of sameInputs.
func allowed(disruption bool) string {
	if disruption {
		return "allowed"
	}
	return "not allowed"
}

// untouched reports whether the run finished the node or sent it nothing. A resume may then leave
// it out.
func untouched(nr *NodeRecord) bool {
	switch nr.State {
	case Done, FellBack:
		return true
	case Pending:
		return nr.Step == "" && nr.Expect == nil && !nr.Held
	}
	return false
}

// nodeImage is the image that a node gets, with its root hash and its name for messages.
type nodeImage struct{ root, name string }

// imagesByNode returns the image that each node of in gets. The name includes the short root hash,
// for example "k8s-metal c3e8d1a0b2f4".
func imagesByNode(in Inputs) map[string]nodeImage {
	by := map[string]nodeImage{}
	for name, img := range in.Images {
		if !strings.Contains(name, short(img.To)) {
			name += " " + short(img.To)
		}
		for _, node := range img.Nodes {
			by[node] = nodeImage{root: img.To, name: name}
		}
	}
	return by
}

// short returns the first 12 digits of a root hash in hex, as used in messages.
func short(root string) string { return root[:min(len(root), 12)] }

// CheckTrial rejects an open trial unless Resume can settle it from this
// run's record. A nil record starts a new run and accepts no open trial.
func (rec *Record) CheckTrial(name string, st *nodev1.StatusResponse) error {
	if tr, _ := TrialHold(st); tr != nil && rec.Unfinished() {
		if nr := trialNode(rec, name, tr); nr != nil && nr.State != Done {
			return nil
		}
	}
	return TrialOpen(name, st)
}

// Node returns the record Resume would use for name, or nil if absent.
// In a staged rollout a later stage may not have started yet.
func (rec *Record) Node(name string) *NodeRecord {
	if rec == nil {
		return nil
	}
	return resumedNode(rec, name)
}

// resumedNode returns the node's record in rec's plan as chosen by planNodes, or nil if there is
// none.
func resumedNode(rec *Record, name string) *NodeRecord {
	return planNodes(rec)[name]
}

// planNodes returns the records of the nodes in rec's plan, by name. If several stages have the
// node, the record comes from the last one that started, or else from the first one.
func planNodes(rec *Record) map[string]*NodeRecord {
	out := map[string]*NodeRecord{}
	for _, st := range rec.Plan {
		for name, nr := range st.Nodes {
			if out[name] == nil || st.State != "" {
				out[name] = nr
			}
		}
	}
	return out
}

// keepNodes copies each node's state from old, the resumed run, into rec's plan. Only the role
// comes from rec. The state stays until reconcile settles it, so that the next resume has what it
// needs if this one fails before that. For a stage that old's plan also has, the node's state and
// the stage's state come from that stage. Otherwise planNodes chooses the node's record.
func keepNodes(rec, old *Record) {
	for i := range rec.Plan {
		st := &rec.Plan[i]
		same := i < len(old.Plan) && old.Plan[i].Stage == st.Stage
		// A stage that ran keeps its state. A stage that was skipped because it was done is checked
		// again, so that the nodes it moved to the rest stage go there again.
		if same && old.Plan[i].State == Succeeded && old.Plan[i].Skipped == "" {
			st.State = Succeeded
		}
		for name, nr := range st.Nodes {
			was := resumedNode(old, name)
			if same {
				was = old.Plan[i].Nodes[name]
			}
			if was != nil {
				kept := *was
				kept.Role = nr.Role
				// A released hold has no work to resume. A failure before
				// the next hold must not be attributed to the old one.
				if kept.Step == "hold" && !kept.Held {
					kept.Step = ""
				}
				kept.Architecture = cmp.Or(was.Architecture, nr.Architecture)
				st.Nodes[name] = &kept
			}
		}
	}
}

// runTrial returns the version of the config that the run delivered to the node on trial, or "" if
// there is none. It comes from the recorded trial, or from a delivery that was sent but whose
// answer was not recorded.
func runTrial(nr *NodeRecord) string {
	switch {
	case nr.Trial != nil:
		return nr.Trial.Version
	case nr.Step == "ensure-delivered" && nr.Expect != nil:
		return nr.Expect.Version
	}
	return ""
}

// rebootSent reports whether the run dispatched the node's reboot and so may have sent it. Either
// the record has the boot ID from before the reboot, which shows whether the node took it. Or its
// step says that the node answered, which also works for a node without a boot ID.
func rebootSent(nr *NodeRecord) bool {
	return nr.Expect != nil && (nr.Expect.NotBootID != "" || nr.Step == "ensure-booted") && nr.State != Done && nr.State != FellBack
}

// reconcile settles what the resumed run old left on its nodes, namely the open trials and the
// reboots it sent. The resume then does not send them again.
func (e *Engine) reconcile(ctx context.Context, old *Record) error {
	nodes := planNodes(old)
	for _, name := range slices.Sorted(maps.Keys(nodes)) {
		nr := nodes[name]
		trial, reboot := runTrial(nr) != "" && nr.State != Done, rebootSent(nr) && e.nodes[name] != nil
		if !trial && !reboot {
			continue
		}
		var st *nodev1.StatusResponse
		if err := e.call(ctx, name, flavor.Fetch(&st, func(conn *client.Conn) (*nodev1.StatusResponse, error) {
			return conn.Status(ctx, &nodev1.StatusRequest{})
		})); err != nil {
			return err
		}
		var err error
		if trial {
			err = e.settleTrial(ctx, name, nr, st)
		} else {
			err = e.resumeReboot(name, nr, st)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// settleTrial settles the trial in the node's record nr, given the node's status st. An open trial
// is confirmed once the delivered gates pass. If the node went back to its previous config, this is
// recorded and the node gets its delivery again.
func (e *Engine) settleTrial(ctx context.Context, name string, nr *NodeRecord, st *nodev1.StatusResponse) error {
	if nr.Step == "rollback-trial" && nr.Trial != nil {
		return e.finishRollback(ctx, name, nr, st)
	}
	version := runTrial(nr)
	tr := st.GetTrial()
	open := tr != nil && tr.Version == version
	if open && nr.Trial == nil {
		e.say("%s: runs config %s on trial, which the run delivered before it was resumed", name, version)
	}
	state := Done
	switch {
	case open:
		// Record the trial before confirming it, because the confirmation records its own step. A
		// resume after a failed confirmation then still finds the trial.
		deadline := tr.GetDeadline().AsTime()
		e.mu.Lock()
		if r := e.nodeRecord(name); r != nil {
			r.Trial = &TrialRecord{Version: tr.Version, Previous: tr.PreviousVersion, Deadline: deadline.UTC()}
		}
		e.mu.Unlock()
		if err := e.save(ctx); err != nil {
			return err
		}
		if err := e.ConfirmTrial(ctx, name, tr.Version, tr.PreviousVersion, deadline, !time.Now().Before(deadline)); err != nil {
			return err
		}
	case nr.Trial == nil:
		// The node did not take the delivery or has ended its trial, so deliver again.
		state = Pending
	case tr == nil && st.GetConfigVersion() == nr.Trial.Previous:
		e.say("%s: config %s was rolled back by the node before the run confirmed it", name, version)
		state = Pending
	}
	// A second interruption can occur between reconciliation and the wave.
	// Retain the obligation to run any actions after the delivered gates.
	step := ""
	if n := e.nodes[name]; n != nil && n.policy != nil && st.GetConfigVersion() == version && len(n.policy.Phase(Delivered).Actions) > 0 {
		state, step = Releasing, finishDelivery
	}
	e.mu.Lock()
	if r := e.nodeRecord(name); r != nil {
		r.State, r.Step = state, step
		if state == Pending || state == Releasing {
			r.Trial, r.Expect = nil, nil
		}
	}
	e.mu.Unlock()
	return e.save(ctx)
}

// finishRollback finishes the rollback of a trial that the resumed run had started, according to
// the node's record nr. It does not confirm the trial. If the node's status st shows the trial as
// still open, it is rolled back to the recorded previous config. If the node already runs that
// config, the rollback is recorded. The run ends with the trial's failure in both cases.
func (e *Engine) finishRollback(ctx context.Context, name string, nr *NodeRecord, st *nodev1.StatusResponse) error {
	version, previous := nr.Trial.Version, nr.Trial.Previous
	if nr.Expect != nil && nr.Expect.Version != "" {
		previous = nr.Expect.Version
	}
	err := error(&flavor.NodeError{Node: name, Err: fmt.Errorf("config %s was not confirmed within its trial; the run was rolling it back when it stopped", version)})
	switch tr := st.GetTrial(); {
	case tr != nil && tr.Version == version:
		err = e.rollbackTrial(ctx, name, version, previous, tr.GetDeadline().AsTime(), err)
	case st.GetConfigVersion() == previous:
		e.say("%s runs config %s again: config %s was rolled back", name, previous, version)
		err = &TrialRolledBackError{Err: err}
	}
	e.markFailed(ctx, e.runNode(name), err)
	return err
}

// resumeReboot makes the resume wait for the reboot in the node's record nr and not send it again.
// This applies if the node took the reboot, which its status st shows by a new boot ID, or if the
// run recorded the node's answer. A node that the run held stays held, and is released once the
// boot is found healthy.
func (e *Engine) resumeReboot(name string, nr *NodeRecord, st *nodev1.StatusResponse) error {
	id := st.GetBoot().GetBootId()
	if nr.Step != "ensure-booted" && (id == "" || id == nr.Expect.NotBootID) {
		return nil
	}
	root, err := hex.DecodeString(nr.Expect.RootHash)
	if err != nil {
		return fmt.Errorf("%s: the run recorded the image of its reboot as %q: %w", name, nr.Expect.RootHash, err)
	}
	n := e.nodes[name]
	image := statusview.BootImageName(&nodev1.BootImage{RootHash: root})
	if e.req.Kind == KindReboot {
		if running := st.GetBoot().GetRunning(); bytes.Equal(running.GetRootHash(), root) {
			image = statusview.BootImageName(running)
		}
	} else {
		image, _ = e.target(n)
	}
	n.rebooted = &bootTarget{image: image, root: root, before: nr.Expect.NotBootID, same: e.req.Kind == KindReboot}
	n.held = nr.Held
	return nil
}

// clonePlan returns a deep copy of plan.
func clonePlan(plan []Stage) ([]Stage, error) {
	data, err := json.Marshal(plan)
	if err != nil {
		return nil, err
	}
	var out []Stage
	return out, json.Unmarshal(data, &out)
}
