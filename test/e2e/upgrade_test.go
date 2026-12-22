package e2e

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/types"

	nodev1 "github.com/chalkos-dev/chalkos/pkg/api/node/v1"
	"github.com/chalkos-dev/chalkos/pkg/client"
	"github.com/chalkos-dev/chalkos/pkg/fleet"
	"github.com/chalkos-dev/chalkos/pkg/lab"
	"github.com/chalkos-dev/chalkos/pkg/ociimage"
	"github.com/chalkos-dev/chalkos/pkg/pki"
	"github.com/chalkos-dev/chalkos/pkg/reason"
	"github.com/chalkos-dev/chalkos/pkg/sdk"
)

// TestUpgrade installs the signed test image under Secure Boot and upgrades it step by step to the
// upgrade image. The node pulls it through a Mirror whose endpoint requires credentials.
//
// The node then rolls back, takes an operator's upgrade with a pending config, and falls back from
// an image that never becomes healthy. Finally, another machine installs the upgrade image in place
// from the registry.
func TestUpgrade(t *testing.T) {
	requireEnv(t, append(secureBootEnv, append(chalkdEnv, "CHALKLAB_UPGRADE_IMAGE_DIR", "CHALKLAB_UNHEALTHY_IMAGE_DIR", "CHALKLAB_OUTSIDE_MODULE")...)...)
	base, nextHash, badHash := rootHash(t, "CHALKLAB_IMAGE_DIR"), rootHash(t, "CHALKLAB_UPGRADE_IMAGE_DIR"), rootHash(t, "CHALKLAB_UNHEALTHY_IMAGE_DIR")
	start := time.Now()
	dir := vmDir(t)
	reg := startImageRegistry(t, filepath.Join(dir, "registry"), "pull-s3cret")
	disk := prepareDisk(t, dir, diskOpts{sign: true})
	module, moduleSize := moduleDisk(t, dir)
	n := startNode(t, lab.VMConfig{
		Dir: dir, FirmwareVars: os.Getenv("CHALKLAB_OVMF_VARS_ENROLLED"), Disks: []lab.VMDisk{disk, module},
		GuestForwards: []lab.GuestForward{{Guest: registryGuest, Host: reg.host}},
		Credentials:   map[string]string{"chalktest.module": strconv.Itoa(moduleSize)},
	})
	readFacts(t, n.VM, 5*time.Minute)
	installInPlace(t, n, "chalklab")
	assertFacts(t, readFacts(t, n.VM, 5*time.Minute), map[string]string{
		"secureboot":      "1",
		"store_label":     "store_" + base[:16],
		"store_partition": "3",
		"slot_b_empty":    "2",
		"state_tpm2":      "1",
		"var_tpm2":        "1",
		"state_boots":     "2",
		"var_boots":       "1",
	})
	waitForNode(t, n, "chalklab")
	// The chalktest flavor's section comes from its status hooks. That includes status-admin,
	// because the secrets file grants the admin role.
	if out, err := chalkctl(t, n, "base", "status", "chalklab"); err != nil || !strings.Contains(out, "image "+base[:12]+", booted from chalkos_1.efi\n") ||
		!strings.Contains(out, "fixture: answering on chalklab\nhooks:\n") || !strings.Contains(out, "credentials: the fixture holds none\n") {
		t.Errorf("status after the install: %v\n%s", err, out)
	}
	t.Logf("installed after %v", time.Since(start).Round(time.Second))
	// The chalktest flavor's agent runs like the service of a flavor from another repository:
	//
	// - The boot's health check waited for it.
	// - It has the node's certificate and the Manifest, which is withheld from the config that every unit
	//   can read.
	// - Its output has the image's flavor facts and the Greeting.
	// - Status reports its own certificate.
	// - material-digest reads the token that its unit is granted.
	agent := agentStatus(t, "chalklab="+n.Addr, fleetPath("base"))
	if agent.Node != "chalklab" || !slices.Equal(agent.Manifests, []string{"web"}) || agent.Facts.Image != "test" || !slices.Equal(agent.Facts.Greetings, []string{"hello"}) {
		t.Errorf("the agent after the install: %+v", agent)
	}
	if out, err := chalkctl(t, n, "base", "status", "chalklab"); err != nil || !agentCertificate.MatchString(out) {
		t.Errorf("status does not report the agent's certificate: %v\n%s", err, out)
	}
	// An install delivers no materials. config apply --materials delivers the token.
	if out, err := chalkctl(t, n, "base", "config", "apply", "chalklab", "--materials"); err != nil {
		t.Fatalf("config apply --materials: %v\n%s", err, out)
	}
	if out, err := chalkctl(t, n, "base", "node", "hook", "chalklab", "material-digest"); err != nil || !strings.Contains(out, `"digest": "`+tokenDigest(t)+`"`) {
		t.Errorf("node hook material-digest: %v\n%s", err, out)
	}
	t.Run("module-policy", func(t *testing.T) { modulePolicy(t, n) })

	nextImage, badImage := signedImage(t, dir, "CHALKLAB_UPGRADE_IMAGE_DIR"), signedImage(t, dir, "CHALKLAB_UNHEALTHY_IMAGE_DIR")
	pullFleet, layers := publish(t, reg, nextImage, ociDocs{
		base: "upgrade", out: "upgrade-oci.yaml", directory: "images/test-upgrade-metal", repo: "chalkos/test-upgrade",
		files: "nodes/chalklab/farewell.yaml", registry: "nodes/chalklab/registry.yaml",
		mirror: mirroredGuest,
	})
	pinnedPrefix := mirroredGuest + "/chalkos/test-upgrade@sha256:"
	upgraded := time.Now()
	out, err := chalkctl(t, nil, "", "upgrade", "chalklab", "--file", pullFleet, "--address", "chalklab="+n.Addr, "--until", "stage")
	if err != nil || !strings.Contains(out, "chalklab: config 4 added, 0 removed, 0 changed\n") ||
		!strings.Contains(out, "chalklab: installing "+nextHash[:12]+", which it pulls from "+pinnedPrefix) ||
		!strings.Contains(out, "chalklab: installed "+nextHash[:12]+", staged as .staged-chalkos_2.efi\n") ||
		!strings.Contains(out, "staged "+nextHash[:12]+" on 1 node") {
		t.Fatalf("stage %s: %v", nextHash[:12], err)
	}
	if _, ok := reg.served.Load(layers[ociimage.StoreType]); !ok {
		t.Error("the node did not pull the store from the registry")
	}
	if out, err := chalkctl(t, n, "", "status", "chalklab", "--file", pullFleet); err != nil || !strings.Contains(out, "upgrade to "+nextHash[:12]+" staged; node activate makes it boot next\n") {
		t.Errorf("status with the image staged: %v", err)
	}
	// Config for the running image is also delivered to the staged one, which checks it with its
	// own chalkd. It must therefore suit both images: remove the Farewell, which the test image
	// does not have, and change the Greeting.
	both := bothImagesDocs(t, pullFleet)
	out, err = chalkctl(t, n, "", "config", "apply", "chalklab", "--file", both)
	delivered := runsConfig.FindStringSubmatch(out)
	if err != nil || delivered == nil || !strings.Contains(out, "chalklab boots config "+delivered[1]+" with its staged image too\n") {
		t.Fatalf("config apply with the image staged: %v", err)
	}
	// The new Greeting reloads the agent through the image's effect, and its output changes too.
	if again := agentStatus(t, "chalklab="+n.Addr, both); again.Reloads <= agent.Reloads || !slices.Equal(again.Facts.Greetings, []string{"hello both"}) {
		t.Errorf("the agent after a new Greeting: %+v, before it %+v", again, agent)
	}
	if out, err := chalkctl(t, n, "", "node", "activate", "chalklab", "--file", pullFleet); err != nil || !strings.Contains(out, "chalklab: activated "+nextHash[:12]+", which boots next as chalkos_2+3.efi\n") {
		t.Fatalf("activate %s: %v", nextHash[:12], err)
	}
	if out, err := chalkctl(t, n, "", "node", "reboot", "chalklab", "--file", pullFleet, "--timeout", "10m"); err != nil || !strings.Contains(out, "chalklab: runs "+nextHash[:12]+", found healthy\n") {
		t.Fatalf("reboot into %s: %v", nextHash[:12], err)
	}
	t.Logf("pulled and upgraded to %s in %v", nextHash[:12], time.Since(upgraded).Round(time.Second))
	// The node runs from slot B under Secure Boot, and the TPM still unseals STATE and VAR.
	assertFacts(t, readFacts(t, n.VM, time.Minute), map[string]string{
		"secureboot":      "1",
		"usr_verity":      "verified",
		"store_label":     "store_" + nextHash[:16],
		"store_partition": "5",
		"slot_b_empty":    "0",
		"state_tpm2":      "1",
		"var_tpm2":        "1",
		"state_boots":     "3",
		"var_boots":       "2",
	})
	// The test images have the fixture hook program as the chalktest flavor. chalkd runs its hooks
	// in transient units, whose journal node hook follows by the call's ID. A hook unit has no
	// capabilities and sees an empty tmpfs instead of STATE, unless its sandbox allows more. peek's
	// sandbox adds nothing.
	called := time.Now()
	out, err = chalkctl(t, nil, "", "node", "hook", "chalklab", "echo", "--arg", "message=hello", "--file", pullFleet, "--address", "chalklab="+n.Addr)
	if err != nil || !strings.Contains(out, `chalklab  echo  OK  "echoed \"hello\""`) || !strings.Contains(out, "echo attempt 1:") {
		t.Fatalf("node hook echo: %v\n%s", err, out)
	}
	t.Logf("a hook program's call took %v on the upgrade image", time.Since(called).Round(time.Millisecond))
	out, err = chalkctl(t, nil, "", "node", "hook", "chalklab", "peek", "--arg", "path=/state", "--file", pullFleet, "--address", "chalklab="+n.Addr)
	if err != nil || !strings.Contains(out, `"entries": []`) || !strings.Contains(out, `"capabilityBounding": "0000000000000000"`) {
		t.Fatalf("node hook peek: a hook unit sees STATE or holds capabilities: %v\n%s", err, out)
	}
	t.Logf("a hook unit under chalkd's floor alone:\n%s", out)
	// systemd hides the credentials of the node's services, including chalktest-agent, from a hook
	// without grants.
	out, err = chalkctl(t, nil, "", "node", "hook", "chalklab", "peek", "--arg", "path=/run/credentials", "--file", pullFleet, "--address", "chalklab="+n.Addr)
	if err != nil || !strings.Contains(out, `"entries": []`) {
		t.Errorf("node hook peek: a hook unit sees the services' credentials: %v\n%s", err, out)
	}
	// The output changes with the image, whose name is in its flavor facts.
	if upgraded := agentStatus(t, "chalklab="+n.Addr, pullFleet); upgraded.Facts.Image != "upgrade" {
		t.Errorf("the agent on the upgrade image: %+v", upgraded)
	}
	// chalkctl finds the chalktest flavor and its commands in the descriptor of the cluster's
	// image. The operation greet calls echo.
	out, err = chalkctl(t, nil, "", "chalktest", "greet", "--text", "e2e", "--file", pullFleet, "--address", "chalklab="+n.Addr)
	if err != nil || !strings.Contains(out, `echoed "e2e"`) || !strings.Contains(out, "echo on chalklab") {
		t.Fatalf("chalktest greet: %v\n%s", err, out)
	}
	if out, err := chalkctl(t, nil, "", "ct", "--help", "--file", pullFleet); err != nil || !strings.Contains(out, "chalktest, ct") || !strings.Contains(out, "greet") {
		t.Errorf("ct --help: %v\n%s", err, out)
	}
	if out, err := chalkctl(t, n, "", "status", "chalklab", "--file", both); err != nil || !strings.Contains(out, "image "+nextHash[:12]+", booted from chalkos_2.efi\n") || !strings.Contains(out, "config "+delivered[1]+" (the cluster files')\n") {
		t.Errorf("status after the upgrade: %v", err)
	}
	// The upgrade's commands fenced the node, so it refuses calls with an older token or without
	// one.
	fenced := dialNode(t, n, "chalklab", clientCertificate(t, pki.RoleOperator))
	defer fenced.Close()
	fctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	st, err := fenced.Status(fctx, &nodev1.StatusRequest{})
	if err != nil || st.GetFence().GetGeneration() < 2 {
		t.Fatalf("the upgraded node's fence: %v, %v", st.GetFence(), err)
	}
	older := client.WithFence(fctx, client.Fence{Cluster: st.Fence.Cluster, Generation: st.Fence.Generation - 1, Executor: "e2e"})
	if _, err := fenced.Reboot(older, &nodev1.RebootRequest{}); !client.IsReason(err, reason.StaleFence) {
		t.Errorf("Reboot with an older token: %v, want STALE_FENCE", err)
	}
	if _, err := fenced.Reboot(fctx, &nodev1.RebootRequest{}); !client.IsReason(err, reason.FenceRequired) {
		t.Errorf("Reboot without a token: %v, want FENCE_REQUIRED", err)
	}

	// Slot A still has the test image with its UKI and config. A rollback boots it as generation 3,
	// with boot tries, because the upgrade image's boot was found healthy.
	rolled := time.Now()
	out, err = chalkctl(t, nil, "base", "upgrade", "chalklab", "--rollback", "--address", "chalklab="+n.Addr, "--timeout", "10m")
	if err != nil || !strings.Contains(out, "chalklab: rolling back to "+base[:12]) || !strings.Contains(out, "chalklab: "+base[:12]+" boots next as chalkos_3+3.efi\n") ||
		!strings.Contains(out, "rolled back 1 node to "+base[:12]) {
		t.Fatalf("rollback to %s: %v", base[:12], err)
	}
	assertFacts(t, readFacts(t, n.VM, time.Minute), map[string]string{"store_label": "store_" + base[:16], "store_partition": "3", "state_boots": "4", "var_boots": "3"})
	if out, err := chalkctl(t, n, "base", "status", "chalklab"); err != nil || !strings.Contains(out, "image "+base[:12]+", booted from chalkos_3.efi\n") || !strings.Contains(out, "previous image "+nextHash[:12]) {
		t.Errorf("status after the rollback to %s: %v", base[:12], err)
	}
	// Without a staged image, config apply --staged stores the config as pending and does not check
	// it. An operator's upgrade has no config of its own, so it gives the pending one to the
	// upgrade image, whose chalkd checks it before the image is staged.
	//
	// The image's output farewell refuses the Farewell with the message stay, which its schema
	// accepts. chalkctl's check of the config therefore passes, but the node refuses the upgrade
	// and mentions the pending config. No image is staged, and the config is still pending.
	operator := filepath.Join(dir, "operator.json")
	if _, err := chalkctl(t, nil, "", "client", "new", "--cluster", "test", "--name", "ops", "--role", "operator", "--out", operator); err != nil {
		t.Fatal(err)
	}
	upgradeAsOperator := []string{"upgrade", "chalklab", "--image", nextImage, "--address", "chalklab=" + n.Addr, "--timeout", "10m"}
	out, err = chalkctl(t, n, "upgrade-stay", "config", "apply", "--staged", "chalklab")
	stay := pendingHeld.FindStringSubmatch(out)
	if err != nil || stay == nil {
		t.Fatalf("config apply --staged without a staged image: %v\n%s", err, out)
	}
	out, err = chalkctlWith(t, nil, "base", operator, upgradeAsOperator...)
	if err == nil || strings.Contains(out, "took the pending config") ||
		!strings.Contains(out, "the pending config "+stay[1]+" does not suit the image: ") || !strings.Contains(out, "output farewell: its check refused the rendered files") {
		t.Fatalf("upgrade with a pending Farewell only the upgrade image's renderer refuses: %v\n%s", err, out)
	}
	if out, err := chalkctl(t, n, "base", "status", "chalklab"); err != nil || strings.Contains(out, "staged") || strings.Contains(out, "it boots next") || !strings.Contains(out, "pending config "+stay[1]+" (unchecked, since ") {
		t.Errorf("status after the refused upgrade: %v\n%s", err, out)
	}
	// Another config apply --staged replaces the pending config with that of the cluster files. The
	// next operator upgrade gives it to the upgrade image, which boots as chalkos_4 from slot B.
	out, err = chalkctl(t, n, "", "config", "apply", "--staged", "chalklab", "--file", pullFleet)
	pending := pendingHeld.FindStringSubmatch(out)
	if err != nil || pending == nil || pending[1] == stay[1] {
		t.Fatalf("config apply --staged replacing the pending config: %v\n%s", err, out)
	}
	out, err = chalkctlWith(t, nil, "base", operator, upgradeAsOperator...)
	if err != nil || !strings.Contains(out, "chalklab: installed "+nextHash[:12]+", staged as .staged-chalkos_4.efi\nchalklab: the image took the pending config "+pending[1]+", which it checked first\n") || !strings.Contains(out, "chalklab: activated "+nextHash[:12]+", which boots next as chalkos_4+3.efi\n") {
		t.Fatalf("upgrade back to %s with the pending config: %v", nextHash[:12], err)
	}
	assertFacts(t, readFacts(t, n.VM, time.Minute), map[string]string{"store_label": "store_" + nextHash[:16], "store_partition": "5", "state_boots": "5", "var_boots": "4"})
	if out, err := chalkctl(t, n, "", "status", "chalklab", "--file", pullFleet); err != nil || !fleetConfig.MatchString(out) || strings.Contains(out, "pending config") {
		t.Errorf("status after the upgrade with the pending config: %v\n%s", err, out)
	}
	t.Logf("rolled back and upgraded again in %v", time.Since(rolled).Round(time.Second))

	failed := time.Now()
	out, err = chalkctl(t, nil, "base", "upgrade", "chalklab", "--image", badImage, "--address", "chalklab="+n.Addr, "--timeout", "10m")
	if err == nil || !strings.Contains(out, `chalklab: config 0 added, 4 removed (Secret "registry", Farewell "bye", Mirror "e2e", Registry "e2e"), 0 changed`+"\n") ||
		!strings.Contains(out, "chalklab: activated "+badHash[:12]+", which boots next as chalkos_5+1.efi") ||
		!strings.Contains(out, "chalklab: upgrade to "+badHash[:12]+" failed: rolled back to "+nextHash[:12]) || !strings.Contains(out, "units failed: chalktest-broken.service") {
		t.Fatalf("upgrade to %s: %v", badHash[:12], err)
	}
	t.Logf("fell back from %s in %v", badHash[:12], time.Since(failed).Round(time.Second))
	// The unhealthy image boots once from slot A, then the upgrade image boots again.
	assertFacts(t, readFacts(t, n.VM, time.Minute), map[string]string{"store_label": "store_" + badHash[:16], "store_partition": "3", "state_boots": "6"})
	assertFacts(t, readFacts(t, n.VM, time.Minute), map[string]string{"store_label": "store_" + nextHash[:16], "store_partition": "5", "state_boots": "7", "var_boots": "6"})
	// The upgrade image runs the config of its own upgrade, not the one sent with the unhealthy
	// image.
	out, err = chalkctl(t, n, "", "status", "chalklab", "--file", pullFleet)
	if err != nil || !strings.Contains(out, "image "+nextHash[:12]+", booted from chalkos_4.efi\n") || !strings.Contains(out, "upgrade to "+badHash[:12]+" failed: rolled back to "+nextHash[:12]) ||
		!strings.Contains(out, "units failed: chalktest-broken.service") || !fleetConfig.MatchString(out) {
		t.Errorf("status after the fallback: %v", err)
	}

	// Another machine boots the test image's disk in maintenance mode. It installs the upgrade
	// image in place from the registry through the SDK, like a Cluster API provider does. The node
	// pulls the image through the config's Mirror. The upgrade image's checker accepts the
	// Farewell, whose kind the test image does not have. The node then boots the upgrade image from
	// slot B.
	n.VM.Stop()
	placed := time.Now()
	placedDir := vmDir(t)
	m := startNode(t, lab.VMConfig{
		Dir: placedDir, FirmwareVars: os.Getenv("CHALKLAB_OVMF_VARS_ENROLLED"), Disks: []lab.VMDisk{prepareDisk(t, placedDir, diskOpts{sign: true})},
		GuestForwards: []lab.GuestForward{{Guest: registryGuest, Host: reg.host}},
	})
	readFacts(t, m.VM, 5*time.Minute)
	installFromRegistry(t, m, reg, pullFleet, mirroredGuest+"/chalkos/test-upgrade:v1")
	assertFacts(t, readFacts(t, m.VM, 5*time.Minute), map[string]string{
		"secureboot":      "1",
		"usr_verity":      "verified",
		"store_label":     "store_" + nextHash[:16],
		"store_partition": "5",
		"state_tpm2":      "1",
	})
	waitForNode(t, m, "chalklab")
	// The node activated the pulled image like an upgrade does, with boot tries. Its entry only
	// becomes a plain chalkos_2.efi after the health check found the boot healthy. chalkctl upgrade
	// and chalkctl node reboot wait for this themselves, but the SDK's install does not.
	waitFor(t, 5*time.Minute, "the installed image's boot to be found healthy", func() error {
		out, err = chalkctl(t, m, "", "status", "chalklab", "--file", pullFleet)
		if err != nil {
			return err
		}
		if !strings.Contains(out, "image "+nextHash[:12]+", booted from chalkos_2.efi\n") {
			return errors.New("its boot was not found healthy yet")
		}
		return nil
	})
	if !fleetConfig.MatchString(out) {
		t.Errorf("status after the install in place from the registry: %s", out)
	}
	t.Logf("installed %s in place from the registry in %v", nextHash[:12], time.Since(placed).Round(time.Second))
	t.Logf("the test took %v", time.Since(start).Round(time.Second))
}

// agentFacts is the output chalktest-facts, which the agent reads.
type agentFacts struct {
	Image     string   `json:"image"`
	Greetings []string `json:"greetings"`
}

// agentState is the chalktest agent's answer to the hook agent-status.
type agentState struct {
	Node      string     `json:"node"`
	Reloads   int        `json:"reloads"`
	Manifests []string   `json:"manifests"`
	Facts     agentFacts `json:"facts"`
}

// agentStatus reads the status of the chalktest agent on chalklab through the hook agent-status,
// with the given address and cluster files.
func agentStatus(t *testing.T, address, fleetFile string) agentState {
	t.Helper()
	out, err := chalkctl(t, nil, "", "node", "hook", "chalklab", "agent-status", "--file", fleetFile, "--address", address)
	// The facts are indented JSON after the line with the answer.
	start := strings.Index(out, "\n{")
	if err != nil || start < 0 {
		t.Fatalf("node hook agent-status: %v\n%s", err, out)
	}
	var st agentState
	if err := json.NewDecoder(strings.NewReader(out[start:])).Decode(&st); err != nil {
		t.Fatalf("node hook agent-status: %v\n%s", err, out)
	}
	return st
}

// agentCertificate matches the line of chalkctl status for the agent's own certificate.
var agentCertificate = regexp.MustCompile(`(?m)^  agent +expires `)

// tokenDigest returns the start of the SHA-256 of the test secrets' chalktestToken in hex, like the
// hook material-digest does.
func tokenDigest(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile(os.Getenv("CHALKLAB_SECRETS"))
	if err != nil {
		t.Fatal(err)
	}
	var secrets struct {
		Materials map[string]struct {
			Current struct {
				Value []byte `json:"value"`
			} `json:"current"`
		} `json:"materials"`
	}
	if err := json.Unmarshal(data, &secrets); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(secrets.Materials["chalktestToken"].Current.Value)
	return hex.EncodeToString(sum[:8])
}

// installFromRegistry installs an image from a registry in place on n, a node in maintenance mode,
// as chalklab. It uses the SDK, like a Cluster API provider does, and the documents that the
// cluster files have for chalklab. It first resolves ref to its digest with the default keychain.
//
// The test reads the image in its own process, at the address from which the node pulls it. Like
// chalkctl, the host only reaches this address with reg as its HTTP proxy. Setting HTTP_PROXY has
// no effect here, because net/http reads the proxy variables once per process, and did so before
// publish set them.
func installFromRegistry(t *testing.T, n *node, reg *imageRegistry, fleetFile, ref string) {
	t.Helper()
	ctx := context.Background()
	tr := remote.DefaultTransport.(*http.Transport)
	proxy := tr.Proxy
	tr.Proxy = http.ProxyURL(&url.URL{Scheme: "http", Host: reg.host})
	t.Cleanup(func() { tr.Proxy = proxy })
	waitForChalkd(t, n, 5*time.Minute)
	a, err := ociimage.Read(ctx, ref, nil)
	if err != nil {
		t.Fatal(err)
	}
	docs, err := fleet.Load(ctx, fleetFile, fleet.Options{})
	if err != nil {
		t.Fatal(err)
	}
	c, err := docs.NodeCluster("chalklab")
	if err != nil {
		t.Fatal(err)
	}
	nc, err := c.Node("chalklab")
	if err != nil {
		t.Fatal(err)
	}
	secrets, err := readSecrets()
	if err != nil {
		t.Fatal(err)
	}
	cert, err := sdk.AdminCertificate(secrets, "e2e", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	conn, _, _, err := sdk.DialMaintenance(ctx, n.Addr, sdk.Trust{Insecure: true, ClientCertificates: []tls.Certificate{*cert}})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := sdk.Install(ctx, conn, sdk.InstallRequest{Node: "chalklab", Documents: nc.Documents, Secrets: secrets, Image: a.Reference}); err != nil {
		t.Fatal(err)
	}
}

// fleetConfig matches the line of chalkctl status for a node that runs the config of the given
// cluster files.
var fleetConfig = regexp.MustCompile(`(?m)^config [0-9a-f]{64} \(the cluster files'\)$`)

// runsConfig matches the line of chalkctl config apply for a node that runs the delivered config,
// and captures the config's version.
var runsConfig = regexp.MustCompile(`(?m)^chalklab runs config ([0-9a-f]{64})$`)

// bothImagesDocs writes a cluster file next to path that gives chalklab a config without the
// Farewell and with another Greeting message, and returns its path. The test image and the upgrade
// image both accept this config.
func bothImagesDocs(t *testing.T, path string) string {
	t.Helper()
	dir := filepath.Dir(path)
	greeting := "apiVersion: greeting.example.org/v1alpha1\nkind: Greeting\nmetadata: {name: hello}\nspec: {message: hello both, token: {secretRef: {name: greeting, key: token}}}\n"
	if err := os.WriteFile(filepath.Join(dir, "nodes/chalklab/greeting-both.yaml"), []byte(greeting), 0o644); err != nil {
		t.Fatal(err)
	}
	return deriveDocs(t, path, "upgrade-both.yaml", "nodes/chalklab/greeting.yaml, nodes/chalklab/farewell.yaml", "nodes/chalklab/greeting-both.yaml")
}

// pendingHeld matches the line of chalkctl config apply for a node that stored the config as
// pending, and captures the config's version.
var pendingHeld = regexp.MustCompile(`(?m)^chalklab holds config ([0-9a-f]{64}) pending, unchecked; the next upgrade checks it against its image$`)

// deriveDocs copies the cluster files base to the file out next to it, replaces each pair of old
// and new text once, and returns the new path.
func deriveDocs(t *testing.T, base, out string, pairs ...string) string {
	t.Helper()
	data, err := os.ReadFile(base)
	if err != nil {
		t.Fatal(err)
	}
	inv := string(data)
	for i := 0; i+1 < len(pairs); i += 2 {
		inv = replaceOnce(t, inv, pairs[i], pairs[i+1])
	}
	path := filepath.Join(filepath.Dir(base), out)
	if err := os.WriteFile(path, []byte(inv), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// replaceOnce replaces the only occurrence of old in s. The test fails if there is not exactly one.
func replaceOnce(t *testing.T, s, old, new string) string {
	t.Helper()
	if strings.Count(s, old) != 1 {
		t.Fatalf("%q is not once in:\n%s", old, s)
	}
	return strings.Replace(s, old, new, 1)
}

// ociDocs tells publish how to derive cluster files with an image in the registry from the
// fixtures' cluster files.
type ociDocs struct {
	// base is the short name of the fixtures' cluster files in fleetFiles. out is the file that
	// publish writes next to it.
	base, out string
	// directory is the image directory in the cluster files that is replaced by the image in the
	// registry. The image is pushed to repo:v1.
	directory, repo string
	// files is the last file in the node's list. publish adds registry after it, the file to which
	// it writes the Registry and its Secret. Both paths are relative to the cluster files.
	files, registry string
	// mirror is the registry host in the image's reference. The node only reaches it through a
	// Mirror whose endpoint is the registry. If it is empty, the reference has the registry itself.
	mirror string
}

// mirroredGuest is a registry host without a guest forward, so a node only reaches its images
// through a Mirror. chalkctl on the host reaches it through the proxy, like registryGuest.
const mirroredGuest = "10.0.2.101:5000"

// publish pushes the image directory to the registry and writes the cluster files that o describes.
// It returns their path and the digests of the image's store and boot-loader layers.
//
// The node gets a Registry with the registry's credentials, which allows plain HTTP. If o.mirror is
// set, it also gets a Mirror of that host with the registry as its endpoint.
//
// The host has no route to 10.0.2.100. chalkctl therefore uses the registry itself as its HTTP
// proxy. It reads through the Mirror like the node does, and authenticates with a docker config.
func publish(t *testing.T, reg *imageRegistry, imageDir string, o ociDocs) (string, map[types.MediaType]string) {
	t.Helper()
	img, closeImage, err := ociimage.FromDirectory(context.Background(), imageDir)
	if err != nil {
		t.Fatal(err)
	}
	defer closeImage()
	reg.push(t, img, o.repo, "v1")
	layers := map[types.MediaType]string{}
	for _, mt := range []types.MediaType{ociimage.StoreType, ociimage.BootLoaderType} {
		l, err := ociimage.Layer(img, mt)
		if err != nil {
			t.Fatal(err)
		}
		d, err := l.Digest()
		if err != nil {
			t.Fatal(err)
		}
		layers[mt] = d.String()
	}
	host := registryGuest
	if o.mirror != "" {
		host = o.mirror
	}
	docker := t.TempDir()
	auth := base64.StdEncoding.EncodeToString([]byte("e2e:" + reg.password))
	auths := `"` + host + `": {"auth": "` + auth + `"}`
	if o.mirror != "" {
		// chalkctl reads through the Mirror like the node does. It authenticates to the endpoint
		// with the keychain, because the Registry's password is in a Secret.
		auths += `, "` + registryGuest + `": {"auth": "` + auth + `"}`
	}
	if err := os.WriteFile(filepath.Join(docker, "config.json"), []byte(`{"auths": {`+auths+`}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DOCKER_CONFIG", docker)
	t.Setenv("HTTP_PROXY", "http://"+reg.host)
	registryDocs := `apiVersion: oci.chalkos.dev/v1alpha1
kind: Registry
metadata: {name: e2e}
spec: {host: "` + registryGuest + `", insecure: true, username: e2e, password: {secretRef: {name: registry, key: password}}}
---
apiVersion: chalkos.dev/v1alpha1
kind: Secret
metadata: {name: registry}
spec: {data: {password: "` + reg.password + `"}}
`
	if o.mirror != "" {
		registryDocs += "---\napiVersion: oci.chalkos.dev/v1alpha1\nkind: Mirror\nmetadata: {name: e2e}\nspec: {registry: \"" + o.mirror + "\", endpoints: [\"http://" + registryGuest + "\"]}\n"
	}
	base := fleetPath(o.base)
	dir := filepath.Dir(base)
	if err := os.WriteFile(filepath.Join(dir, o.registry), []byte(registryDocs), 0o644); err != nil {
		t.Fatal(err)
	}
	return deriveDocs(t, base, o.out, "{source: {directory: "+o.directory+"}}", `{source: {oci: "`+host+"/"+o.repo+`:v1"}}`, o.files+"]", o.files+", "+o.registry+"]"), layers
}

// moduleDisk writes the kernel module CHALKLAB_OUTSIDE_MODULE, which is not part of the image, to a
// disk with the serial chalktest-module. The test image's chalktest-module-load reads it from
// there. It returns the disk and the module's size in bytes.
func moduleDisk(t *testing.T, dir string) (lab.VMDisk, int) {
	t.Helper()
	ko, err := os.ReadFile(os.Getenv("CHALKLAB_OUTSIDE_MODULE"))
	if err != nil {
		t.Fatal(err)
	}
	raw := filepath.Join(dir, "module.raw")
	if err := os.WriteFile(raw, append(ko, make([]byte, 512-len(ko)%512)...), 0o600); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "module.qcow2")
	if err := lab.CreateOverlay(context.Background(), raw, path, "1M"); err != nil {
		t.Fatal(err)
	}
	return lab.VMDisk{Path: path, Serial: "chalktest-module"}, len(ko)
}

// moduleOutsideRE matches the fact of chalktest-module-load: whether the kernel loaded the module
// from outside the image, and whether IPE's audit record has the denial.
var moduleOutsideRE = regexp.MustCompile(`CHALKTEST module_outside=(\S+)(?: module_outside_ipe=(\d))?`)

// modulePolicy checks that IPE refuses to load the module from outside the image, even for root on
// the host, and that chalkctl status shows the policy as enforced. Every boot tries to load it
// once, including the one in maintenance mode.
func modulePolicy(t *testing.T, n *node) {
	t.Helper()
	// The console may already have printed the fact, so search its log from the start.
	var m []string
	waitFor(t, 3*time.Minute, "the node's attempt to load the module from outside the image", func() error {
		log, err := os.ReadFile(n.VM.Config.ConsolePath())
		if err != nil {
			return err
		}
		if m = moduleOutsideRE.FindStringSubmatch(string(log)); m == nil {
			return errors.New("no fact on the console yet")
		}
		return nil
	})
	if m[1] != "refused" || m[2] != "1" {
		t.Errorf("the kernel did not refuse the module from outside the image through IPE: %s", m[0])
	}
	if out, err := chalkctl(t, n, "base", "status", "chalklab"); err != nil || !strings.Contains(out, "module policy: enforced") {
		t.Errorf("status of chalklab: %v\n%s", err, out)
	}
}
