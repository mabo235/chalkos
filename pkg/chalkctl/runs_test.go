package chalkctl

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/chalkos-dev/chalkos/pkg/chalkctl/flavor"
	"github.com/chalkos-dev/chalkos/pkg/sdk/engine"
)

// readRun reads the lab's run record from the run directory beside its secrets file.
func (l *upgradeLab) readRun() *engine.Record {
	l.t.Helper()
	rec, err := engine.ReadRecord(filepath.Join(l.ta.dir, "runs"), "lab")
	if err != nil || rec == nil {
		l.t.Fatalf("the record: %+v, %v", rec, err)
	}
	return rec
}

// describe runs chalkctl runs describe with the lab's cluster files.
func (l *upgradeLab) describe(args ...string) error {
	return l.ta.run(context.Background(), append([]string{"runs", "describe", "--file", l.fleetFile}, args...))
}

// A failed upgrade gives the ID of its run, and a rerun gives the ID of the run it replaces. runs
// describe prints the record and its trail, and with -o json prints both as stored.
func TestRunRecordOnTheCommandLine(t *testing.T) {
	l := newUpgradeLab(t, 1)
	img := testUpgradeImage(t, "w-metal", "0.2.0")
	l.refuseActivate = "w1"
	status, stderr := l.execute("upgrade", "--image", img, "--yes", "w1")
	l.ta.app.stderr = l.ta.stderr
	failed := l.readRun()
	secrets := filepath.Join(l.ta.dir, "secrets.json")
	// The resume command repeats the addresses the lab passed.
	line := "chalkctl: run " + failed.ID + " failed at w1: ensure-activated; chalkctl upgrade --resume --file " + l.fleetFile + " --cluster lab --secrets " + secrets + " --address "
	end := " continues it, chalkctl runs describe --cluster lab --secrets " + secrets + " shows its trail\n"
	if status != 1 || !strings.Contains(stderr, line) || !strings.HasSuffix(stderr, end) || !strings.Contains(stderr, "chalkctl: w1: ") {
		t.Fatalf("status %d, stderr:\n%s", status, stderr)
	}
	if failed.State != engine.Failed || failed.Plan[0].Nodes["w1"].State != engine.NodeFailed {
		t.Fatalf("record %+v", failed)
	}
	l.ta.stdout.Reset()
	if err := l.describe(); err != nil {
		t.Fatal(err)
	}
	if out := l.ta.stdout.String(); !strings.Contains(out, "\nw1: ") || strings.Contains(out, "w1: w1: ") {
		t.Errorf("runs describe of the failed run names its node's error so:\n%s", out)
	}
	l.ta.stderr.Reset()
	if err := l.upgrade(img, "w1"); err != nil {
		t.Fatalf("rerun: %v\n%s", err, l.ta.stdout)
	}
	if want := "chalkctl: replacing run " + failed.ID + " (upgrade, failed at w1: ensure-activated)\n"; !strings.Contains(l.ta.stderr.String(), want) {
		t.Errorf("stderr, want %q:\n%s", want, l.ta.stderr)
	}
	rerun := l.readRun()
	l.ta.stdout.Reset()
	if err := l.describe(); err != nil {
		t.Fatal(err)
	}
	out := l.ta.stdout.String()
	for _, want := range []string{
		"run " + rerun.ID + " (upgrade by " + l.ta.app.executor + ", fence " + rerun.Fence.String() + "): succeeded\n",
		"command: chalkctl ",
		"orchestration policy (", "target (no descriptor)",
		"NODE  ROLE    STATE  STEP\nw1    member  Done   -\n",
		"trail:\n",
		"  w1: runs " + shortOf(t, img) + ", found healthy\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("runs describe lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "ensure-activated") {
		t.Errorf("runs describe shows the replaced run's trail:\n%s", out)
	}
	l.ta.stdout.Reset()
	if err := l.describe("--cluster", "lab", "-o", "json"); err != nil {
		t.Fatal(err)
	}
	var got struct {
		Record engine.Record       `json:"record"`
		Trail  []engine.TrailEntry `json:"trail"`
	}
	if err := json.Unmarshal(l.ta.stdout.Bytes(), &got); err != nil || got.Record.ID != rerun.ID || len(got.Record.Policies) == 0 || got.Record.State != engine.Succeeded || len(got.Trail) != got.Record.Trail.Entries || got.Trail[len(got.Trail)-1].Line != got.Record.Trail.Last {
		t.Errorf("runs describe -o json: %+v, %v", got, err)
	}
	if err := l.describe("--cluster", "prod"); err == nil || !strings.Contains(err.Error(), "no run of prod in ") {
		t.Errorf("another cluster: %v", err)
	}
}

// A crash can leave the last line of a run's trail incomplete. runs describe then shows the lines
// before it, with a warning on standard error, or in "warnings" with -o json.
func TestRunsDescribeTornTrail(t *testing.T) {
	l := newUpgradeLab(t, 1)
	img := testUpgradeImage(t, "w-metal", "0.2.0")
	if err := l.upgrade(img, "w1"); err != nil {
		t.Fatal(err)
	}
	rec := l.readRun()
	path := filepath.Join(l.ta.dir, "runs", "lab.trails", rec.ID+".jsonl")
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(`{"time":"2026-12-02T10:41:07Z","li`); err != nil {
		t.Fatal(err)
	}
	f.Close()
	warning := path + " ends in line " + fmt.Sprint(rec.Trail.Entries+1) + ", which a write cut short; the trail leaves it out"
	l.ta.stdout.Reset()
	l.ta.stderr.Reset()
	if err := l.describe(); err != nil {
		t.Fatal(err)
	}
	if out := l.ta.stdout.String(); !strings.Contains(out, "run "+rec.ID+" ") || !strings.HasSuffix(out, "  "+rec.Trail.Last+"\n") {
		t.Errorf("runs describe of the torn trail:\n%s", out)
	}
	if got := l.ta.stderr.String(); got != "chalkctl: warning: the run's trail: "+warning+"\n" {
		t.Errorf("stderr %q", got)
	}
	l.ta.stdout.Reset()
	if err := l.describe("-o", "json"); err != nil {
		t.Fatal(err)
	}
	var got struct {
		Record   engine.Record       `json:"record"`
		Trail    []engine.TrailEntry `json:"trail"`
		Warnings []string            `json:"warnings"`
	}
	if err := json.Unmarshal(l.ta.stdout.Bytes(), &got); err != nil || got.Record.ID != rec.ID || len(got.Trail) != rec.Trail.Entries || !slices.Equal(got.Warnings, []string{warning}) {
		t.Errorf("runs describe -o json: %+v, %v", got, err)
	}
}

// --resume is refused if the cluster has no unfinished run, or if a flag would change the recorded
// inputs. Otherwise it continues the recorded run with a new fence and the same ID.
func TestUpgradeResume(t *testing.T) {
	l := newUpgradeLab(t, 1)
	img := testUpgradeImage(t, "w-metal", "0.2.0")
	path := filepath.Join(l.ta.dir, "runs", "lab.json")
	if err := l.run("upgrade", "--resume"); err == nil || err.Error() != "no run of lab in "+path {
		t.Errorf("without a record: %v", err)
	}
	if err := l.upgrade(img, "w1"); err != nil {
		t.Fatal(err)
	}
	done := l.readRun()
	if err := l.run("upgrade", "--resume"); err == nil || err.Error() != "no unfinished run of lab in "+path+"; the last one, "+done.ID+", succeeded" {
		t.Errorf("after a run that succeeded: %v", err)
	}
	if err := l.run("upgrade", "--resume", "w1"); err == nil || !strings.Contains(err.Error(), "--resume takes no node") {
		t.Errorf("--resume w1: %v", err)
	}
	l.refuseActivate = "w2"
	if err := l.upgrade(img, "w2"); err == nil {
		t.Fatal("the upgrade whose activation is refused passed")
	}
	failed := l.readRun()
	for flag, want := range map[string]string{
		"--image":            "--resume continues " + failed.ID + " with the image it recorded (" + shortOf(t, img) + "); --image goes without it",
		"--max-unavailable":  "--resume continues " + failed.ID + " with the inputs it recorded; --max-unavailable goes without it",
		"--set":              "--resume continues " + failed.ID + " with the inputs it recorded; --set goes without it",
		"--allow-disruption": "--resume continues " + failed.ID + " with the inputs it recorded; --allow-disruption goes without it",
	} {
		args := []string{"upgrade", "--resume", flag}
		if value := map[string]string{"--image": img, "--max-unavailable": "2", "--set": "chalktest.option=true"}[flag]; value != "" {
			args = append(args, value)
		}
		if err := l.run(args...); err == nil || err.Error() != want {
			t.Errorf("--resume %s: %v", flag, err)
		}
	}
	if err := l.run("node", "reboot", "w2", "--resume"); err == nil || !strings.Contains(err.Error(), "the unfinished run "+failed.ID+" of lab is chalkctl upgrade's, which chalkctl node reboot --resume does not continue") {
		t.Errorf("node reboot --resume: %v", err)
	}
	l.ta.stderr.Reset()
	if err := l.run("upgrade", "--resume", "--yes"); err != nil {
		t.Fatalf("--resume: %v\n%s", err, l.ta.stdout)
	}
	if strings.Contains(l.ta.stderr.String(), "replacing run") {
		t.Errorf("a resume replaces its run:\n%s", l.ta.stderr)
	}
	resumed := l.readRun()
	if resumed.ID != failed.ID || resumed.State != engine.Succeeded || len(resumed.Resumes) != 1 || resumed.Resumes[0].Fence != resumed.Fence || resumed.Fence.Generation <= failed.Fence.Generation || !slices.Equal(resumed.Inputs.Nodes, []string{"w2"}) {
		t.Errorf("the resumed record: %+v", resumed)
	}
	if v := l.nodes["w2"].image; v != "0.2.0" {
		t.Errorf("w2 runs %s", v)
	}
}

// config apply --resume refuses a delivery that stopped at its --until, and one that used a flag
// whose value is not in the record. If a node's refusal stopped the delivery, --resume continues it
// with the recorded nodes.
func TestApplyConfigResume(t *testing.T) {
	l := newRolloutLab(t)
	l.rollTo(t, "1.37.2")
	all := []string{"cp1", "cp2", "cp3", "w1"}
	if err := l.applyConfigTo(all, "--until", "deliver"); err != nil {
		t.Fatalf("%v\n%s", err, l.ta.stdout)
	}
	stopped := l.readRun()
	want := "run " + stopped.ID + " stopped at its --until; chalkctl config confirm keeps a trial it left open, and chalkctl config apply without --resume takes the nodes on"
	if err := l.applyConfigTo(all, "--resume"); err == nil || err.Error() != want {
		t.Errorf("--resume of a run stopped at its --until: %v", err)
	}
	if err := l.confirmConfigOf("cp1"); err != nil {
		t.Fatal(err)
	}
	l.refuseConfig = "cp2"
	if err := l.applyConfigTo(all); err == nil {
		t.Fatal("the delivery cp2 refuses passed")
	}
	failed := l.readRun()
	l.takeEvents()
	if err := l.applyConfigTo([]string{"cp1", "cp2"}, "--resume"); err == nil || !strings.Contains(err.Error(), "name the same nodes") {
		t.Errorf("--resume of other nodes: %v", err)
	}
	if err := l.applyConfigTo(all, "--resume", "--until", "confirm"); err == nil || !strings.HasSuffix(err.Error(), "; --until goes without it") {
		t.Errorf("--resume --until: %v", err)
	}
	if err := l.applyConfigTo(all, "--resume"); err != nil {
		t.Fatalf("%v\n%s", err, l.ta.stdout)
	}
	if got := deliveries(l.takeEvents()); slices.ContainsFunc(got, func(e string) bool { return strings.HasPrefix(e, "cp1 config apply") }) || !slices.Contains(got, "w1 config apply staged=false") {
		t.Errorf("events %q\n%s", got, l.ta.stdout)
	}
	if rec := l.readRun(); rec.ID != failed.ID || rec.State != engine.Succeeded || len(rec.Resumes) != 1 {
		t.Errorf("record %+v", rec)
	}

	l.rollTo(t, "1.37.3")
	l.refuseConfig = "cp2"
	err := l.applyConfigTo(all, "--ignore-readiness")
	failed = l.readRun()
	if want := "; it used --ignore-readiness, which --resume does not keep, so " + failed.Inputs.Command + " continues it; chalkctl runs describe --cluster lab "; err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("the delivery cp2 refuses: %v, want %q", err, want)
	}
	if err := l.applyConfigTo(all, "--resume"); err == nil || err.Error() != "run "+failed.ID+" used --ignore-readiness; rerun it without --resume" {
		t.Errorf("--resume of a run that used --ignore-readiness: %v", err)
	}
}

// standing shows the first node in the waves that is neither done nor untouched.
func TestStanding(t *testing.T) {
	rec := &engine.Record{Kind: engine.KindUpgrade, State: engine.Stopped, Plan: []engine.Stage{{
		Waves: [][]string{{"cp1"}, {"w1", "w2"}},
		Nodes: map[string]*engine.NodeRecord{
			"cp1": {State: engine.Done}, "w1": {State: engine.Pending}, "w2": {State: engine.Rebooting, Step: "ensure-booted"},
		},
	}}}
	if got := where(rec); got != "upgrade, stopped at w2: ensure-booted" {
		t.Errorf("where = %q", got)
	}
	rec.State, rec.Reason, rec.Plan[0].Nodes["w2"].State = engine.FencedOut, "lab/44", engine.Done
	if got := where(rec); got != "upgrade, fenced by lab/44" {
		t.Errorf("where = %q", got)
	}
	if got := standing(&engine.Record{State: engine.Running}); got != "running" {
		t.Errorf("standing = %q", got)
	}
}

// node reboot --resume continues the recorded reboot. It refuses a different node and --no-drain.
func TestNodeRebootResume(t *testing.T) {
	l := newUpgradeLab(t, 1)
	l.refuseReboot = "w2"
	if err := l.run("node", "reboot", "w2"); err == nil {
		t.Fatal("the refused reboot passed")
	}
	failed := l.readRun()
	if err := l.run("node", "reboot", "w1", "--resume"); err == nil || !strings.Contains(err.Error(), "which ran chalkctl node reboot w2; name the same nodes") {
		t.Errorf("--resume of w1: %v", err)
	}
	if err := l.run("node", "reboot", "w2", "--resume", "--no-drain"); err == nil || err.Error() != "--resume continues "+failed.ID+" with the inputs it recorded; --no-drain goes without it" {
		t.Errorf("--resume --no-drain: %v", err)
	}
	if err := l.run("node", "reboot", "w2", "--resume"); err != nil {
		t.Fatalf("%v\n%s", err, l.ta.stdout)
	}
	if rec := l.readRun(); rec.ID != failed.ID || rec.State != engine.Succeeded || len(rec.Resumes) != 1 {
		t.Errorf("record %+v", rec)
	}
}

// If the node did not come back healthy in time, node reboot --resume does not reboot it again. It
// waits for the boot and then releases the node.
func TestNodeRebootResumeDoesNotRebootAgain(t *testing.T) {
	l := newUpgradeLab(t, 1)
	l.mu.Lock()
	l.sick["0.1.0"], l.settling = "units failed: broken.service", true
	l.mu.Unlock()
	if err := l.run("node", "reboot", "w2", "--timeout", "1s"); err == nil {
		t.Fatal("the reboot into a boot that is not healthy passed")
	}
	if got := l.takeEvents(); !slices.Equal(got, []string{"w2 hold", "w2 reboot"}) {
		t.Fatalf("events %q", got)
	}
	l.mu.Lock()
	delete(l.sick, "0.1.0")
	l.settling = false
	l.mu.Unlock()
	if err := l.run("node", "reboot", "w2", "--resume", "--timeout", "1m"); err != nil {
		t.Fatalf("%v\n%s", err, l.ta.stdout)
	}
	if got := l.takeEvents(); slices.Contains(got, "w2 reboot") || slices.Contains(got, "w2 hold") || l.held["w2"] {
		t.Errorf("events %q, w2 held: %v", got, l.held["w2"])
	}
	if rec := l.readRun(); rec.State != engine.Succeeded {
		t.Errorf("record %+v", rec)
	}
}

// The resume command repeats the run's cluster files, credentials and run directory, with shell
// quoting where needed. The describe command repeats the secrets file and run directory.
func TestResumeCommand(t *testing.T) {
	f := flavor.NodeFlags{ClusterFlags: flavor.ClusterFlags{File: "lab/chalkos.yaml"}, Secrets: flavor.SecretsFlags{Path: "lab/secrets.age"}, RunsDir: "/srv/chalkos runs"}
	if got, want := resumeCommand("node reboot w2", f), "chalkctl node reboot w2 --resume --file lab/chalkos.yaml --secrets lab/secrets.age --runs-dir '/srv/chalkos runs'"; got != want {
		t.Errorf("resumeCommand = %q, want %q", got, want)
	}
	if got, want := resumeCommand("upgrade", flavor.NodeFlags{Client: "it's.yaml"}), `chalkctl upgrade --resume --client 'it'\''s.yaml'`; got != want {
		t.Errorf("resumeCommand = %q, want %q", got, want)
	}
	// The run's addresses are repeated as given, because the cluster files may not have an address
	// for every node.
	for _, v := range []string{"w2=10.0.0.12", "w3=[fd00::13]:7443"} {
		if err := f.Address.Set(v); err != nil {
			t.Fatal(err)
		}
	}
	if got, want := resumeCommand("upgrade", f), "chalkctl upgrade --resume --file lab/chalkos.yaml --secrets lab/secrets.age --runs-dir '/srv/chalkos runs' --address w2=10.0.0.12 --address 'w3=[fd00::13]:7443'"; got != want {
		t.Errorf("resumeCommand = %q, want %q", got, want)
	}
	if got, want := describeCommand("lab", f), "chalkctl runs describe --cluster lab --secrets lab/secrets.age --runs-dir '/srv/chalkos runs'"; got != want {
		t.Errorf("describeCommand = %q, want %q", got, want)
	}
}

// status without a node shows each node's fencing token and the cluster's unfinished run.
func TestClusterStatusShowsFencesAndAnUnfinishedRun(t *testing.T) {
	ta := newTestApp(t)
	s, _ := installedNode(t, ta, []byte(`{}`))
	addr := ta.startNode(t, s)
	if err := ta.runner(addr)("config", "apply", "n1"); err != nil {
		t.Fatal(err)
	}
	status := func() error {
		ta.stdout.Reset()
		return ta.run(context.Background(), []string{"status", "--file", ta.fleetFile, "--address", "n1=" + addr})
	}
	if err := status(); err != nil {
		t.Fatal(err)
	}
	if out := ta.stdout.String(); !strings.Contains(out, "  FENCE  PROBLEMS\n") || !strings.Contains(out, "  lab/1  ") || strings.Contains(out, "run lab-") {
		t.Errorf("status after a run that succeeded:\n%s", out)
	}
	// The run never ended, as if its process was killed during a delivery.
	dir := filepath.Join(ta.dir, "runs")
	rec, err := engine.ReadRecord(dir, "lab")
	if err != nil || rec == nil {
		t.Fatalf("the record: %+v, %v", rec, err)
	}
	rec.State = engine.Running
	rec.Plan[0].Nodes["n1"].State, rec.Plan[0].Nodes["n1"].Step = engine.Delivering, "ensure-delivered"
	data, err := json.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(dir, "lab.json"), string(data))
	if err := status(); err != nil {
		t.Fatal(err)
	}
	want := "run " + rec.ID + " (" + ta.app.executor + ", fence lab/1): running at n1: ensure-delivered; resume with --resume\n"
	if out := ta.stdout.String(); !strings.HasSuffix(out, want) {
		t.Errorf("status, want it to end with %q:\n%s", want, out)
	}
}

// runs describe shows why a run is paused, and since when.
func TestRunsDescribeOfAPausedRun(t *testing.T) {
	ta := newTestApp(t)
	store, err := engine.OpenFileStore(filepath.Join(ta.dir, "runs"), "lab", "test")
	if err != nil {
		t.Fatal(err)
	}
	since := time.Date(2026, 12, 4, 10, 12, 40, 0, time.UTC)
	rec := &engine.Record{APIVersion: engine.APIVersion, ID: "lab-20261204-3", Cluster: "lab", Kind: engine.KindUpgrade, Executor: "chalkctl/alice@x1#3f9a",
		Fence: engine.RecordFence{Cluster: "lab", Generation: 3}, State: engine.Paused, Reason: engine.PausedDegraded, Degraded: "cp3 is being replaced",
		Health: &engine.HealthObservation{Result: "DENIED", Reason: "acmedb/LAGGING", Message: "cp3: behind", Since: since},
		Plan:   []engine.Stage{{Waves: [][]string{{"cp1"}, {"cp2"}}, Nodes: map[string]*engine.NodeRecord{"cp1": {State: engine.Done}, "cp2": {State: engine.Staged, Step: "ensure-staged"}}}}}
	if _, err := store.Save(context.Background(), rec, ""); err != nil {
		t.Fatal(err)
	}
	store.Close()
	if err := ta.run(context.Background(), []string{"runs", "describe", "--cluster", "lab", "--runs-dir", filepath.Join(ta.dir, "runs")}); err != nil {
		t.Fatal(err)
	}
	out := ta.stdout.String()
	for _, want := range []string{
		"): paused at cp2: ensure-staged\n",
		"started degraded: cp3 is being replaced\n",
		"paused: ClusterDegraded since 2026-12-04T10:12:40Z: DENIED acmedb/LAGGING \"cp3: behind\"\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("runs describe lacks %q:\n%s", want, out)
		}
	}
}

// For a run planned by a plan hook, runs describe lists the stages and the nodes of each stage.
func TestRunsDescribeOfAPlannedRun(t *testing.T) {
	ta := newTestApp(t)
	store, err := engine.OpenFileStore(filepath.Join(ta.dir, "runs"), "lab", "test")
	if err != nil {
		t.Fatal(err)
	}
	rec := &engine.Record{APIVersion: engine.APIVersion, ID: "lab-20261205-4", Cluster: "lab", Kind: engine.KindUpgrade, Executor: "chalkctl/alice@x1#3f9a",
		Fence: engine.RecordFence{Cluster: "lab", Generation: 4}, State: engine.Failed, Plans: 2,
		Plan: []engine.Stage{
			{Stage: "coordinators", Delivery: engine.DeliveryReboot, State: engine.Succeeded, Skipped: "done", Waves: [][]string{}, Nodes: map[string]*engine.NodeRecord{}},
			{Stage: "workers", Delivery: engine.DeliveryReboot, State: engine.Failed, Waves: [][]string{{"w1"}}, Nodes: map[string]*engine.NodeRecord{"w1": {State: engine.NodeFailed, Step: "ensure-booted", Error: "w1: unhealthy"}}},
			{Stage: "rest", Delivery: engine.DeliveryReboot, Waves: [][]string{{"cp1"}}, Nodes: map[string]*engine.NodeRecord{"cp1": {Role: "coordinator", State: engine.Pending}}},
		}}
	if _, err := store.Save(context.Background(), rec, ""); err != nil {
		t.Fatal(err)
	}
	store.Close()
	if err := ta.run(context.Background(), []string{"runs", "describe", "--cluster", "lab", "--runs-dir", filepath.Join(ta.dir, "runs")}); err != nil {
		t.Fatal(err)
	}
	out := ta.stdout.String()
	for _, want := range []string{
		"): failed at w1: ensure-booted\n",
		"planned 2 times\nstage 1 coordinators (reboot): skipped: done\nstage 2 workers (reboot): failed\nstage 3 rest (reboot): pending\n",
		"w1    -            Failed   ensure-booted\ncp1   coordinator  Pending  -\nw1: unhealthy\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("runs describe lacks %q:\n%s", want, out)
		}
	}
}

// If a disruptive gate refuses a run, the error gives the chalkctl flag that allows it. Other
// errors are unchanged.
func TestDisruptiveNamesTheFlag(t *testing.T) {
	refused := fmt.Errorf("plan: %w", &engine.DisruptionError{Reasons: []string{"the database loses its quorum while db-1 reboots"}})
	if got, want := disruptive(refused).Error(), "plan: the database loses its quorum while db-1 reboots; pass --allow-disruption to go ahead"; got != want {
		t.Errorf("disruptive = %q, want %q", got, want)
	}
	other := errors.New("db-1 does not answer")
	if got := disruptive(other); got != other {
		t.Errorf("disruptive(other) = %v", got)
	}
}

// runs describe shows a disruption that the chalkos controller ran. chalkctl node reboot --resume
// does not continue it.
func TestRunsOfADisruption(t *testing.T) {
	ta := newTestApp(t)
	runs := filepath.Join(ta.dir, "runs")
	store, err := engine.OpenFileStore(runs, "default", "test")
	if err != nil {
		t.Fatal(err)
	}
	rec := &engine.Record{APIVersion: engine.APIVersion, ID: "default-20261211-5", Cluster: "default", Kind: engine.KindDisrupt, Executor: "chalkos-controller",
		Fence: engine.RecordFence{Cluster: "default", Generation: 5}, State: engine.Stopped, Reason: "requested",
		Plan: []engine.Stage{{Waves: [][]string{{"n1"}}, Nodes: map[string]*engine.NodeRecord{"n1": {State: engine.HandedOver, Step: "hand-over", Held: true}}}}}
	if _, err := store.Save(context.Background(), rec, ""); err != nil {
		t.Fatal(err)
	}
	store.Close()
	if err := ta.run(context.Background(), []string{"runs", "describe", "--cluster", "default", "--runs-dir", runs}); err != nil {
		t.Fatal(err)
	}
	if want := "run default-20261211-5 (disrupt by chalkos-controller, fence default/5): stopped at n1: hand-over\n"; !strings.HasPrefix(ta.stdout.String(), want) {
		t.Errorf("runs describe, want it to start with %q:\n%s", want, ta.stdout)
	}
	err = ta.run(context.Background(), []string{"node", "reboot", "n1", "--resume", "--runs-dir", runs})
	if want := "the unfinished run default-20261211-5 of default is the chalkos controller's disruption, which chalkctl node reboot --resume does not continue"; err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("node reboot --resume: %v, want %q", err, want)
	}
}
