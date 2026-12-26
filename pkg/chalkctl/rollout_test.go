package chalkctl

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect/v2"

	nodev1 "github.com/chalkos-dev/chalkos/pkg/api/node/v1"
	"github.com/chalkos-dev/chalkos/pkg/clustersecrets/secretstest"
	"github.com/chalkos-dev/chalkos/pkg/config"
	imagecontract "github.com/chalkos-dev/chalkos/pkg/contract"
	"github.com/chalkos-dev/chalkos/pkg/materials"
	"github.com/chalkos-dev/chalkos/pkg/sdk/engine"
)

// refusedConfig returns the error the node refuses its next delivery with, as set by the lab's
// refuseConfig.
func (l *upgradeLab) refusedConfig(name string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.refuseConfig == name {
		l.refuseConfig = ""
		return connect.NewError(connect.CodeInvalidArgument, "the config is refused")
	}
	return nil
}

func (n *upgradeFake) ConfirmConfig(ctx context.Context, req *nodev1.ConfirmConfigRequest) (*nodev1.ConfirmConfigResponse, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.trial == nil || n.trial.Version != req.Version {
		return nil, connect.NewError(connect.CodeFailedPrecondition, "no such trial")
	}
	n.trial = nil
	n.lab.record("%s confirm", n.name)
	return &nodev1.ConfirmConfigResponse{}, nil
}

func (n *upgradeFake) RollbackConfig(ctx context.Context, req *nodev1.RollbackConfigRequest) (*nodev1.RollbackConfigResponse, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.trial == nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, "no trial")
	}
	n.config, n.trial = n.trialPrevious, nil
	n.lab.record("%s rollback", n.name)
	return &nodev1.RollbackConfigResponse{}, nil
}

// rollTo writes the release into the Endpoint release of the lab's cluster file.
func (l *upgradeLab) rollTo(t *testing.T, release string) {
	t.Helper()
	path := filepath.Join(filepath.Dir(l.fleetFile), "cluster.yaml")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	text := releaseHost.ReplaceAllString(string(data), "release-"+strings.ReplaceAll(release, ".", "-")+".test")
	writeFile(t, path, text)
}

// releaseHost matches the host of the Endpoint release in a config's text.
var releaseHost = regexp.MustCompile(`release-[0-9]+-[0-9]+-[0-9]+\.test`)

// useRelease writes the release into the Endpoint release of the lab's cluster file. It also makes
// the lab's flavored nodes run a config made from only that file.
func (l *upgradeLab) useRelease(t *testing.T, release string) {
	t.Helper()
	writeFile(t, filepath.Join(l.ta.dir, "cluster.yaml"), testClusterYAML+"---\n"+releaseYAML(release))
	l.runRelease(release)
}

// release returns the release in the Endpoint release of the node's running config, or "" if there
// is none.
func (n *upgradeFake) release() string {
	n.mu.Lock()
	defer n.mu.Unlock()
	docs, _ := config.Parse(strings.NewReader(n.config))
	return releaseIn(docs)
}

// newRolloutLab returns a lab of three coordinators and w1. Its cluster files have an image
// directory for each image name, which config apply checks the config against. The Endpoint release
// is 1.37.1, and the flavored nodes run a config made from only the lab's cluster file.
func newRolloutLab(t *testing.T) *upgradeLab {
	t.Helper()
	l := newUpgradeLabOf(t, 3, []string{"w1"}, "cp-metal", "w-metal")
	images := map[string]string{}
	for _, v := range []string{"cp-metal", "w-metal", "plain-metal"} {
		images[v] = testUpgradeImage(t, v, "0.1.0")
	}
	l.useFleet(t, images)
	l.useRelease(t, "1.37.1")
	return l
}

// runRelease makes the given nodes run a config with the release, made from only the lab's cluster
// file. Without names it does so for every flavored node of the lab.
func (l *upgradeLab) runRelease(release string, names ...string) {
	if len(names) == 0 {
		for name, n := range l.nodes {
			if n.flavor != "" {
				names = append(names, name)
			}
		}
	}
	text := testClusterYAML + "---\n" + releaseYAML(release)
	for _, name := range names {
		n := l.nodes[name]
		n.mu.Lock()
		n.config = text
		n.mu.Unlock()
	}
}

// applyConfigTo runs config apply on the nodes with the lab's cluster files and every node's
// address.
func (l *upgradeLab) applyConfigTo(names []string, args ...string) error {
	l.ta.stdout.Reset()
	l.ta.stderr.Reset()
	args = append(append([]string{"config", "apply"}, names...), args...)
	return l.run(args...)
}

// confirmConfigOf runs config confirm on the node with the lab's cluster files and every node's
// address.
func (l *upgradeLab) confirmConfigOf(name string) error {
	l.ta.stdout.Reset()
	l.ta.stderr.Reset()
	return l.run("config", "confirm", name)
}

// deliveries returns only the events of deliveries, confirmations and rollbacks.
func deliveries(events []string) []string {
	var got []string
	for _, e := range events {
		switch {
		case strings.Contains(e, "config apply"), strings.HasSuffix(e, " confirm"), strings.HasSuffix(e, " rollback"):
			got = append(got, e)
		}
	}
	return got
}

// A config that keeps the release goes to the nodes in the given order, without trials. A second
// run skips the nodes that already run it.
func TestApplyConfigToSeveralNodes(t *testing.T) {
	l := newRolloutLab(t)
	if err := l.applyConfigTo([]string{"w1", "cp1"}); err != nil {
		t.Fatalf("%v\n%s", err, l.ta.stdout)
	}
	if got, want := deliveries(l.takeEvents()), []string{"w1 config apply staged=false", "cp1 config apply staged=false"}; !slices.Equal(got, want) {
		t.Errorf("events %q, want %q\n%s", got, want, l.ta.stdout)
	}
	if err := l.applyConfigTo([]string{"w1", "cp1"}); err != nil {
		t.Fatalf("%v\n%s", err, l.ta.stdout)
	}
	if got := deliveries(l.takeEvents()); len(got) != 0 {
		t.Errorf("a run again: events %q", got)
	}
	for _, name := range []string{"w1", "cp1"} {
		if want := name + " runs config " + versionOf(l.fleetConfig(name)) + " already\n"; !strings.Contains(l.ta.stdout.String(), want) {
			t.Errorf("stdout lacks %q:\n%s", want, l.ta.stdout)
		}
	}
}

// An unknown node stops config apply before it reads any node.
func TestApplyConfigRefusesAnUnknownNode(t *testing.T) {
	l := newRolloutLab(t)
	l.unreachable = map[string]int{"w1": 1}
	err := l.applyConfigTo([]string{"w1", "bogus"})
	if err == nil || !strings.Contains(err.Error(), "has no node bogus") {
		t.Fatalf("err = %v\n%s", err, l.ta.stdout)
	}
	if l.unreachable["w1"] != 1 || len(l.takeEvents()) != 0 {
		t.Errorf("w1 was called\n%s", l.ta.stdout)
	}
}

// A config that keeps the release does not query any node's flavor. It therefore reaches nodes
// whose flavor does not answer, which allows a delivery that repairs them.
func TestApplyConfigWithoutAVersionChangeAsksNoFlavor(t *testing.T) {
	l := newRolloutLab(t)
	l.flavorFails = map[string]bool{"cp1": true, "cp2": true, "w1": true}
	if err := l.applyConfigTo([]string{"cp1"}); err != nil {
		t.Fatalf("one node: %v\n%s", err, l.ta.stdout)
	}
	if err := l.applyConfigTo([]string{"w1", "cp2"}); err != nil {
		t.Fatalf("several nodes: %v\n%s", err, l.ta.stdout)
	}
	want := []string{"cp1 config apply staged=false", "w1 config apply staged=false", "cp2 config apply staged=false"}
	if got := deliveries(l.takeEvents()); !slices.Equal(got, want) {
		t.Errorf("events %q, want %q", got, want)
	}
}

// A config that changes the release goes to the coordinators first, one at a time. Each gets it on
// trial, and the trial is confirmed once the flavor finds the node ready. The other nodes follow
// without a trial.
func TestApplyConfigRollsOutARelease(t *testing.T) {
	l := newRolloutLab(t)
	l.rollTo(t, "1.37.2")
	if err := l.applyConfigTo([]string{"w1", "cp2", "cp1", "cp3"}); err != nil {
		t.Fatalf("%v\n%s", err, l.ta.stdout)
	}
	want := []string{
		"cp1 config apply staged=false", "cp1 confirm",
		"cp2 config apply staged=false", "cp2 confirm",
		"cp3 config apply staged=false", "cp3 confirm",
		"w1 config apply staged=false",
	}
	if got := deliveries(l.takeEvents()); !slices.Equal(got, want) {
		t.Errorf("events %q, want %q\n%s", got, want, l.ta.stdout)
	}
	out := l.ta.stdout.String()
	if kept, next := strings.Index(out, "cp1 keeps config "), strings.Index(out, "cp2: delivering config "); kept < 0 || next < 0 || kept > next {
		t.Errorf("cp2 got the config before cp1 kept it:\n%s", out)
	}
	if !strings.Contains(out, "cp1: waiting for chalktest to serve with the config\n") {
		t.Errorf("stdout = %s", out)
	}
	for name, n := range l.nodes {
		if name != "n1" && n.release() != "1.37.2" {
			t.Errorf("%s runs the release %s", name, n.release())
		}
	}
}

// The run stops at the first coordinator that its flavor does not find ready. That node's config is
// rolled back and the nodes after it get nothing. chalkctl prints which node runs which release. A
// second run continues with that coordinator.
func TestApplyConfigRolloutStopsAndContinues(t *testing.T) {
	defer func(m time.Duration) { minTrial = m }(minTrial)
	minTrial = 0
	l := newRolloutLab(t)
	l.rollTo(t, "1.37.2")
	l.notReady = map[string]bool{"cp2": true}
	// Each node gets its own trial. It must be long enough for cp1 to pass on a busy machine.
	err := l.applyConfigTo([]string{"cp1", "cp2", "cp3", "w1"}, "--try", "2s")
	if err == nil || !strings.HasPrefix(err.Error(), "cp2: config ") || !strings.Contains(err.Error(), " was not confirmed within its trial: it is not ready") {
		t.Fatalf("err = %v\n%s", err, l.ta.stdout)
	}
	want := []string{"cp1 config apply staged=false", "cp1 confirm", "cp2 config apply staged=false", "cp2 rollback"}
	if got := deliveries(l.takeEvents()); !slices.Equal(got, want) {
		t.Errorf("events %q, want %q", got, want)
	}
	out := l.ta.stdout.String()
	for _, line := range []string{"release 1.37.1: cp2, cp3, w1\n", "release 1.37.2: cp1\n", "cp2 runs config "} {
		if !strings.Contains(out, line) {
			t.Errorf("stdout lacks %q:\n%s", line, out)
		}
	}
	l.notReady = nil
	if err := l.applyConfigTo([]string{"cp1", "cp2", "cp3", "w1"}); err != nil {
		t.Fatalf("%v\n%s", err, l.ta.stdout)
	}
	if !strings.Contains(l.ta.stdout.String(), "cp1 runs config ") {
		t.Errorf("stdout = %q", l.ta.stdout)
	}
	if got := deliveries(l.takeEvents()); slices.ContainsFunc(got, func(e string) bool { return strings.HasPrefix(e, "cp1 ") }) {
		t.Errorf("the run again delivered to cp1 again: %q", got)
	}
}

// If a node refuses its config, the run stops with that refusal and the nodes after it get nothing.
func TestApplyConfigRolloutStopsAtARefusal(t *testing.T) {
	l := newRolloutLab(t)
	l.rollTo(t, "1.37.2")
	l.refuseConfig = "cp2"
	err := l.applyConfigTo([]string{"cp1", "cp2", "cp3", "w1"})
	if err == nil || !strings.Contains(err.Error(), "the config is refused") {
		t.Fatalf("err = %v\n%s", err, l.ta.stdout)
	}
	for _, e := range deliveries(l.takeEvents()) {
		if strings.HasPrefix(e, "cp3 ") || strings.HasPrefix(e, "w1 ") {
			t.Errorf("the run went on: %s", e)
		}
	}
	if out := l.ta.stdout.String(); !strings.Contains(out, "release 1.37.2: cp1\n") || !strings.Contains(out, "release 1.37.1: cp2, cp3, w1\n") {
		t.Errorf("stdout = %s", out)
	}
}

// --until deliver leaves the first trial open, and config confirm confirms it. Running the same
// command again continues with the next node.
func TestApplyConfigUntilDeliver(t *testing.T) {
	l := newRolloutLab(t)
	l.rollTo(t, "1.37.2")
	all := []string{"cp1", "cp2", "cp3", "w1"}
	if err := l.applyConfigTo(all, "--until", "deliver"); err != nil {
		t.Fatalf("%v\n%s", err, l.ta.stdout)
	}
	if got, want := deliveries(l.takeEvents()), []string{"cp1 config apply staged=false"}; !slices.Equal(got, want) {
		t.Errorf("events %q, want %q", got, want)
	}
	if !strings.Contains(l.ta.stdout.String(), engine.EndTrialHint("cp1")) {
		t.Errorf("stdout = %s", l.ta.stdout)
	}
	if err := l.applyConfigTo(all, "--until", "deliver"); err == nil || !strings.Contains(err.Error(), "cp1 runs config ") || !strings.Contains(err.Error(), " on trial until ") {
		t.Errorf("a run during the trial: %v", err)
	}
	if err := l.confirmConfigOf("cp1"); err != nil {
		t.Fatalf("%v\n%s", err, l.ta.stdout)
	}
	if got := deliveries(l.takeEvents()); !slices.Equal(got, []string{"cp1 confirm"}) {
		t.Errorf("events %q", got)
	}
	if err := l.applyConfigTo(all, "--until", "deliver"); err != nil {
		t.Fatalf("%v\n%s", err, l.ta.stdout)
	}
	if got, want := deliveries(l.takeEvents()), []string{"cp2 config apply staged=false"}; !slices.Equal(got, want) {
		t.Errorf("events %q, want %q", got, want)
	}
	if !strings.Contains(l.ta.stdout.String(), "cp1 runs config ") {
		t.Errorf("stdout = %s", l.ta.stdout)
	}
}

// config confirm waits for the node's flavor before it confirms. If the flavor does not find the
// node serving with the config, the trial is rolled back at once.
func TestApplyConfigConfirmWaitsForTheFlavors(t *testing.T) {
	defer func(m time.Duration) { minTrial = m }(minTrial)
	minTrial = 0
	l := newRolloutLab(t)
	l.notReady = map[string]bool{"cp1": true}
	if err := l.applyConfigTo([]string{"cp1"}, "--try", "2s", "--no-confirm"); err != nil {
		t.Fatalf("%v\n%s", err, l.ta.stdout)
	}
	err := l.confirmConfigOf("cp1")
	if err == nil || !strings.HasPrefix(err.Error(), "cp1: config ") || !strings.Contains(err.Error(), " was not confirmed within its trial: it is not ready") {
		t.Fatalf("err = %v\n%s", err, l.ta.stdout)
	}
	if got, want := deliveries(l.takeEvents()), []string{"cp1 config apply staged=false", "cp1 rollback"}; !slices.Equal(got, want) {
		t.Errorf("events %q, want %q", got, want)
	}
}

// A node may not answer for a while after the delivery, for example when the config restarts its
// network. The trial is confirmed if the node answers again before the trial ends.
func TestApplyConfigTrialWaitsForTheNodeToAnswer(t *testing.T) {
	defer func(m time.Duration) { minTrial = m }(minTrial)
	minTrial = 0
	l := newRolloutLab(t)
	l.dropAfterDelivery = map[string]int{"w1": 3}
	if err := l.applyConfigTo([]string{"w1"}, "--try", "5s"); err != nil {
		t.Fatalf("%v\n%s", err, l.ta.stdout)
	}
	if got, want := deliveries(l.takeEvents()), []string{"w1 config apply staged=false", "w1 confirm"}; !slices.Equal(got, want) {
		t.Errorf("events %q, want %q\n%s", got, want, l.ta.stdout)
	}
}

// If a flavor's check does not answer, the trial is rolled back at its deadline. The check hangs
// until that deadline ends it, so config apply can only return through the deadline. If it waited
// longer, the test would hang until go test's own timeout, which reports the test by name.
func TestApplyConfigTrialEndsAtAFlavorThatDoesNotAnswer(t *testing.T) {
	defer func(m time.Duration) { minTrial = m }(minTrial)
	minTrial = 0
	l := newRolloutLab(t)
	l.hangAfterDelivery = "w1"
	if err := l.applyConfigTo([]string{"w1"}, "--try", "1s"); err == nil || !strings.Contains(err.Error(), "was not confirmed within its trial") {
		t.Errorf("err = %v", err)
	}
	if got, want := deliveries(l.takeEvents()), []string{"w1 config apply staged=false", "w1 rollback"}; !slices.Equal(got, want) {
		t.Errorf("events %q, want %q", got, want)
	}
}

// A delivery that changes the release cannot be combined with --materials.
func TestApplyConfigRolloutRefusesMaterials(t *testing.T) {
	l := newRolloutLab(t)
	l.rollTo(t, "1.37.2")
	err := l.applyConfigTo([]string{"cp1"}, "--materials")
	if err == nil || !strings.Contains(err.Error(), "which --materials does not go with") {
		t.Errorf("err = %v", err)
	}
	if got := deliveries(l.takeEvents()); len(got) != 0 {
		t.Errorf("events %q", got)
	}
}

// A delivery that changes the API server's version goes on trial, and materials cannot be delivered
// on a trial. A node that lacks its materials is therefore refused, with or without --materials.
// The refusal says to deliver the materials first, from cluster files that keep the version. That
// delivery succeeds, and so does the rollout after it.
func TestApplyConfigRolloutNeedsMaterialsFirst(t *testing.T) {
	l := newRolloutLab(t)
	declared, err := json.Marshal(secretstest.Declarations())
	if err != nil {
		t.Fatal(err)
	}
	l.declarations = declared
	images := map[string]string{}
	for _, v := range []string{"cp-metal", "w-metal", "plain-metal"} {
		images[v] = testUpgradeImage(t, v, "0.1.0")
		if flavored(v) {
			writeFile(t, filepath.Join(images[v], imagecontract.SecretsFile), string(declared))
		}
	}
	l.useFleet(t, images)
	// useFleet wrote new cluster files, so they need the release again.
	l.useRelease(t, "1.37.1")
	l.rollTo(t, "1.37.2")
	err = l.applyConfigTo([]string{"cp1"})
	if want := "cp1 does not hold its current materials, and the config changes versions the cluster orders its nodes by, which it gets on trial; deliver its materials first with chalkctl config apply cp1 --materials from cluster files that keep the versions the nodes run"; err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("err = %v, want %q\n%s", err, want, l.ta.stdout)
	}
	if got := deliveries(l.takeEvents()); len(got) != 0 {
		t.Errorf("events %q, want none", got)
	}
	l.rollTo(t, "1.37.1")
	if err := l.applyConfigTo([]string{"cp1"}, "--materials"); err != nil {
		t.Fatalf("--materials from cluster files that keep the release: %v\n%s", err, l.ta.stdout)
	}
	if l.nodes["cp1"].materials == nil {
		t.Fatal("cp1 holds no materials")
	}
	l.rollTo(t, "1.37.2")
	if err := l.applyConfigTo([]string{"cp1"}); err != nil {
		t.Fatalf("the rollout after the materials: %v\n%s", err, l.ta.stdout)
	}
	if got := l.nodes["cp1"].release(); got != "1.37.2" {
		t.Errorf("cp1 runs the release %s", got)
	}
}

// A flavored image that declares no materials still ships its secrets.json. A node installed with
// it has no materials, but it also lacks none. A delivery that changes the versions the cluster
// orders its nodes by therefore goes on trial without a --materials delivery first.
func TestApplyConfigRolloutWithoutMaterials(t *testing.T) {
	l := newRolloutLab(t)
	declared, err := json.Marshal(&materials.Declarations{APIVersion: materials.APIVersion, Flavor: secretstest.Flavor})
	if err != nil {
		t.Fatal(err)
	}
	l.declarations = declared
	images := map[string]string{}
	for _, v := range []string{"cp-metal", "w-metal", "plain-metal"} {
		images[v] = testUpgradeImage(t, v, "0.1.0")
		if flavored(v) {
			writeFile(t, filepath.Join(images[v], imagecontract.SecretsFile), string(declared))
		}
	}
	l.useFleet(t, images)
	l.useRelease(t, "1.37.1")
	l.rollTo(t, "1.37.2")
	if err := l.applyConfigTo([]string{"cp1"}); err != nil {
		t.Fatalf("%v\n%s", err, l.ta.stdout)
	}
	if got := l.nodes["cp1"].release(); got != "1.37.2" {
		t.Errorf("cp1 runs the release %s", got)
	}
}

// --address takes a bare address for one node, and NODE=ADDR for several.
func TestApplyConfigAddresses(t *testing.T) {
	l := newRolloutLab(t)
	// With the other nodes' addresses given, the run's fence does not wait for the addresses in the
	// cluster files.
	others := l.otherAddresses("cp1", "w1")
	run := func(args ...string) error {
		l.ta.stdout.Reset()
		return l.ta.run(context.Background(), append(append(append([]string{"config", "apply"}, args...), others...), "--file", l.fleetFile))
	}
	if err := run("cp1", "w1", "--address", l.addrs["cp1"]); err == nil || !strings.Contains(err.Error(), "with several nodes, give each node's address as NODE=ADDR") {
		t.Errorf("a bare address: %v", err)
	}
	if err := run("cp1", "w1", "--address", "cp1="+l.addrs["cp1"], "--address", "w1="+l.addrs["w1"]); err != nil {
		t.Fatalf("%v\n%s", err, l.ta.stdout)
	}
	if got, want := deliveries(l.takeEvents()), []string{"cp1 config apply staged=false", "w1 config apply staged=false"}; !slices.Equal(got, want) {
		t.Errorf("events %q, want %q", got, want)
	}
	if err := run("w1", "--address", l.addrs["w1"], "--address", "cp1="+l.addrs["cp1"]); err != nil {
		t.Fatalf("one node, a bare address: %v\n%s", err, l.ta.stdout)
	}
}

// An upgrade is refused before any node is contacted if its config would change the release a node
// runs. Once config apply has delivered the config, the upgrade works.
func TestUpgradeRefusesAConfigThatChangesTheRelease(t *testing.T) {
	l := newUpgradeLab(t, 1)
	l.useRelease(t, "1.37.1")
	l.rollTo(t, "1.37.2")
	img := testUpgradeImage(t, "w-metal", "0.2.0")
	err := l.upgrade(img, "w1", "--until", "activate")
	if want := "w1: the cluster files' config changes the release from 1.37.1 to 1.37.2, which an upgrade does not deliver"; err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("err = %v, want %q", err, want)
	}
	if events := l.takeEvents(); len(events) != 0 {
		t.Errorf("events %q, want none", events)
	}
	l.runRelease("1.37.2")
	if err := l.upgrade(img, "w1", "--until", "activate"); err != nil {
		t.Fatalf("%v\n%s", err, l.ta.stdout)
	}
	if got := l.nodes["w1"].staged; got != "0.2.0" {
		t.Errorf("w1 stages %q", got)
	}
}

// Upgrading a node outside the flavored cluster contacts none of the cluster's nodes, so a
// coordinator that does not answer cannot stop it. The same is true for config apply to that node,
// even though its config has the cluster's release.
func TestOutsideTheClusterReachesNoneOfIt(t *testing.T) {
	l := newRolloutLab(t)
	// n1 runs a plain image and belongs to a cluster without a flavor.
	l.splitN1(t)
	l.nodes["cp1"].rebooting = true
	if err := l.runOn("edge", "upgrade", "--image", testUpgradeImage(t, "plain-metal", "0.2.0"), "--yes", "n1", "--until", "activate"); err != nil {
		t.Fatalf("upgrade: %v\n%s", err, l.ta.stdout)
	}
	l.takeEvents()
	l.runRelease("1.37.1", "n1")
	l.rollTo(t, "1.37.2")
	if err := l.runOn("edge", "config", "apply", "n1"); err != nil {
		t.Fatalf("config apply: %v\n%s", err, l.ta.stdout)
	}
	if got, want := deliveries(l.takeEvents()), []string{"n1 config apply staged=false"}; !slices.Equal(got, want) {
		t.Errorf("events %q, want %q", got, want)
	}
}

// A node named twice gets the config once.
func TestApplyConfigToANodeNamedTwice(t *testing.T) {
	l := newRolloutLab(t)
	if err := l.applyConfigTo([]string{"w1", "cp1", "w1"}); err != nil {
		t.Fatalf("%v\n%s", err, l.ta.stdout)
	}
	if got, want := deliveries(l.takeEvents()), []string{"w1 config apply staged=false", "cp1 config apply staged=false"}; !slices.Equal(got, want) {
		t.Errorf("events %q, want %q", got, want)
	}
}
