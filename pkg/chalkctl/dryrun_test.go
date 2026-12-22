package chalkctl

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	nodev1 "github.com/chalkos-dev/chalkos/pkg/api/node/v1"
	"github.com/chalkos-dev/chalkos/pkg/chalkctl/flavor"
	"github.com/chalkos-dev/chalkos/pkg/clustersecrets"
	"github.com/chalkos-dev/chalkos/pkg/config/slot"
)

// config apply --dry-run prints the diff and the node's plan for the delivery. The node restarts no
// unit and keeps its config.
func TestApplyConfigDryRun(t *testing.T) {
	ta := newTestApp(t)
	s, r := installedNode(t, ta, []byte(`{}`))
	addr := ta.startNode(t, s)
	ta.writeNode(t, n1SystemDisk, n1Network, n1TimeSync)
	if err := ta.run(context.Background(), ta.args([]string{"config", "apply", "--dry-run", "n1"}, addr)); err != nil {
		t.Fatal(err)
	}
	want := "n1: config 4 added, 0 removed, 0 changed\n" +
		"+ Endpoint \"api\"\n+ Network \"10-uplink\"\n+ SystemDisk \"system\"\n+ TimeSync \"default\"\n" +
		"n1: config none → " + ta.configVersion(t) + "\n" +
		"  outputs:  none\n" +
		"  effects:  chrony-dhcp: batch 1 (rule)\n" +
		"  units:    chalkos-chrony-dhcp.service: restart if active, leave stopped if inactive, restart if failed (chrony-dhcp)\n" +
		"  storage:  none\n"
	if ta.stdout.String() != want {
		t.Errorf("stdout = %q, want %q", ta.stdout, want)
	}
	for _, c := range r.calls {
		if strings.HasPrefix(c, "systemctl restart") || strings.HasPrefix(c, "systemctl show") {
			t.Errorf("node ran %s", c)
		}
	}
	if v, err := slot.Version(slotOf(t, s)); err != nil || v != "" {
		t.Errorf("config version on the node = %q, %v; want none", v, err)
	}
}

// --dry-run checks the named nodes one after the other. A node it cannot check does not stop the
// others. The final error lists such nodes separately from those whose config is refused.
func TestApplyConfigDryRunOfSeveralNodes(t *testing.T) {
	ta := newTestApp(t)
	s, _ := installedNode(t, ta, []byte(`{}`))
	addr := ta.startNode(t, s)
	writeFile(t, ta.fleetFile, strings.Replace(testFleetYAML, "10.0.0.11", addr, 1))
	err := ta.run(context.Background(), []string{"config", "apply", "--dry-run", "n9", "n1", "--file", ta.fleetFile})
	if err == nil || err.Error() != "the dry run failed on 1 node: n9" {
		t.Errorf("err = %v", err)
	}
	if !strings.Contains(ta.stderr.String(), "chalkctl: n9: ") || !strings.Contains(ta.stdout.String(), "n1: config none → "+ta.configVersion(t)) {
		t.Errorf("stdout = %q, stderr = %q", ta.stdout, ta.stderr)
	}
}

// --dry-run without a node checks every unlocked node of the cluster, one after the other, just as
// a delivery would.
func TestApplyConfigDryRunOfEveryNode(t *testing.T) {
	ta := newTestApp(t)
	s, _ := installedNode(t, ta, []byte(`{}`))
	addr := ta.startNode(t, s)
	fleet := strings.Replace(testFleetYAML, "10.0.0.11", addr, 1) +
		"    n8: {address: 127.0.0.1, files: [nodes/n1.yaml], locked: true}\n" +
		"    n9: {address: 127.0.0.1, files: [nodes/n1.yaml]}\n"
	writeFile(t, ta.fleetFile, fleet)
	err := ta.run(context.Background(), []string{"config", "apply", "--dry-run", "--file", ta.fleetFile})
	if err == nil || err.Error() != "the dry run failed on 1 node: n9" {
		t.Errorf("err = %v", err)
	}
	if !strings.Contains(ta.stdout.String(), "n1: config none → "+ta.configVersion(t)) {
		t.Errorf("stdout = %q", ta.stdout)
	}
	if !strings.Contains(ta.stderr.String(), "n8 is locked by MachinePool lab") || !strings.Contains(ta.stderr.String(), "chalkctl: n9: ") {
		t.Errorf("stderr = %q", ta.stderr)
	}
}

// If one named node refuses the config, the dry run returns the node's refusal. With several nodes,
// or none named, refused nodes are counted separately from nodes on which the dry run failed. A
// config that chalkctl itself refuses, because it does not match the image's schemas, also counts
// as refused.
func TestApplyConfigDryRunRefused(t *testing.T) {
	ta := newTestApp(t)
	s, r := installedNode(t, ta, []byte(`{}`))
	// The node recorded VAR as xfs. The cluster files' ext4 would need a reinstall, so the node
	// refuses it.
	recordVarFormat(t, ta, s, "xfs")
	addr := ta.startNode(t, s)
	writeFile(t, ta.fleetFile, strings.Replace(testFleetYAML, "10.0.0.11", addr, 1))

	err := ta.run(context.Background(), []string{"config", "apply", "--dry-run", "n1", "--file", ta.fleetFile})
	if err == nil || !strings.Contains(err.Error(), "only a reinstall of n1 carries it out") || strings.Contains(err.Error(), "is refused: n1") {
		t.Errorf("err = %v, want the node's refusal", err)
	}
	// Without a named node, the error gives counts even though n1 is the only node.
	err = ta.run(context.Background(), []string{"config", "apply", "--dry-run", "--file", ta.fleetFile})
	if err == nil || err.Error() != "the config of 1 node is refused: n1" {
		t.Errorf("err = %v, want the count", err)
	}
	err = ta.run(context.Background(), []string{"config", "apply", "--dry-run", "n1", "n9", "--file", ta.fleetFile})
	if err == nil || err.Error() != "the config of 1 node is refused: n1; the dry run failed on 1 node: n9" {
		t.Errorf("err = %v", err)
	}
	if !strings.Contains(ta.stderr.String(), "chalkctl: n1: ") || strings.Contains(ta.stderr.String(), "n1: n1") {
		t.Errorf("stderr = %q", ta.stderr)
	}
	for _, c := range r.calls {
		if strings.HasPrefix(c, "systemctl restart") || strings.HasPrefix(c, "mkfs") {
			t.Errorf("node ran %s", c)
		}
	}

	// A SystemDisk without a disk fails the image's schema before the node is asked.
	ta.stderr.Reset()
	writeFile(t, filepath.Join(filepath.Dir(ta.fleetFile), "nodes", "n1.yaml"), "apiVersion: storage.chalkos.dev/v1alpha1\nkind: SystemDisk\nmetadata: {name: system}\nspec: {}\n---\n"+n1Network)
	err = ta.run(context.Background(), []string{"config", "apply", "--dry-run", "n1", "n9", "--file", ta.fleetFile})
	if err == nil || err.Error() != "the config of 1 node is refused: n1; the dry run failed on 1 node: n9" {
		t.Errorf("err = %v", err)
	}
	if !strings.Contains(ta.stderr.String(), "chalkctl: the config of n1: ") {
		t.Errorf("stderr = %q", ta.stderr)
	}
}

// A dry run refuses a revoked node before the node gets the config, just as a delivery does. If the
// node is named, the error is the refusal. Without a named node, the error counts it.
func TestApplyConfigDryRunRevoked(t *testing.T) {
	ta := newTestApp(t)
	s, _ := installedNode(t, ta, []byte(`{}`))
	addr := ta.startNode(t, s)
	writeFile(t, ta.fleetFile, strings.Replace(testFleetYAML, "10.0.0.11", addr, 1))
	ta.changeSecrets(t, func(s *clustersecrets.Secrets) error {
		_, err := s.Revoke("n1", "", time.Now().Add(time.Hour))
		return err
	})
	err := ta.run(context.Background(), []string{"config", "apply", "--dry-run", "n1", "--file", ta.fleetFile})
	if err == nil || !strings.Contains(err.Error(), "n1 is revoked: its certificate was issued ") {
		t.Errorf("err = %v, want the revocation", err)
	}
	err = ta.run(context.Background(), []string{"config", "apply", "--dry-run", "--file", ta.fleetFile})
	if err == nil || err.Error() != "the dry run failed on 1 node: n1" || !strings.Contains(ta.stderr.String(), "n1 is revoked: ") {
		t.Errorf("err = %v, stderr = %q", err, ta.stderr)
	}
	// chalkctl prints the diff before it sends the request, so empty output shows that nothing was
	// sent.
	if ta.stdout.Len() != 0 {
		t.Errorf("stdout = %q, want nothing", ta.stdout)
	}
}

// Only a delivery and a dry run accept several nodes, and each address must then be NODE=ADDR.
// --dry-run is refused together with flags that apply config or put it on trial.
func TestApplyConfigDryRunUsage(t *testing.T) {
	ta := newTestApp(t)
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"n1", "n2", "--staged"}, "--staged and --diff take one node"},
		{[]string{"n1", "n2", "--try", "1m", "--no-confirm"}, "--no-confirm leaves one node's trial open; with several nodes, --until deliver does"},
		{[]string{"n1", "--until", "deliver", "--dry-run"}, "--until deliver delivers the config on trial"},
		{[]string{"n1", "--dry-run", "--diff"}, "[diff dry-run] were all set"},
		{[]string{"n1", "--dry-run", "--try", "1m"}, "[dry-run try] were all set"},
		{[]string{"n1", "--dry-run", "--no-confirm"}, "--no-confirm goes with --try"},
		{[]string{"n1", "--dry-run", "--materials"}, "[dry-run materials] were all set"},
		{[]string{"n1", "n2", "--dry-run", "--address", "127.0.0.1:1"}, "with several nodes, give each node's address as NODE=ADDR"},
	} {
		err := ta.run(context.Background(), append(append([]string{"config", "apply"}, tc.args...), "--file", ta.fleetFile))
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("config apply %v: %v, want %q", tc.args, err, tc.want)
		}
	}
}

// --no-confirm without a node is refused before a run opens when the cluster has several nodes.
// With documents of two clusters and no --cluster, the command is refused too.
func TestApplyConfigNoConfirmOfSeveralNodes(t *testing.T) {
	ta := newTestApp(t)
	docs := testFleetYAML + otherCluster(t, testFleetYAML, "edge", "") +
		"---\napiVersion: fleet.chalkos.dev/v1alpha1\nkind: MachinePool\nmetadata: {name: edge}\nspec:\n  clusterRef: {name: edge}\n  imageName: test-metal\n  machines:\n" +
		"    router: {address: 127.0.0.1:1, files: [nodes/n1.yaml]}\n    router2: {address: 127.0.0.1:1, files: [nodes/n1.yaml]}\n"
	writeFile(t, ta.fleetFile, docs)
	for _, tc := range []struct {
		cluster []string
		want    string
	}{
		{nil, "the documents hold the clusters edge and lab; name one with --cluster"},
		{[]string{"--cluster", "edge"}, "--no-confirm leaves one node's trial open; with several nodes, --until deliver does"},
	} {
		err := ta.run(context.Background(), append([]string{"config", "apply", "--try", "1m", "--no-confirm", "--file", ta.fleetFile}, tc.cluster...))
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("config apply %v: %v, want %q", tc.cluster, err, tc.want)
		}
	}
	if _, err := os.Stat(filepath.Join(ta.dir, "runs")); err == nil {
		t.Error("a run opened before the refusal")
	}
	// The cluster lab has one node, so only one trial stays open.
	err := ta.run(context.Background(), []string{"config", "apply", "--try", "1m", "--no-confirm", "--file", ta.fleetFile, "--cluster", "lab"})
	if err != nil && strings.Contains(err.Error(), "--no-confirm") {
		t.Errorf("config apply --cluster lab: %v", err)
	}
}

// refusesConfig recognises a refusal of a node's config even when it is wrapped or inside another
// error about the node. It does not match other errors.
func TestRefusesConfig(t *testing.T) {
	refusal := &flavor.NodeError{Node: "r1", Err: errors.New("the config of r1: x"), Named: true, Refused: true}
	for _, tc := range []struct {
		err  error
		want bool
	}{
		{refusal, true},
		{fmt.Errorf("wrapped: %w", refusal), true},
		{&flavor.NodeError{Node: "r1", Err: refusal}, true},
		{flavor.Named("r1", errors.New("dial tcp: no route")), false},
		{errors.New("r1 is not in the cluster files"), false},
	} {
		if got := refusesConfig(tc.err); got != tc.want {
			t.Errorf("refusesConfig(%q) = %v, want %v", tc.err, got, tc.want)
		}
	}
}

func TestWritePlanSharedUnitAndLegacyEffect(t *testing.T) {
	plan := &nodev1.Plan{Effects: []*nodev1.PlannedEffect{
		{Name: "old", Actions: []string{"reload old.service"}, FiredBy: []string{"rule"}},
		{Name: "dns", Batch: 2, After: []string{"network"}, SharedWith: []string{"resolver"}, Readiness: "route", TimeoutSeconds: 3, Executable: "configure", FiredBy: []string{"output dns"}},
	}, Units: []*nodev1.PlannedUnit{{Name: "dns.service", ActiveAction: "restart", StartIfInactive: true, Effects: []string{"dns", "resolver"}}}}
	var b strings.Builder
	writePlan(&b, "n1", &nodev1.ApplyConfigResponse{Plan: plan}, false)
	for _, line := range []string{"old: reload old.service (rule)", "dns: batch 2, after network, shares actions with resolver, wait for route (up to 3s), run configure (output dns)", "dns.service: restart if active, start if inactive, restart if failed (dns, resolver)"} {
		if strings.Count(b.String(), line) != 1 {
			t.Errorf("want %q once in %q", line, b.String())
		}
	}
}
