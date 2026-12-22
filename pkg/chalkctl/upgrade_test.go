package chalkctl

import (
	"bytes"
	"cmp"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	nodev1 "github.com/chalkos-dev/chalkos/pkg/api/node/v1"
	"github.com/chalkos-dev/chalkos/pkg/api/node/v1/nodev1connect"
	"github.com/chalkos-dev/chalkos/pkg/chalkctl/contexts"
	ctlflavor "github.com/chalkos-dev/chalkos/pkg/chalkctl/flavor"
	"github.com/chalkos-dev/chalkos/pkg/chalkd"
	"github.com/chalkos-dev/chalkos/pkg/chalkd/rpc"
	"github.com/chalkos-dev/chalkos/pkg/cli"
	"github.com/chalkos-dev/chalkos/pkg/client"
	"github.com/chalkos-dev/chalkos/pkg/clustersecrets"
	"github.com/chalkos-dev/chalkos/pkg/clustersecrets/secretstest"
	"github.com/chalkos-dev/chalkos/pkg/config"
	"github.com/chalkos-dev/chalkos/pkg/fleet"
	"github.com/chalkos-dev/chalkos/pkg/golden"
	"github.com/chalkos-dev/chalkos/pkg/image/imagetest"
	"github.com/chalkos-dev/chalkos/pkg/installstate"
	"github.com/chalkos-dev/chalkos/pkg/materials"
	"github.com/chalkos-dev/chalkos/pkg/ociimage"
	"github.com/chalkos-dev/chalkos/pkg/ociimage/ocitest"
	"github.com/chalkos-dev/chalkos/pkg/pki"
	"github.com/chalkos-dev/chalkos/pkg/poll"
	"github.com/chalkos-dev/chalkos/pkg/reason"
	"github.com/chalkos-dev/chalkos/pkg/schema"
	"github.com/chalkos-dev/chalkos/pkg/schema/schematest"
	"github.com/chalkos-dev/chalkos/pkg/sdk/engine"
	sdkflavor "github.com/chalkos-dev/chalkos/pkg/sdk/flavor"
	"github.com/chalkos-dev/chalkos/pkg/sdk/sdktest"
	"github.com/chalkos-dev/chalkos/pkg/statusview"
)

// testUpgradeImage builds a metal disk image called imageName with the layout of chalkos images. It
// has an ESP with systemd-boot and the UKI, the store's hash tree, and the store, all described by
// repart-output.json.
//
// The label seeds the store, so images with different labels or names have different root hashes.
// The fake nodes identify the image they run by that hash.
func testUpgradeImage(t *testing.T, imageName, label string) string {
	t.Helper()
	return testImageOf(t, imageName, "metal", label, 512, nil)
}

// testImageNames maps the root hashes of the test images to their names.
var testImageNames sync.Map

// rootOf returns the root hash of a test image's store from the metadata.json in its directory.
func rootOf(t *testing.T, dir string) []byte {
	t.Helper()
	md, err := schema.ReadMetadata(dir)
	if err != nil {
		t.Fatal(err)
	}
	root, err := hex.DecodeString(md.RootHash)
	if err != nil {
		t.Fatal(err)
	}
	return root
}

// shortOf returns the name chalkctl prints for a test image, which has no revision or tag.
func shortOf(t *testing.T, dir string) string {
	t.Helper()
	return statusview.ImageName(rootOf(t, dir), "", "")
}

// testImageOf builds a test image. The UKI's os-release has the values of chalkos's images and an
// empty IMAGE_VERSION. If edit is not nil, it can change them.
func testImageOf(t *testing.T, imageName, platform, label string, blockSize int, edit func(osRelease map[string]string)) string {
	t.Helper()
	imgDir := filepath.Join(t.TempDir(), "image")
	root := imagetest.Write(t, imgDir, imagetest.Image{Name: imageName, Platform: platform, Seed: label, BlockSize: blockSize, Edit: edit})
	testImageNames.Store(string(root), label)
	// Write the contract that chalkctl checks a node's config against, and the metadata with the
	// image's root hash. The upgrade lab's images cp-*, w-* and all-* have the chalktest flavor.
	schematest.Copy(t, filepath.Join(imgDir, "schemas"), sdktest.Schemas...)
	flavor := ""
	if flavored(imageName) {
		flavor = secretstest.Flavor
	}
	writeFile(t, filepath.Join(imgDir, "metadata.json"), fmt.Sprintf(`{"schemaVersion": 0, "id": "chalkos", "name": %q, "platform": %q, "flavor": %q, "rootHash": %q, "kinds": []}`,
		imageName, platform, flavor, hex.EncodeToString(root)))
	return imgDir
}

// upgradeFake answers chalkctl upgrade like chalkd. It keeps the state of the node's disk and
// cluster in memory: the image it runs, an image staged beside it, an image it fell back from, and
// whether its flavor holds it. Images are stored as their test name and root hash.
type upgradeFake struct {
	nodev1connect.UnimplementedNodeServiceHandler
	lab                       *upgradeLab
	name, imageName, platform string
	// cert is the certificate the node serves.
	cert *chalkd.NodeCertificate
	// certStatus is the node certificate that Status reports. If nil, none is reported and no run
	// renews it.
	certStatus *nodev1.CertificateStatus
	// flavor is the flavor of the running image, as reported by Info.
	flavor string

	mu sync.Mutex
	// fence is the last token the node accepted, or nil if there was none.
	fence                 *nodev1.Fence
	image, staged, failed string
	// root, stagedRoot and failedRoot are the root hashes of image, staged and failed. generation
	// is the generation of the boot entry that image was booted from.
	root, stagedRoot, failedRoot []byte
	generation                   uint64
	// active is set if the staged image boots next. Otherwise it waits for ActivateImage, and a
	// reboot boots the running image again.
	active bool
	// boots counts the node's reboots and is part of its boot ID.
	boots int
	// config is the config the node runs, and stagedConfig is the one stored for the staged image.
	// Both are kept as delivered.
	config, stagedConfig string
	// pending is the config kept for the node's next upgrade, or empty. config apply --staged
	// stores it if no image is staged.
	pending string
	// secret is the fallback secret from the last upgrade.
	secret string
	// stagedStoreSize and stagedVeritySize are the sizes in bytes of the staged store and hash
	// tree.
	stagedStoreSize, stagedVeritySize uint64
	// rebooting makes the node unreachable, as during a reboot.
	rebooting bool
	// rebootIn counts the requests until a requested reboot happens. The node still answers the
	// first request, like chalkd until the reboot stops it. The second request fails, and the node
	// boots.
	rebootIn int
	// alreadyStaged makes the node answer an upgrade as if the image was staged already, although
	// its status did not say so. This happens if another run stages the image in between.
	alreadyStaged bool
	// keepPending makes the node keep its pending config during an upgrade. A real node does this
	// if the upgrade stages the known-good image that a rollback left with the config it last ran.
	keepPending bool
	// header is the header of the last upgrade.
	header *nodev1.UpgradeHeader
	// previous, previousRoot and previousConfig describe the image that an upgrade replaced and its
	// config. The node can roll back to it.
	previous       string
	previousRoot   []byte
	previousConfig string
	// rolledBackTo is the root hash of the image from the last rollback, as recorded by chalkd. An
	// upgrade that stages an image clears it.
	rolledBackTo []byte
	// trial is the config on trial in the node's status, or nil. trialPrevious is the config that
	// rolling it back restores.
	trial         *nodev1.ConfigTrial
	trialPrevious string
	// materials are the materials reported in the node's status, or nil if it has none.
	materials *nodev1.MaterialsStatus
}

// upgradeLab is a cluster of fake nodes.
type upgradeLab struct {
	t  *testing.T
	ta *testApp
	// schemas are the fixture schemas in the nodes' contracts.
	schemas map[string][]byte
	// declarations are the materials that the lab's flavored images declare, as the secrets.json in
	// their contracts. If nil, they declare none.
	declarations []byte
	nodes        map[string]*upgradeFake
	addrs        map[string]string
	// fleetFile is the path of the lab's cluster files, once useFleet has written them.
	fleetFile string

	mu sync.Mutex
	// events records the requests to the nodes, in order.
	events []string
	// unhealthy lists images that never become healthy. Nodes that boot one fall back.
	unhealthy map[string]bool
	// sick maps an image to the reason why its boots are not healthy, as found by a node's own
	// check. The boot loader does not count these boots, so the nodes do not fall back.
	sick map[string]string
	// settling makes the nodes report that they are still starting, so an unhealthy boot may still
	// become healthy.
	settling bool
	// flaky is how many health checks, on any node, first report a settled but unhealthy boot. This
	// happens if a service answers late. After that the checks report the normal result.
	flaky int
	// unblessed makes the nodes report their boots as not blessed yet, as before chalkd has found
	// them healthy.
	unblessed bool
	// noBootID makes the nodes report no boot ID, like a chalkd that cannot read it.
	noBootID bool
	// hangHealth makes status requests that check the boot's health hang, like a chalkd whose
	// flavor hangs.
	hangHealth bool
	// healthChecked maps each node to the IDs of the boots whose health was checked, in order.
	healthChecked map[string][]string
	// held contains the nodes that the chalktest flavor holds. The value is true if a run held the
	// node.
	held map[string]bool
	// refuseUpgrade is a node that refuses its next upgrade, as if the transfer broke.
	refuseUpgrade string
	// refuseActivate is a node that refuses its next activation, as if Secure Boot would refuse the
	// staged UKI.
	refuseActivate string
	// activateLost is a node whose next activation returns an error although the image boots next.
	// This happens if syncing the ESP fails after the rename.
	activateLost string
	// takeOver makes another executor take over a node just before its next change of a given kind,
	// for example "w1 activate". It raises the node's fence to generation 100 of the cluster.
	// takenOver is that node, which then refuses every change with an older token, like chalkd.
	takeOver, takenOver string
	// refuseReboot is a node that refuses its next reboot, as while another change is running.
	refuseReboot string
	// refuseRollback is a node that refuses its next rollback, as if its UKI could not be renamed.
	refuseRollback string
	// uncountedRollback makes the nodes stage a rollback's image without a boot counter. chalkd
	// does this if the running boot was not found healthy.
	uncountedRollback bool
	// notReady contains the nodes that the chalktest flavor does not find ready.
	notReady map[string]bool
	// configDenied makes the nodes refuse GetConfig, as they do for roles below admin.
	configDenied bool
	// configErrs maps nodes to the error their GetConfig returns.
	configErrs map[string]error
	// configAsked counts the GetConfig calls of each node.
	configAsked map[string]int
	// refuseConfig is a node that refuses its next delivery of config.
	refuseConfig string
	// dropAfterDelivery maps a node to the number of calls it does not answer after its next
	// delivery of config, as if the config restarted its network.
	dropAfterDelivery map[string]int
	// unreachable maps a node to the number of calls it still leaves unanswered.
	unreachable map[string]int
	// hangAfterDelivery is a node on which the chalktest flavor's check hangs after a delivery of
	// config, until the caller gives up. This simulates a flavor's service that does not answer.
	hangAfterDelivery string
	// hanging is the node whose check hangs now.
	hanging string
	// flavorFails contains the nodes on which the chalktest flavor's checks fail, as if its service
	// did not answer.
	flavorFails map[string]bool
	// releaseAfter maps a node to another node that must be held before the first is released,
	// waiting a minute at most. The nodes of a batch then overlap, however late one of them starts.
	releaseAfter map[string]string
}

// asked returns how often each node's config was requested.
func (l *upgradeLab) asked() map[string]int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return maps.Clone(l.configAsked)
}

func (l *upgradeLab) record(format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.events = append(l.events, fmt.Sprintf(format, args...))
}

// awaitHeld waits until the node in releaseAfter[node] has been held, a minute at most. If the wait
// runs out, the nodes of the batch were not upgraded together, and it logs that.
func (l *upgradeLab) awaitHeld(node string) {
	if poll.Until(context.Background(), "", time.Minute, 5*time.Millisecond, func(context.Context) error {
		l.mu.Lock()
		defer l.mu.Unlock()
		if other := l.releaseAfter[node]; other != "" && !slices.Contains(l.events, other+" hold") {
			return errors.New("not held")
		}
		return nil
	}) == nil {
		return
	}
	l.mu.Lock()
	other := l.releaseAfter[node]
	l.mu.Unlock()
	l.t.Logf("released %s after waiting a minute for %s to be held, which upgrades in the same batch", node, other)
}

func (l *upgradeLab) takeEvents() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	events := l.events
	l.events = nil
	return events
}

func (n *upgradeFake) down() error {
	n.mu.Lock()
	rebooting, boot := n.rebooting, n.rebootIn == 1
	if n.rebootIn > 0 {
		n.rebootIn--
	}
	n.mu.Unlock()
	if boot {
		n.boot()
		rebooting = true
	}
	if rebooting {
		return connect.NewError(connect.CodeUnavailable, "the node reboots")
	}
	n.lab.mu.Lock()
	defer n.lab.mu.Unlock()
	if n.lab.unreachable[n.name] > 0 {
		n.lab.unreachable[n.name]--
		return connect.NewError(connect.CodeUnavailable, "the node restarts its network")
	}
	return nil
}

// Fence accepts every token, as if no other executor had fenced the node, and stores it for Status.
// It does not count towards rebootIn or unreachable, so those only count the command's own calls.
func (n *upgradeFake) Fence(ctx context.Context, _ *nodev1.FenceRequest) (*nodev1.FenceResponse, error) {
	info, _ := connect.CallInfoForServerContext(ctx)
	f, err := client.ParseFence(info.RequestHeader().Get(client.FenceHeader))
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err.Error())
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	n.fence = &nodev1.Fence{Cluster: f.Cluster, Generation: f.Generation, Executor: info.RequestHeader().Get(client.ExecutorHeader)}
	return &nodev1.FenceResponse{Fence: n.fence}, nil
}

func (n *upgradeFake) Info(context.Context, *nodev1.InfoRequest) (*nodev1.InfoResponse, error) {
	if err := n.down(); err != nil {
		return nil, err
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	return &nodev1.InfoResponse{NodeName: n.name, RootHash: n.root, ImageId: "chalkos", Image: n.imageName, Platform: n.platform, Flavor: n.flavor}, nil
}

func (n *upgradeFake) Status(ctx context.Context, req *nodev1.StatusRequest) (*nodev1.StatusResponse, error) {
	if err := n.down(); err != nil {
		return nil, err
	}
	n.lab.mu.Lock()
	if n.lab.hangHealth && req.GetCheckHealth() {
		n.lab.mu.Unlock()
		<-ctx.Done()
		return nil, ctx.Err()
	}
	sick, settling, noBootID, unblessed := maps.Clone(n.lab.sick), n.lab.settling, n.lab.noBootID, n.lab.unblessed
	flaky := req.GetCheckHealth() && n.lab.flaky > 0
	if flaky {
		n.lab.flaky--
	}
	n.lab.mu.Unlock()
	// The boot ID of a health check is recorded only after the node is unlocked.
	var checked string
	defer func() {
		if req.GetCheckHealth() {
			n.lab.mu.Lock()
			n.lab.healthChecked[n.name] = append(n.lab.healthChecked[n.name], checked)
			n.lab.mu.Unlock()
		}
	}()
	n.mu.Lock()
	defer n.mu.Unlock()
	st := &nodev1.StatusResponse{Boot: &nodev1.BootStatus{
		Running: &nodev1.BootImage{RootHash: n.root, Generation: n.generation},
		Entry:   fmt.Sprintf("chalkos_%d.efi", n.generation), Blessed: !unblessed,
		BootId: fmt.Sprintf("boot-%d", n.boots),
	}}
	if noBootID {
		st.Boot.BootId = ""
	}
	if req.GetCheckHealth() {
		st.Boot.Health = &nodev1.BootHealth{Healthy: sick[n.image] == "", Error: sick[n.image], Settled: !settling}
		if flaky {
			st.Boot.Health = &nodev1.BootHealth{Error: "chalktest: context deadline exceeded", Settled: true}
		}
		checked = fmt.Sprintf("boot-%d", n.boots)
	}
	// Every node has VAR.
	st.Volumes = []*nodev1.VolumeStatus{{Name: "var"}}
	if n.certStatus != nil {
		st.Certificates = []*nodev1.CertificateStatus{n.certStatus}
	}
	if n.staged != "" {
		st.Boot.Staged = &nodev1.BootImage{RootHash: n.stagedRoot, Generation: n.generation + 1}
		st.Boot.StagedState = nodev1.SlotState_SLOT_STATE_STAGED
		if n.active {
			st.Boot.StagedState = nodev1.SlotState_SLOT_STATE_ACTIVE
		}
		st.StagedConfigVersion = versionOf(n.stagedConfig)
	}
	if n.previous != "" {
		st.Boot.Previous = &nodev1.BootImage{RootHash: n.previousRoot, Generation: n.generation - 1}
	}
	if n.rolledBackTo != nil && (bytes.Equal(n.rolledBackTo, n.root) || bytes.Equal(n.rolledBackTo, n.stagedRoot)) {
		st.Boot.Rollback = &nodev1.BootImage{RootHash: n.rolledBackTo}
	}
	if n.failed != "" {
		st.Boot.Failed = &nodev1.BootImage{RootHash: n.failedRoot, Generation: n.generation + 1}
	}
	st.ConfigVersion = versionOf(n.config)
	st.Materials = n.materials
	st.Trial = n.trial
	st.Fence = n.fence
	if n.pending != "" {
		st.PendingConfig = &nodev1.PendingConfig{Version: versionOf(n.pending), Since: timestamppb.New(pendingSince)}
	}
	if n.failed != "" {
		st.Boot.Journal = []string{"chalkd: not healthy yet: units failed: broken.service"}
	}
	return st, nil
}

// fenced refuses a change of the node once another executor has taken it over, like chalkd refuses
// an outdated token. The takeover happens here if takeOver matches change.
func (n *upgradeFake) fenced(ctx context.Context, change string) error {
	n.lab.mu.Lock()
	if n.lab.takeOver == n.name+" "+change {
		n.lab.takeOver, n.lab.takenOver = "", n.name
	}
	taken := n.lab.takenOver == n.name
	n.lab.mu.Unlock()
	if !taken {
		return nil
	}
	info, _ := connect.CallInfoForServerContext(ctx)
	f, err := client.ParseFence(info.RequestHeader().Get(client.FenceHeader))
	if err != nil {
		return connect.NewError(connect.CodeInvalidArgument, err.Error())
	}
	accepted := client.Fence{Cluster: f.Cluster, Generation: 100}
	return rpc.Codes(nil).Error(rpc.ReasonWith(connect.CodeFailedPrecondition, reason.StaleFence, map[string]string{"fence": f.String(), "accepted": accepted.String(), "acceptedAt": "12:00:00"},
		"fence %s is older than %s, which %s accepted at 12:00:00", f, accepted, n.name))
}

func (n *upgradeFake) Upgrade(ctx context.Context, stream nodev1connect.NodeServiceUpgradeServerStream) (*nodev1.UpgradeResponse, error) {
	if err := n.down(); err != nil {
		return nil, err
	}
	if err := n.fenced(ctx, "upgrade"); err != nil {
		return nil, err
	}
	first, err := stream.Receive()
	if errors.Is(err, io.EOF) {
		return nil, connect.NewError(connect.CodeInvalidArgument, "no header")
	} else if err != nil {
		return nil, err
	}
	header := first.GetHeader()
	if header.GetConfig() != "" || header.GetFallbackSecret() != "" {
		if err := needsAdmin(ctx, "Upgrade with config or a fallback secret"); err != nil {
			return nil, err
		}
	}
	h := header.GetImage()
	var received uint64
	for {
		msg, err := stream.Receive()
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return nil, err
		}
		received += uint64(len(msg.GetChunk().GetData()))
	}
	if ref := header.GetSource().GetOci().GetReference(); ref != "" {
		if received != 0 {
			return nil, connect.NewError(connect.CodeInvalidArgument, "an upgrade that pulls its image carries no chunks")
		}
		n.lab.record("%s pull %s", n.name, ref)
		received = h.Store.Size + h.HashTree.Size + h.Uki.Size
	}
	n.lab.record("%s upgrade", n.name)
	n.lab.mu.Lock()
	refuse := n.lab.refuseUpgrade == n.name
	if refuse {
		n.lab.refuseUpgrade = ""
	}
	n.lab.mu.Unlock()
	if refuse {
		return nil, connect.NewError(connect.CodeFailedPrecondition, "upgrade: receive the store: unexpected EOF")
	}
	if h.BootLoader != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, "an upgrade leaves the boot loader as it is")
	}
	if want := h.Store.Size + h.HashTree.Size + h.Uki.Size; received != want || h.Platform != n.platform {
		return nil, connect.Errorf(connect.CodeFailedPrecondition, "received %d bytes of %d for %s", received, want, h.Platform)
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if bytes.Equal(h.RootHash, n.root) {
		return &nodev1.UpgradeResponse{AlreadyInstalled: true, Pending: n.pendingOutcome(nodev1.PendingFate_PENDING_FATE_KEPT)}, nil
	}
	name, _ := testImageNames.Load(string(h.RootHash))
	// If the same image is staged again, it stays active. A different image is activated unless the
	// upgrade stops at staging.
	n.active = n.active && bytes.Equal(n.stagedRoot, h.RootHash) || !header.GetStageOnly()
	n.staged, n.stagedRoot, n.failed, n.failedRoot = name.(string), h.RootHash, "", nil
	n.previous, n.previousRoot, n.previousConfig, n.rolledBackTo = "", nil, "", nil
	// If the upgrade has no config, the image gets the pending config. In both cases the node
	// normally drops the pending config and reports what happened to it.
	n.stagedConfig, n.secret = cmp.Or(header.GetConfig(), n.pending), header.GetFallbackSecret()
	fate := nodev1.PendingFate_PENDING_FATE_TAKEN
	switch {
	case n.keepPending:
		fate = nodev1.PendingFate_PENDING_FATE_KEPT
	case header.GetConfig() != "":
		fate = nodev1.PendingFate_PENDING_FATE_REPLACED
	}
	pending := n.pendingOutcome(fate)
	if !n.keepPending {
		n.pending = ""
	}
	n.stagedStoreSize, n.stagedVeritySize = h.Store.Size, h.HashTree.Size
	n.header = header
	resp := &nodev1.UpgradeResponse{AlreadyStaged: n.alreadyStaged, Entry: n.entry(), Active: n.active, Pending: pending}
	return resp, nil
}

// entry returns the file name of the staged image's UKI, which depends on whether the image is
// active.
func (n *upgradeFake) entry() string {
	if n.active {
		return fmt.Sprintf("chalkos_%d+3.efi", n.generation+1)
	}
	return fmt.Sprintf(".staged-chalkos_%d.efi", n.generation+1)
}

// ActivateImage makes the staged image boot next, for which chalkd renames its UKI.
func (n *upgradeFake) ActivateImage(ctx context.Context, req *nodev1.ActivateImageRequest) (*nodev1.ActivateImageResponse, error) {
	if err := n.down(); err != nil {
		return nil, err
	}
	if err := n.fenced(ctx, "activate"); err != nil {
		return nil, err
	}
	n.lab.record("%s activate", n.name)
	n.lab.mu.Lock()
	refuse := n.lab.refuseActivate == n.name
	if refuse {
		n.lab.refuseActivate = ""
	}
	lost := n.lab.activateLost == n.name
	if lost {
		n.lab.activateLost = ""
	}
	n.lab.mu.Unlock()
	n.mu.Lock()
	defer n.mu.Unlock()
	switch {
	case refuse:
		return nil, connect.NewError(connect.CodeFailedPrecondition, "activate: Secure Boot would refuse the UKI")
	case bytes.Equal(req.RootHash, n.root):
		return &nodev1.ActivateImageResponse{AlreadyInstalled: true}, nil
	case n.staged == "":
		return nil, connect.NewError(connect.CodeFailedPrecondition, "activate: no image is staged in the inactive slot")
	case !bytes.Equal(req.RootHash, n.stagedRoot):
		return nil, connect.Errorf(connect.CodeFailedPrecondition, "activate: the image staged in the inactive slot is %x, not %x", n.stagedRoot, req.RootHash)
	case n.active:
		return &nodev1.ActivateImageResponse{AlreadyActive: true, Entry: n.entry()}, nil
	}
	n.active = true
	if lost {
		return nil, connect.NewError(connect.CodeInternal, "activate: sync the ESP: input/output error")
	}
	return &nodev1.ActivateImageResponse{Entry: n.entry()}, nil
}

// pendingOutcome returns what an upgrade reports about the pending config, or nil if there is none.
func (n *upgradeFake) pendingOutcome(fate nodev1.PendingFate) *nodev1.PendingOutcome {
	if n.pending == "" {
		return nil
	}
	return &nodev1.PendingOutcome{Version: versionOf(n.pending), Fate: fate}
}

// Reboot schedules the reboot. The node boots when its second request after this one fails, see
// rebootIn.
func (n *upgradeFake) Reboot(ctx context.Context, _ *nodev1.RebootRequest) (*nodev1.RebootResponse, error) {
	if err := n.down(); err != nil {
		return nil, err
	}
	if err := n.fenced(ctx, "reboot"); err != nil {
		return nil, err
	}
	n.lab.mu.Lock()
	refused := n.lab.refuseReboot == n.name
	if refused {
		n.lab.refuseReboot = ""
	}
	n.lab.mu.Unlock()
	if refused {
		return nil, connect.NewError(connect.CodeAborted, "an upgrade is running; reboot once it ended")
	}
	n.lab.record("%s reboot", n.name)
	n.mu.Lock()
	defer n.mu.Unlock()
	n.rebootIn = 2
	return &nodev1.RebootResponse{}, nil
}

// boot boots the staged image if it is active, or else the running image again. If the staged image
// is unhealthy in the lab, the node falls back to the running one.
func (n *upgradeFake) boot() {
	n.mu.Lock()
	staged := n.staged
	n.mu.Unlock()
	n.lab.mu.Lock()
	unhealthy := n.lab.unhealthy[staged]
	n.lab.mu.Unlock()
	n.mu.Lock()
	defer n.mu.Unlock()
	n.boots++
	switch {
	case n.staged == "" || !n.active:
	case unhealthy:
		n.failed, n.failedRoot, n.staged, n.stagedRoot, n.active = n.staged, n.stagedRoot, "", nil, false
	default:
		n.previous, n.previousRoot, n.previousConfig = n.image, n.root, n.config
		n.image, n.root, n.staged, n.stagedRoot, n.active = n.staged, n.stagedRoot, "", nil, false
		n.config, n.stagedConfig = n.stagedConfig, ""
		n.generation++
	}
}

// RollbackImage stages the image that an upgrade replaced and records the rollback, like chalkd.
func (n *upgradeFake) RollbackImage(_ context.Context, req *nodev1.RollbackImageRequest) (*nodev1.RollbackImageResponse, error) {
	if err := n.down(); err != nil {
		return nil, err
	}
	n.lab.record("%s rollback", n.name)
	n.lab.mu.Lock()
	refuse := n.lab.refuseRollback == n.name
	if refuse {
		n.lab.refuseRollback = ""
	}
	entry := "chalkos_%d+3.efi"
	if n.lab.uncountedRollback {
		entry = "chalkos_%d.efi"
	}
	n.lab.mu.Unlock()
	if refuse {
		return nil, connect.NewError(connect.CodeFailedPrecondition, "roll back: name the UKI chalkos_3+3.efi: input/output error")
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	switch {
	case bytes.Equal(req.RootHash, n.root):
		return &nodev1.RollbackImageResponse{AlreadyInstalled: true}, nil
	case n.previous == "" || !bytes.Equal(req.RootHash, n.previousRoot):
		return nil, connect.NewError(connect.CodeFailedPrecondition, "roll back: the node keeps no image it ran before to roll back to")
	}
	n.staged, n.stagedRoot, n.stagedConfig, n.active = n.previous, n.previousRoot, n.previousConfig, true
	n.previous, n.previousRoot, n.previousConfig = "", nil, ""
	n.rolledBackTo = req.RootHash
	return &nodev1.RollbackImageResponse{Entry: fmt.Sprintf(entry, n.generation+1)}, nil
}

// fakeRoleKey is the context key for the role granted by the client certificate of a request to a
// fake node.
type fakeRoleKey struct{}

// withRoles adds the role of the client certificate to each request's context. Like chalkd, it
// takes the role from the certificate's Organization.
func withRoles(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var role pki.Role
		if r.TLS != nil && len(r.TLS.PeerCertificates) > 0 {
			role, _ = pki.RoleOf(r.TLS.PeerCertificates[0])
		}
		h.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), fakeRoleKey{}, role)))
	})
}

// needsAdmin refuses requests without the admin role, like chalkd.
func needsAdmin(ctx context.Context, what string) error {
	if role, _ := ctx.Value(fakeRoleKey{}).(pki.Role); !role.Allows(pki.RoleAdmin) {
		return connect.Errorf(connect.CodePermissionDenied, "%s needs the admin role", what)
	}
	return nil
}

// labPlugin is chalkctl's plugin for the chalktest flavor in an upgrade lab. It has the chalktest
// roles and a policy whose hooks act on the lab:
//
//   - Before a member's reboot, a run holds it through a coordinator. It then waits until the
//     member is ready and releases it.
//   - A trial waits until its node is ready.
//   - The policy's constraint orders deliveries that change the release in the cluster's Endpoint
//     release.
type labPlugin struct{ l *upgradeLab }

func (p labPlugin) Flavor() sdkflavor.Flavor { return labFlavor{l: p.l} }

// labFlavor is the SDK flavor of labPlugin.
type labFlavor struct {
	chalktestFlavor
	l *upgradeLab
}

var _ engine.Orchestrated = labFlavor{}

func (f labFlavor) Policy(engine.PolicyParams) engine.Policy { return labPolicy(f) }

// DeclaredRole returns the chalktest role of a node in the cluster files. A partial cluster
// declares no roles.
func (f labFlavor) DeclaredRole(c sdkflavor.Cluster, node string) (sdkflavor.Role, error) {
	if c.Partial() {
		return sdkflavor.Role{}, nil
	}
	return f.chalktestFlavor.DeclaredRole(c, node)
}

// ObservedRole returns the chalktest role as read through the flavor's service. It fails while the
// lab simulates a service that does not answer.
func (f labFlavor) ObservedRole(ctx context.Context, conn *client.Conn) (sdkflavor.Role, error) {
	info, err := conn.Info(ctx, &nodev1.InfoRequest{})
	if err != nil {
		return sdkflavor.Role{}, err
	}
	f.l.mu.Lock()
	fails := f.l.flavorFails[info.GetNodeName()]
	f.l.mu.Unlock()
	if fails {
		return sdkflavor.Role{}, connect.NewError(connect.CodeUnavailable, "the chalktest service does not answer")
	}
	return f.chalktestFlavor.ObservedRole(ctx, conn)
}

// labPolicy is what the lab's chalktest flavor contributes to a run.
type labPolicy struct {
	chalktestFlavor
	l *upgradeLab
}

func (labPolicy) Flavor() string { return secretstest.Flavor }

func (p labPolicy) Constraints() []engine.Constraint { return []engine.Constraint{releaseOrder(p)} }

func (labPolicy) NoCoordinator(name string) error {
	return fmt.Errorf("%s is held through a coordinator, but the cluster has none to ask; pass --file, or give a coordinator's address with --address", name)
}

func member(r sdkflavor.Role) bool { return r.Member }

func (p labPolicy) Phase(ph engine.Phase) engine.PhaseSpec {
	switch ph {
	case engine.BeforeReboot:
		return engine.PhaseSpec{Actions: []engine.Hook{{Name: "hold", When: member, Run: p.hold}}}
	case engine.Ready:
		return engine.PhaseSpec{Gates: []engine.Hook{{Name: "ready", When: member, Run: p.ready}}}
	case engine.AfterReboot:
		return engine.PhaseSpec{Actions: []engine.Hook{{Name: "release", When: member, Completion: true, Run: p.release}}}
	case engine.Delivered:
		return engine.PhaseSpec{Gates: []engine.Hook{{Name: "ready", Run: p.ready}}}
	}
	return engine.PhaseSpec{}
}

// hold holds the node through a coordinator. A node that is already held keeps its entry.
func (p labPolicy) hold(ctx context.Context, x engine.Exec, name string) error {
	_, err := x.Via(ctx, name, func(error) bool { return true }, func(*client.Conn) error {
		p.l.record("%s hold", name)
		p.l.mu.Lock()
		defer p.l.mu.Unlock()
		if _, held := p.l.held[name]; !held {
			p.l.held[name] = true
			x.Say("%s: held", name)
		}
		return nil
	})
	return err
}

// release releases the node through a coordinator, after waiting for the node in releaseAfter to be
// held.
func (p labPolicy) release(ctx context.Context, x engine.Exec, name string) error {
	_, err := x.Via(ctx, name, func(error) bool { return true }, func(*client.Conn) error {
		p.l.awaitHeld(name)
		p.l.mu.Lock()
		defer p.l.mu.Unlock()
		// A node that an operator held stays held.
		if !p.l.held[name] {
			return nil
		}
		delete(p.l.held, name)
		p.l.events = append(p.l.events, name+" release")
		x.Say("%s: released", name)
		return nil
	})
	return err
}

// ready fails if the node's flavor hangs, does not answer, or finds the node not ready.
func (p labPolicy) ready(ctx context.Context, x engine.Exec, name string) error {
	return x.Call(ctx, name, func(*client.Conn) error {
		p.l.mu.Lock()
		hanging, fails, notReady := p.l.hanging == name, p.l.flavorFails[name], p.l.notReady[name]
		p.l.mu.Unlock()
		switch {
		case hanging:
			<-ctx.Done()
			return ctx.Err()
		case fails:
			return connect.NewError(connect.CodeUnavailable, "the chalktest service does not answer")
		case notReady:
			return errors.New("it is not ready")
		}
		return nil
	})
}

// releaseOrder is the constraint of the lab's policy. If a delivery changes the release in the
// Endpoint release, it goes to the coordinators first.
type releaseOrder labPolicy

func (releaseOrder) Name() string { return "release" }

func (releaseOrder) CheckImages(context.Context, engine.Exec, map[string][]byte) error {
	return nil
}

func (releaseOrder) CheckConfig(context.Context, engine.Exec, []string) error { return nil }

func (releaseOrder) Changes(x engine.Exec, name string, running config.Redacted) (string, error) {
	docs, err := x.Cluster().Documents(name)
	if err != nil {
		return "", err
	}
	next, now := releaseIn(docs), releaseIn(running.Documents())
	if next == "" || now == "" || next == now {
		return "", nil
	}
	return fmt.Sprintf("the release from %s to %s", now, next), nil
}

// Summary lists which nodes run which release, based on the configs of the lab's nodes.
func (o releaseOrder) Summary(context.Context, engine.Exec) []string {
	by := map[string][]string{}
	for _, name := range slices.Sorted(maps.Keys(o.l.nodes)) {
		n := o.l.nodes[name]
		n.mu.Lock()
		docs, _ := config.Parse(strings.NewReader(n.config))
		n.mu.Unlock()
		if r := releaseIn(docs); r != "" {
			by[r] = append(by[r], name)
		}
	}
	var lines []string
	for _, r := range slices.Sorted(maps.Keys(by)) {
		lines = append(lines, "release "+r+": "+strings.Join(by[r], ", "))
	}
	return lines
}

// releaseTag extracts the release from the host of the Endpoint release.
var releaseTag = regexp.MustCompile(`^release-([0-9]+)-([0-9]+)-([0-9]+)\.test$`)

// releaseIn returns the release from the Endpoint release in docs, or "" if there is none.
func releaseIn(docs []config.Document) string {
	for _, d := range docs {
		if d.Kind != "Endpoint" || d.Name != "release" {
			continue
		}
		spec, _ := d.Object["spec"].(map[string]any)
		host, _ := spec["host"].(string)
		if m := releaseTag.FindStringSubmatch(host); m != nil {
			return m[1] + "." + m[2] + "." + m[3]
		}
	}
	return ""
}

// releaseYAML returns an Endpoint release for the given release.
func releaseYAML(release string) string {
	return "apiVersion: chalkos.dev/v1alpha1\nkind: Endpoint\nmetadata: {name: release}\nspec: {addresses: [10.0.0.10], host: release-" + strings.ReplaceAll(release, ".", "-") + ".test}\n"
}

func newUpgradeLab(t *testing.T, coordinators int) *upgradeLab {
	t.Helper()
	return newUpgradeLabOf(t, coordinators, []string{"w1", "w2", "w3"}, "cp-metal", "w-metal")
}

// newUpgradeLabOf starts a fake chalkd for each node and writes cluster files for them. The nodes
// are the coordinators, starting with cp1 and running cpImage, the members, running wImage, and n1,
// running the plain image plain-metal. cpImage and wImage may be the same. chalkctl uses the lab's
// plugin for the chalktest flavor.
func newUpgradeLabOf(t *testing.T, coordinators int, members []string, cpImage, wImage string) *upgradeLab {
	t.Helper()
	ta := newTestApp(t)
	ta.pollInterval = 5 * time.Millisecond
	ta.unhealthyGrace = 200 * time.Millisecond
	var nodes []testNode
	for i := 1; i <= coordinators; i++ {
		nodes = append(nodes, testNode{fmt.Sprintf("cp%d", i), secretstest.Flavor, cpImage})
	}
	for _, w := range members {
		nodes = append(nodes, testNode{w, secretstest.Flavor, wImage})
	}
	nodes = append(nodes, testNode{"n1", "", "plain-metal"})
	l := &upgradeLab{t: t, ta: ta, schemas: schematest.Files(t, sdktest.Schemas...), nodes: map[string]*upgradeFake{}, addrs: map[string]string{}, unhealthy: map[string]bool{}, sick: map[string]string{}, held: map[string]bool{}, notReady: map[string]bool{}, healthChecked: map[string][]string{}}
	ta.setFlavors([]ctlflavor.Plugin{labPlugin{l}})
	for _, node := range nodes {
		name := node.name
		n := &upgradeFake{lab: l, name: name, imageName: node.image, platform: "metal", flavor: node.flavor, image: "0.1.0", root: bytes.Repeat([]byte{1}, 32), generation: 1}
		l.serve(t, n, ta.secrets)
		l.nodes[name] = n
	}
	l.useFleet(t, nil)
	return l
}

// serve serves the node at a new address. Its certificate comes from the node issuer in s, and it
// trusts the cluster CA in s.
func (l *upgradeLab) serve(t *testing.T, n *upgradeFake, s clustersecrets.Secrets) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "chalkd")
	cert, err := pki.IssueNode(secretstest.NodeIssuer(t, s), pki.NodeNames{CommonName: n.name, DNSNames: []string{n.name}}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(dir, installstate.NodeCertificateFile), cert.Certificate+cert.Key)
	writeFile(t, filepath.Join(dir, installstate.CAFile), s.CA.Current.Certificate)
	nc, err := chalkd.LoadNodeCertificate(dir)
	if err != nil {
		t.Fatal(err)
	}
	n.cert = nc
	mux := http.NewServeMux()
	server := connect.NewServer()
	nodev1connect.RegisterNodeServiceHandler(server, n)
	connecthttp.Mount(mux, server)
	l.addrs[n.name] = sdktest.ServeTLS(t, withRoles(mux), chalkd.TLSConfig(nc.GetCertificate, nc.ClientCAs))
}

// upgrade runs chalkctl upgrade with the image and the lab's cluster files. It passes --yes to skip
// the confirmation.
func (l *upgradeLab) upgrade(img string, args ...string) error {
	return l.run(append([]string{"upgrade", "--image", img, "--yes"}, args...)...)
}

// useFleet writes cluster files for the lab's nodes, which later runs use. Each node keeps its
// image, on metal. images maps image names to image directories.
func (l *upgradeLab) useFleet(t *testing.T, images map[string]string) {
	t.Helper()
	var nodes []testNode
	for _, name := range slices.Sorted(maps.Keys(l.nodes)) {
		n := l.nodes[name]
		nodes = append(nodes, testNode{name, n.flavor, n.imageName})
	}
	l.fleetFile = writeNodes(t, l.ta.dir, nodes, images)
}

// run runs chalkctl with the lab's cluster files and every node's address.
func (l *upgradeLab) run(args ...string) error {
	return l.ta.run(context.Background(), append(append(args, "--file", l.fleetFile), l.addressArgs()...))
}

// execute runs chalkctl like its main function, with the lab's cluster files. It returns the exit
// status and standard error.
func (l *upgradeLab) execute(args ...string) (int, string) {
	var stderr bytes.Buffer
	l.ta.app.stderr = &stderr
	root := newCommand(l.ta.app)
	root.SetArgs(l.ta.withSecrets(append(append(args, "--file", l.fleetFile), l.addressArgs()...)))
	root.SetOut(l.ta.stdout)
	root.SetErr(&stderr)
	return Execute(context.Background(), root), stderr.String()
}

// addressArgs returns the --address flags for the given nodes, or for every node if none are given.
func (l *upgradeLab) addressArgs(names ...string) []string {
	if len(names) == 0 {
		names = slices.Collect(maps.Keys(l.addrs))
	}
	var args []string
	for _, name := range names {
		args = append(args, "--address", name+"="+l.addrs[name])
	}
	return args
}

// TestUpgradeGivesEachNodeItsImage checks that each node is upgraded to its image in the cluster
// files.
func TestUpgradeGivesEachNodeItsImage(t *testing.T) {
	l := newUpgradeLab(t, 3)
	images := map[string]string{
		"cp-metal": testUpgradeImage(t, "cp-metal", "0.2.0"), "w-metal": testUpgradeImage(t, "w-metal", "0.2.0"), "plain-metal": testUpgradeImage(t, "plain-metal", "0.2.0"),
	}
	l.useFleet(t, images)
	// n1 runs a plain image and is in its own cluster, which needs its own upgrade. Run that one
	// first.
	l.splitN1(t)
	for _, cluster := range []string{"edge", "lab"} {
		if err := l.runOn(cluster, "upgrade", "--max-unavailable", "4", "--yes"); err != nil {
			t.Fatalf("%v\n%s", err, l.ta.stdout)
		}
	}
	for name, v := range l.images() {
		if v != "0.2.0" {
			t.Errorf("%s runs %s", name, v)
		}
	}
	// The cluster edge, with n1, was upgraded before lab's nodes.
	events := l.takeEvents()
	if i := slices.IndexFunc(events, func(e string) bool { return !strings.HasPrefix(e, "n1 ") }); i != 3 {
		t.Errorf("events %q: n1's run did not come first", events)
	}
	events = slices.DeleteFunc(events, func(e string) bool { return strings.HasPrefix(e, "n1 ") })
	if i := slices.Index(events, "cp3 release"); i < 0 || slices.ContainsFunc(events[:i], func(e string) bool { return !strings.HasPrefix(e, "cp") }) {
		t.Errorf("events %q: the other nodes did not wait for the coordinators", events)
	}
	cp, w, plain := shortOf(t, images["cp-metal"]), shortOf(t, images["w-metal"]), shortOf(t, images["plain-metal"])
	for _, line := range []string{"upgrading w-metal on metal to " + w + ": w1, w2, w3", "upgrading cp-metal on metal to " + cp + ": cp1, cp2, cp3",
		"upgraded 6 nodes to " + strings.Join(slices.Sorted(slices.Values([]string{cp, w})), ", "), "upgraded 1 node to " + plain} {
		if !strings.Contains(l.ta.stdout.String(), line) {
			t.Errorf("output lacks %q:\n%s", line, l.ta.stdout)
		}
	}
}

// images maps each node to the image it runs.
func (l *upgradeLab) images() map[string]string {
	images := map[string]string{}
	for name, n := range l.nodes {
		n.mu.Lock()
		images[name] = n.image
		n.mu.Unlock()
	}
	return images
}

// TestUpgradeFromARegistry checks that the node pulls the image by the digest that chalkctl
// resolved from the tag.
func TestUpgradeFromARegistry(t *testing.T) {
	ctx := context.Background()
	dir := testUpgradeImage(t, "plain-metal", "0.2.0")
	writeFile(t, filepath.Join(dir, "repart.d", "00-esp.conf"), "[Partition]\nType=esp\n")
	img, closeImage, err := ociimage.FromDirectory(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	ref := ocitest.Registry(t) + "/lab/plain-metal:v2"
	pinned := ocitest.Push(t, img, ref)
	closeImage()

	l := newUpgradeLab(t, 1)
	l.useFleet(t, map[string]string{"plain-metal": "oci:" + ref})
	l.splitN1(t)
	if err := l.runOn("edge", "upgrade", "n1"); err != nil {
		t.Fatalf("%v\n%s", err, l.ta.stdout)
	}
	if !slices.Contains(l.takeEvents(), "n1 pull "+pinned) {
		t.Errorf("n1 was not told to pull %s", pinned)
	}
	if v := l.images()["n1"]; v != "0.2.0" {
		t.Errorf("n1 runs %s", v)
	}
	if want := "n1: installing " + shortOf(t, dir) + ", which it pulls from " + pinned; !strings.Contains(l.ta.stdout.String(), want) {
		t.Errorf("output lacks %q:\n%s", want, l.ta.stdout)
	}
	streamed, err := openImage(ctx, nil, dir, false, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	defer streamed.Close()
	if got := l.nodes["n1"].header.GetImage(); !proto.Equal(got, streamed.header) {
		t.Errorf("header %v, want the directory's %v", got, streamed.header)
	}
}

// TestUpgradeDoesNotRenewARevokedNode checks that an upgrade fails for a revoked node instead of
// renewing its certificate, even if the renewal is due. The issue time must be taken from the
// certificate the node authenticates with. The status cannot be trusted for this, and here it
// claims a time after the cutoff.
func TestUpgradeDoesNotRenewARevokedNode(t *testing.T) {
	l := newUpgradeLab(t, 1)
	l.useFleet(t, map[string]string{"plain-metal": testUpgradeImage(t, "plain-metal", "0.2.0")})
	// n1 runs a plain image and is in its own cluster, where chalkctl renews the node certificates.
	l.splitN1(t)
	issued := pki.IssuedAt(l.nodes["n1"].cert.Current().Leaf)
	// The cutoff is in the second after issued+1s. The reported issue time is later than that, so
	// only the certificate the node authenticates with can cause the refusal.
	l.nodes["n1"].certStatus = &nodev1.CertificateStatus{Name: client.NameNode, Fingerprint: "old",
		NotBefore: timestamppb.New(issued.Add(3*time.Second - pki.ClockSkew)), NotAfter: timestamppb.New(time.Now().Add(time.Minute))}
	changeSecretsAt(t, filepath.Join(l.ta.dir, "edge.json"), func(s *clustersecrets.Secrets) error {
		_, err := s.Revoke("n1", "", issued.Add(time.Second))
		return err
	})
	before := l.nodes["n1"].cert.Fingerprint()
	err := l.runOn("edge", "upgrade", "n1", "--yes")
	if want := "n1 is revoked: its certificate was issued " + issued.UTC().Format(time.RFC3339) + ", before the cutoff "; err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("upgrade = %v, want %q\n%s", err, want, l.ta.stdout)
	}
	if l.nodes["n1"].cert.Fingerprint() != before || strings.Contains(l.ta.stdout.String(), "renewed its node certificate") {
		t.Errorf("the upgrade renewed the revoked node's certificate:\n%s", l.ta.stdout)
	}
}

// TestUpgradeCoordinatorsInTurn checks that coordinators are upgraded one at a time and that each
// is held while it reboots.
func TestUpgradeCoordinatorsInTurn(t *testing.T) {
	l := newUpgradeLab(t, 3)
	img := testUpgradeImage(t, "cp-metal", "0.2.0")
	if err := l.upgrade(img); err != nil {
		t.Fatalf("%v\n%s", err, l.ta.stdout)
	}
	var want []string
	for _, cp := range []string{"cp1", "cp2", "cp3"} {
		want = append(want, cp+" upgrade", cp+" hold", cp+" activate", cp+" reboot", cp+" release")
	}
	if got := l.takeEvents(); !slices.Equal(got, want) {
		t.Errorf("events:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	for name, v := range l.images() {
		if want := map[bool]string{true: "0.2.0", false: "0.1.0"}[strings.HasPrefix(name, "cp")]; v != want {
			t.Errorf("%s runs %s, want %s", name, v, want)
		}
	}
	if !strings.Contains(l.ta.stdout.String(), "upgraded 3 nodes to "+shortOf(t, img)) {
		t.Errorf("output:\n%s", l.ta.stdout)
	}

	// A second run finds that every coordinator is already upgraded.
	if err := l.upgrade(img); err != nil {
		t.Fatal(err)
	}
	if got := l.takeEvents(); len(got) != 0 {
		t.Errorf("a second run asked %q", got)
	}
}

// TestUpgradeOneImageCoordinatorsFirst checks that coordinators are upgraded before the other nodes
// that run the same image.
func TestUpgradeOneImageCoordinatorsFirst(t *testing.T) {
	l := newUpgradeLabOf(t, 3, []string{"a1", "a2"}, "all-metal", "all-metal")
	if err := l.upgrade(testUpgradeImage(t, "all-metal", "0.2.0")); err != nil {
		t.Fatalf("%v\n%s", err, l.ta.stdout)
	}
	events := l.takeEvents()
	at := eventOrder(t, events)
	for _, w := range []string{"a1", "a2"} {
		if at(w+" hold") < at("cp3 release") {
			t.Errorf("%s was held before the coordinators were upgraded: %q", w, events)
		}
	}
	for name, v := range l.images() {
		if want := map[bool]string{true: "0.1.0", false: "0.2.0"}[name == "n1"]; v != want {
			t.Errorf("%s runs %s, want %s", name, v, want)
		}
	}
}

// TestRunFlagsRefused checks that two uses of --set are refused before any node is contacted: a
// value that is not FLAVOR.FLAG=VALUE, and a reboot without its flavor's hold.
func TestRunFlagsRefused(t *testing.T) {
	l := newUpgradeLab(t, 1)
	img := testUpgradeImage(t, "cp-metal", "0.2.0")
	if err := l.upgrade(img, "--set", "nope"); !errors.Is(err, cli.ErrUsage) || !strings.HasSuffix(err.Error(), "--set nope: give FLAVOR.FLAG=VALUE") {
		t.Errorf("upgrade --set nope = %v", err)
	}
	if events := l.takeEvents(); len(events) != 0 {
		t.Errorf("the refused upgrade asked %q", events)
	}
	// A reboot without its flavor's hold involves no orchestration, so --set has no meaning.
	if err := l.run("node", "reboot", "cp1", "--insecure", "--set", "acmedb.skipVacuum=true"); !errors.Is(err, cli.ErrUsage) || !strings.Contains(err.Error(), "--set, --allow-disruption, --allow-degraded and --max-pause go with a reboot its flavor holds") {
		t.Errorf("node reboot --insecure --set = %v", err)
	}
	if events := l.takeEvents(); len(events) != 0 {
		t.Errorf("the refused reboot asked %q", events)
	}
}

// TestUpgradeMembersInBatches checks that at most --max-unavailable members are upgraded at once.
// The next batch starts after the previous one is back.
func TestUpgradeMembersInBatches(t *testing.T) {
	l := newUpgradeLab(t, 3)
	// w1 and w2 are the first batch. Each is released only after the other was held.
	l.releaseAfter = map[string]string{"w1": "w2", "w2": "w1"}
	if err := l.upgrade(testUpgradeImage(t, "w-metal", "0.2.0"), "--max-unavailable", "2"); err != nil {
		t.Fatalf("%v\n%s", err, l.ta.stdout)
	}
	events := l.takeEvents()
	at := eventOrder(t, events)
	for _, w := range []string{"w1", "w2", "w3"} {
		if !inOrder(at, w) {
			t.Errorf("%s out of order: %q", w, events)
		}
	}
	if at("w3 upgrade") < at("w1 release") || at("w3 upgrade") < at("w2 release") {
		t.Errorf("w3 started before the first batch was back: %q", events)
	}
	if at("w2 hold") > at("w1 release") {
		t.Errorf("w1 and w2 were not upgraded together: %q", events)
	}
	for _, e := range events {
		if strings.HasPrefix(e, "cp") || strings.HasPrefix(e, "n1") {
			t.Errorf("a members' run touched %q", e)
		}
	}
}

// TestUpgradeStopsAtARollback checks that the run stops at the first node that falls back, and that
// the node stays held. The error says which image the node runs again and what the failed boots
// logged.
func TestUpgradeStopsAtARollback(t *testing.T) {
	l := newUpgradeLab(t, 3)
	l.unhealthy["0.3.0"] = true
	img := testUpgradeImage(t, "w-metal", "0.3.0")
	err := l.upgrade(img)
	if err == nil || !strings.Contains(err.Error(), "w1: upgrade to "+shortOf(t, img)+" failed: rolled back to 010101010101; it stays held by its flavor") || !strings.Contains(err.Error(), "units failed: broken.service") {
		t.Fatalf("upgrade = %v", err)
	}
	if got := l.takeEvents(); !slices.Equal(got, []string{"w1 upgrade", "w1 hold", "w1 activate", "w1 reboot"}) {
		t.Errorf("events %q", got)
	}
	if !l.held["w1"] {
		t.Error("w1 was released")
	}
	// A second run stops at the same node before it changes anything.
	if err := l.upgrade(img); err == nil || !strings.Contains(err.Error(), "rolled back to 010101010101") {
		t.Errorf("a second run = %v", err)
	}
	if got := l.takeEvents(); len(got) != 0 {
		t.Errorf("a second run asked %q", got)
	}
}

// TestUpgradeReleasesANodeWhoseActivationFails checks that a held node is released if its image
// cannot be activated. Running the upgrade again reboots it.
func TestUpgradeReleasesANodeWhoseActivationFails(t *testing.T) {
	l := newUpgradeLab(t, 3)
	img := testUpgradeImage(t, "w-metal", "0.2.0")
	l.refuseActivate = "w2"
	if err := l.upgrade(img, "w2"); err == nil || !strings.HasPrefix(err.Error(), "w2: ") || !strings.Contains(err.Error(), "Secure Boot would refuse the UKI") {
		t.Fatalf("upgrade = %v", err)
	}
	if got, want := l.takeEvents(), []string{"w2 upgrade", "w2 hold", "w2 activate", "w2 release"}; !slices.Equal(got, want) {
		t.Errorf("events %q, want %q", got, want)
	}
	if n := l.nodes["w2"]; l.held["w2"] || n.staged != "0.2.0" || n.active {
		t.Errorf("w2 held: %v; staged %q, active: %v", l.held["w2"], n.staged, n.active)
	}
	if err := l.upgrade(img, "w2"); err != nil {
		t.Fatalf("%v\n%s", err, l.ta.stdout)
	}
	if got, want := l.takeEvents(), []string{"w2 hold", "w2 activate", "w2 reboot", "w2 release"}; !slices.Equal(got, want) {
		t.Errorf("events %q, want %q", got, want)
	}
}

// TestUpgradeContinues checks that a second run continues each node from the step where the first
// run stopped. It releases only nodes that a run held.
func TestUpgradeContinues(t *testing.T) {
	l := newUpgradeLab(t, 3)
	img := testUpgradeImage(t, "w-metal", "0.2.0")
	l.refuseUpgrade = "w2"
	if err := l.upgrade(img); err == nil || !strings.HasPrefix(err.Error(), "w2: ") || !strings.Contains(err.Error(), "upgrade: receive the store") {
		t.Fatalf("upgrade = %v", err)
	}
	l.takeEvents()
	l.nodes["w3"].staged, l.nodes["w3"].stagedRoot = "0.2.0", l.nodes["w1"].root
	l.nodes["w3"].stagedConfig = l.fleetConfig("w3")
	l.held["w3"] = false
	if err := l.upgrade(img); err != nil {
		t.Fatalf("%v\n%s", err, l.ta.stdout)
	}
	want := []string{"w2 upgrade", "w2 hold", "w2 activate", "w2 reboot", "w2 release", "w3 hold", "w3 activate", "w3 reboot"}
	if got := l.takeEvents(); !slices.Equal(got, want) {
		t.Errorf("events %q, want %q", got, want)
	}
	if marked, held := l.held["w3"]; !held || marked {
		t.Error("the upgrade released w3, which an operator had held")
	}
	for _, w := range []string{"w1", "w2", "w3"} {
		if v := l.images()[w]; v != "0.2.0" {
			t.Errorf("%s runs %s", w, v)
		}
	}
}

// TestUpgradeWithoutReboot checks that --until activate installs the image on every node running
// one of that name, and makes it boot next. The nodes are not held or rebooted.
func TestUpgradeWithoutReboot(t *testing.T) {
	l := newUpgradeLab(t, 3)
	img := testUpgradeImage(t, "cp-metal", "0.2.0")
	if err := l.upgrade(img, "--until", "activate"); err != nil {
		t.Fatal(err)
	}
	if got := l.takeEvents(); !slices.Equal(got, []string{"cp1 upgrade", "cp1 activate", "cp2 upgrade", "cp2 activate", "cp3 upgrade", "cp3 activate"}) {
		t.Errorf("events %q", got)
	}
	if n := l.nodes["cp2"]; n.staged != "0.2.0" || !n.active || n.image != "0.1.0" {
		t.Errorf("cp2 runs %s with %s staged, active: %v", n.image, n.staged, n.active)
	}
	if want := "cp1: activated " + shortOf(t, img) + ", which boots next as chalkos_2+3.efi\n"; !strings.Contains(l.ta.stdout.String(), want) {
		t.Errorf("output lacks %q:\n%s", want, l.ta.stdout)
	}
}

// TestUpgradeUntilStage checks that --until stage stops once the image is staged. --until activate
// and node reboot can then continue.
func TestUpgradeUntilStage(t *testing.T) {
	l := newUpgradeLab(t, 3)
	img := testUpgradeImage(t, "w-metal", "0.2.0")
	if err := l.upgrade(img, "--until", "stage"); err != nil {
		t.Fatalf("%v\n%s", err, l.ta.stdout)
	}
	if got := l.takeEvents(); !slices.Equal(got, []string{"w1 upgrade", "w2 upgrade", "w3 upgrade"}) {
		t.Errorf("events %q", got)
	}
	for _, w := range []string{"w1", "w2", "w3"} {
		if n := l.nodes[w]; n.staged != "0.2.0" || n.active || !n.header.GetStageOnly() {
			t.Errorf("%s has %s staged, active: %v, stage only: %v", w, n.staged, n.active, n.header.GetStageOnly())
		}
	}
	out := l.ta.stdout.String()
	if !strings.Contains(out, "w1: installed "+shortOf(t, img)+", staged as .staged-chalkos_2.efi\n") || !strings.Contains(out, "staged "+shortOf(t, img)+" on 3 nodes; chalkctl node activate makes it boot next\n") {
		t.Errorf("output:\n%s", out)
	}
	if err := l.upgrade(img, "w1", "--until", "activate"); err != nil {
		t.Fatalf("%v\n%s", err, l.ta.stdout)
	}
	if got := l.takeEvents(); !slices.Equal(got, []string{"w1 activate"}) {
		t.Errorf("events %q, want w1's image activated without sending it again", got)
	}
	if err := l.run("node", "reboot", "w1"); err != nil {
		t.Fatalf("%v\n%s", err, l.ta.stdout)
	}
	if got := l.takeEvents(); !slices.Equal(got, []string{"w1 hold", "w1 reboot", "w1 release"}) {
		t.Errorf("events %q", got)
	}
	if v := l.images()["w1"]; v != "0.2.0" {
		t.Errorf("w1 runs %s", v)
	}
	for _, args := range [][]string{{"upgrade", "--until", "boot"}, {"upgrade", "--rollback", "--until", "stage"}} {
		if err := l.run(args...); !errors.Is(err, cli.ErrUsage) {
			t.Errorf("%q = %v, want a usage error", args, err)
		}
	}
}

// TestUpgradeUntilStageLeavesARunningNode checks a node that already runs the image but was not
// found healthy yet. --until stage and --until activate neither wait for it nor release it.
func TestUpgradeUntilStageLeavesARunningNode(t *testing.T) {
	l := newUpgradeLab(t, 3)
	img := testUpgradeImage(t, "w-metal", "0.2.0")
	if err := l.upgrade(img, "w1"); err != nil {
		t.Fatalf("%v\n%s", err, l.ta.stdout)
	}
	l.takeEvents()
	l.unblessed = true
	l.held["w1"] = true
	for _, until := range []string{"stage", "activate"} {
		if err := l.upgrade(img, "w1", "--until", until); err != nil {
			t.Fatalf("--until %s: %v\n%s", until, err, l.ta.stdout)
		}
		if got := l.takeEvents(); len(got) != 0 {
			t.Errorf("--until %s: events %q, want none", until, got)
		}
	}
	if !l.held["w1"] {
		t.Error("--until stage or activate released w1")
	}
}

// TestNodeActivate checks that node activate makes a node boot its image from the cluster files
// next. The image must already be staged.
func TestNodeActivate(t *testing.T) {
	l := newUpgradeLab(t, 1)
	img := testUpgradeImage(t, "w-metal", "0.2.0")
	l.useFleet(t, map[string]string{"w-metal": img})
	activate := func(name string) error {
		return l.ta.run(context.Background(), []string{"node", "activate", name, "--file", l.fleetFile, "--address", l.addrs[name]})
	}
	if err := activate("w1"); err == nil || !strings.Contains(err.Error(), "no image is staged") {
		t.Errorf("activate without a staged image = %v", err)
	}
	if err := l.run("upgrade", "w1", "--until", "stage"); err != nil {
		t.Fatalf("%v\n%s", err, l.ta.stdout)
	}
	l.takeEvents()
	l.ta.stdout.Reset()
	if err := activate("w1"); err != nil {
		t.Fatal(err)
	}
	if want := "w1: activated " + shortOf(t, img) + ", which boots next as chalkos_2+3.efi\nw1: chalkctl node reboot w1 boots it\n"; l.ta.stdout.String() != want {
		t.Errorf("output %q, want %q", l.ta.stdout, want)
	}
	if err := activate("w1"); err != nil || !strings.Contains(l.ta.stdout.String(), "w1: "+shortOf(t, img)+" boots next already, as chalkos_2+3.efi\n") {
		t.Errorf("activate again = %v:\n%s", err, l.ta.stdout)
	}
	if got := l.takeEvents(); !slices.Equal(got, []string{"w1 activate", "w1 activate"}) || !l.nodes["w1"].active {
		t.Errorf("events %q, w1 active: %v", got, l.nodes["w1"].active)
	}
}

// TestNodeActivateImage checks that --image activates an image that upgrade --image staged, even
// without cluster files. Without --image, the command needs cluster files to find the node's image.
func TestNodeActivateImage(t *testing.T) {
	l := newUpgradeLab(t, 1)
	img, other := testUpgradeImage(t, "w-metal", "0.2.0"), testUpgradeImage(t, "w-metal", "0.3.0")
	activate := func(args ...string) error {
		return l.ta.run(context.Background(), append([]string{"node", "activate", "w1", "--address", l.addrs["w1"]}, args...))
	}
	if err := activate(); err == nil || !strings.Contains(err.Error(), "node activate") {
		t.Errorf("activate without cluster files or --image = %v, want it refused", err)
	}
	if err := l.upgrade(img, "w1", "--until", "stage"); err != nil {
		t.Fatalf("%v\n%s", err, l.ta.stdout)
	}
	if err := activate("--image", other); err == nil || !strings.Contains(err.Error(), "the image staged in the inactive slot is "+hex.EncodeToString(l.nodes["w1"].stagedRoot)) {
		t.Errorf("activate another image = %v", err)
	}
	l.takeEvents()
	l.ta.stdout.Reset()
	if err := activate("--image", img); err != nil {
		t.Fatal(err)
	}
	if want := "w1: activated " + shortOf(t, img) + ", which boots next as chalkos_2+3.efi\nw1: chalkctl node reboot w1 boots it\n"; l.ta.stdout.String() != want {
		t.Errorf("output %q, want %q", l.ta.stdout, want)
	}
	if got := l.takeEvents(); !slices.Equal(got, []string{"w1 activate"}) || !l.nodes["w1"].active {
		t.Errorf("events %q, w1 active: %v", got, l.nodes["w1"].active)
	}
}

// TestNodeReboot checks that node reboot boots the image that is set to boot next, and fails if the
// node falls back. The node is drained first unless --no-drain is given.
func TestNodeReboot(t *testing.T) {
	l := newUpgradeLab(t, 1)
	if err := l.run("node", "reboot", "w2", "--no-drain"); err != nil {
		t.Fatalf("%v\n%s", err, l.ta.stdout)
	}
	if got := l.takeEvents(); !slices.Equal(got, []string{"w2 reboot"}) {
		t.Errorf("events %q", got)
	}
	if out := l.ta.stdout.String(); !strings.Contains(out, "w2: rebooting into 010101010101\n") || !strings.Contains(out, "w2: runs 010101010101, found healthy\n") {
		t.Errorf("output:\n%s", out)
	}
	// While it was rebooting, the node still answered for its old boot. The command waited for the
	// new one.
	if n := l.nodes["w2"]; n.boots != 1 {
		t.Errorf("node reboot returned after %d boots of w2", n.boots)
	}
	// The boot entry stays blessed, but the node's check of the new boot decides. While the boot is
	// still starting, the command waits for it to become healthy, until its timeout.
	l.mu.Lock()
	l.sick["0.1.0"], l.settling = "units failed: broken.service", true
	l.mu.Unlock()
	err := l.run("node", "reboot", "w2", "--no-drain", "--timeout", "1s")
	if err == nil || !strings.Contains(err.Error(), "w2: waiting for 010101010101 to be found healthy: its boot is not healthy yet: units failed: broken.service") || strings.Contains(err.Error(), "held") {
		t.Errorf("node reboot into a boot that is not healthy yet = %v", err)
	}
	// A boot that has settled and stays unhealthy for the grace period is a final failure. The
	// command then stops long before its timeout, and the node it held stays held.
	l.mu.Lock()
	l.settling = false
	l.mu.Unlock()
	l.takeEvents()
	start := time.Now()
	err = l.run("node", "reboot", "w2", "--timeout", "1m")
	// The error contains the node's error, followed by the line with the run's record.
	if err == nil || !strings.HasPrefix(err.Error(), "w2: its boot of 010101010101 settled and is not healthy: units failed: broken.service; it stays held by its flavor; run the command again to wait for it and release it\nrun lab-") {
		t.Errorf("node reboot into a settled boot that is not healthy = %v", err)
	}
	if waited := time.Since(start); waited < 200*time.Millisecond || waited > 30*time.Second {
		t.Errorf("the command waited %v for a settled boot, want the grace period of 200ms and less than the timeout", waited)
	}
	if got := l.takeEvents(); !slices.Equal(got, []string{"w2 hold", "w2 reboot"}) || !l.held["w2"] {
		t.Errorf("events %q, w2 held: %v", got, l.held["w2"])
	}
	if n := l.nodes["w2"]; n.boots != 3 {
		t.Errorf("w2 booted %d times, want 3", n.boots)
	}
	l.mu.Lock()
	delete(l.sick, "0.1.0")
	l.mu.Unlock()
	l.unhealthy["0.3.0"] = true
	img := testUpgradeImage(t, "w-metal", "0.3.0")
	if err := l.upgrade(img, "w3", "--until", "activate"); err != nil {
		t.Fatalf("%v\n%s", err, l.ta.stdout)
	}
	l.takeEvents()
	err = l.run("node", "reboot", "w3")
	if err == nil || !strings.Contains(err.Error(), "w3: its boot of "+shortOf(t, img)+" failed: it fell back to 010101010101; it stays held by its flavor") {
		t.Errorf("node reboot into an image that falls back = %v", err)
	}
	if got := l.takeEvents(); !slices.Equal(got, []string{"w3 hold", "w3 reboot"}) || !l.held["w3"] {
		t.Errorf("events %q, w3 held: %v", got, l.held["w3"])
	}
}

// TestNodeRebootRefusedStaysHeld checks that a held node stays held if it refuses the reboot. The
// error says so and how to fix it. Running the command again releases the node.
func TestNodeRebootRefusedStaysHeld(t *testing.T) {
	l := newUpgradeLab(t, 1)
	l.mu.Lock()
	l.refuseReboot = "w2"
	l.mu.Unlock()
	err := l.run("node", "reboot", "w2")
	if want := "an upgrade is running; reboot once it ended; it stays held by its flavor; run the command again to wait for it and release it"; err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("node reboot refused = %v, want %q", err, want)
	}
	if got := l.takeEvents(); !slices.Equal(got, []string{"w2 hold"}) || !l.held["w2"] {
		t.Errorf("events %q, w2 held: %v", got, l.held["w2"])
	}
	if err := l.run("node", "reboot", "w2"); err != nil {
		t.Fatalf("%v\n%s", err, l.ta.stdout)
	}
	if l.held["w2"] {
		t.Error("w2 stays held after the command ran again")
	}
}

// TestNodeRebootRefusesContainer checks that a node on the container platform cannot be rebooted.
// The command is refused before the flavor holds the node.
func TestNodeRebootRefusesContainer(t *testing.T) {
	l := newUpgradeLab(t, 1)
	l.nodes["w2"].platform = "container"
	err := l.run("node", "reboot", "w2")
	if want := "w2 runs on the container platform, which cannot reboot: restart its container instead"; err == nil || err.Error() != want {
		t.Errorf("node reboot of a container = %v, want %q", err, want)
	}
	if got := l.takeEvents(); len(got) != 0 || l.held["w2"] {
		t.Errorf("events %q, w2 held: %v", got, l.held["w2"])
	}
}

// TestNodeRebootHeldTimesOut checks that a held node stays held if its boot is not found healthy
// within --timeout. The error says so and how to fix it. Running the command again releases the
// node.
func TestNodeRebootHeldTimesOut(t *testing.T) {
	l := newUpgradeLab(t, 1)
	l.mu.Lock()
	l.sick["0.1.0"], l.settling = "units failed: broken.service", true
	l.mu.Unlock()
	err := l.run("node", "reboot", "w2", "--timeout", "1s")
	if want := "w2: waiting for 010101010101 to be found healthy: its boot is not healthy yet: units failed: broken.service; it stays held by its flavor; run the command again to wait for it and release it"; err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("node reboot into a boot that is not healthy yet = %v, want %q", err, want)
	}
	if got := l.takeEvents(); !slices.Equal(got, []string{"w2 hold", "w2 reboot"}) || !l.held["w2"] {
		t.Errorf("events %q, w2 held: %v", got, l.held["w2"])
	}
	l.mu.Lock()
	delete(l.sick, "0.1.0")
	l.settling = false
	l.mu.Unlock()
	if err := l.run("node", "reboot", "w2", "--timeout", "1m"); err != nil {
		t.Fatalf("%v\n%s", err, l.ta.stdout)
	}
	if l.held["w2"] {
		t.Error("w2 stays held after the command ran again")
	}
}

// TestNodeRebootWaitsOutAnUnhealthyCheck checks that the command keeps waiting if the boot is
// unhealthy for less than the grace period.
func TestNodeRebootWaitsOutAnUnhealthyCheck(t *testing.T) {
	l := newUpgradeLab(t, 1)
	l.mu.Lock()
	l.flaky = 3
	l.mu.Unlock()
	if err := l.run("node", "reboot", "w2", "--no-drain", "--timeout", "1m"); err != nil {
		t.Fatalf("%v\n%s", err, l.ta.stdout)
	}
	if !strings.Contains(l.ta.stdout.String(), "w2: runs 010101010101, found healthy\n") {
		t.Errorf("output:\n%s", l.ta.stdout)
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.flaky != 0 {
		t.Errorf("%d of the unhealthy checks were not asked for", l.flaky)
	}
	if checked := l.healthChecked["w2"]; len(checked) < 4 || slices.ContainsFunc(checked, func(id string) bool { return id != "boot-1" }) {
		t.Errorf("the node checked the health of the boots %q, want boot-1 alone, at least 4 times", checked)
	}
}

// TestNodeRebootWithoutTheBootBefore checks that the command waits until its timeout if the node
// reports no boot ID. The answers might still come from the old boot.
func TestNodeRebootWithoutTheBootBefore(t *testing.T) {
	l := newUpgradeLab(t, 1)
	l.mu.Lock()
	l.noBootID, l.sick["0.1.0"] = true, "units failed: broken.service"
	l.mu.Unlock()
	start := time.Now()
	err := l.run("node", "reboot", "w2", "--no-drain", "--timeout", "1s")
	if err == nil || !strings.Contains(err.Error(), "w2: waiting for 010101010101 to be found healthy: its boot settled and is not healthy: units failed: broken.service") {
		t.Errorf("node reboot without the boot before = %v", err)
	}
	if waited := time.Since(start); waited < time.Second {
		t.Errorf("the command stopped after %v, before its timeout", waited)
	}
}

// TestNodeRebootBoundsAHangingStatus checks that the command stops at its timeout if the node never
// answers a status request.
func TestNodeRebootBoundsAHangingStatus(t *testing.T) {
	l := newUpgradeLab(t, 1)
	l.mu.Lock()
	l.hangHealth = true
	l.mu.Unlock()
	start := time.Now()
	err := l.run("node", "reboot", "w2", "--no-drain", "--timeout", "1s")
	if err == nil || !strings.HasPrefix(err.Error(), "w2: waiting for 010101010101 to be found healthy: ") {
		t.Errorf("node reboot with a hanging status = %v", err)
	}
	if waited := time.Since(start); waited > 30*time.Second {
		t.Errorf("the command waited %v, far past its timeout of 1s", waited)
	}
}

// TestUpgradeHoldsANodeWhoseImageBootsNextAfterAFailedActivation checks that a node stays held if
// its activation returned an error but the image boots next anyway.
func TestUpgradeHoldsANodeWhoseImageBootsNextAfterAFailedActivation(t *testing.T) {
	l := newUpgradeLab(t, 3)
	img := testUpgradeImage(t, "w-metal", "0.2.0")
	l.activateLost = "w2"
	err := l.upgrade(img, "w2")
	if err == nil || !strings.HasPrefix(err.Error(), "w2: ") || !strings.Contains(err.Error(), "sync the ESP: input/output error; "+shortOf(t, img)+" boots next all the same, so it stays held by its flavor: chalkctl node reboot w2 boots it and releases the node") {
		t.Fatalf("upgrade = %v", err)
	}
	if got, want := l.takeEvents(), []string{"w2 upgrade", "w2 hold", "w2 activate"}; !slices.Equal(got, want) {
		t.Errorf("events %q, want %q", got, want)
	}
	if n := l.nodes["w2"]; !l.held["w2"] || !n.active {
		t.Errorf("w2 held: %v; active: %v", l.held["w2"], n.active)
	}
	if err := l.run("node", "reboot", "w2"); err != nil {
		t.Fatalf("%v\n%s", err, l.ta.stdout)
	}
	if got, want := l.takeEvents(), []string{"w2 hold", "w2 reboot", "w2 release"}; !slices.Equal(got, want) {
		t.Errorf("events %q, want %q", got, want)
	}
	if n := l.nodes["w2"]; l.held["w2"] || n.image != "0.2.0" {
		t.Errorf("w2 held: %v; runs %s", l.held["w2"], n.image)
	}
}

// TestUpgradeReportsAStagedImage checks a node that answers that the image is already staged,
// although its status did not say so. chalkctl reports that and continues as after an install.
func TestUpgradeReportsAStagedImage(t *testing.T) {
	l := newUpgradeLab(t, 3)
	img := testUpgradeImage(t, "w-metal", "0.2.0")
	l.nodes["w1"].alreadyStaged = true
	if err := l.upgrade(img, "w1", "--until", "activate"); err != nil {
		t.Fatalf("%v\n%s", err, l.ta.stdout)
	}
	if want := "w1: " + shortOf(t, img) + " is staged already, as .staged-chalkos_2.efi; its config is replaced\n"; !strings.Contains(l.ta.stdout.String(), want) {
		t.Errorf("output lacks %q:\n%s", want, l.ta.stdout)
	}
	if n := l.nodes["w1"]; n.staged != "0.2.0" || n.image != "0.1.0" {
		t.Errorf("w1 runs %s with %s staged", n.image, n.staged)
	}
}

// TestUpgradeWith4KiBVerityBlocks sends an image with 4 KiB dm-verity blocks. The length of the
// hash tree must match what its superblock says.
func TestUpgradeWith4KiBVerityBlocks(t *testing.T) {
	l := newUpgradeLab(t, 3)
	if err := l.upgrade(testImageOf(t, "cp-metal", "metal", "0.2.0", 4096, nil), "--until", "activate"); err != nil {
		t.Fatal(err)
	}
	// There are 300 data blocks. The hash tree has five: one for the superblock, three for digests
	// and one for their root.
	if n := l.nodes["cp1"]; n.staged != "0.2.0" || n.stagedStoreSize != 300*4096 || n.stagedVeritySize != 5*4096 {
		t.Errorf("cp1 staged %s with %d bytes of store and %d of hash tree", n.staged, n.stagedStoreSize, n.stagedVeritySize)
	}
}

// TestUpgradeWithAnOperatorClientFile checks that an upgrade without the right to deliver config
// still installs the image.
func TestUpgradeWithAnOperatorClientFile(t *testing.T) {
	l := newUpgradeLab(t, 3)
	// n1 runs a plain image and belongs to a cluster without a flavor.
	l.splitN1(t)
	config := l.ta.writeConfigOf(t, readSecretsAt(t, filepath.Join(l.ta.dir, "edge.json")), "ops", pki.RoleOperator, time.Hour, time.Now())
	l.ta.withoutSecrets(t)
	l.nodes["n1"].config = "{}"
	// Upgrade only the cluster edge, with only n1's address.
	upgradeEdge := func(args ...string) error {
		args = append([]string{"upgrade", "--image", testUpgradeImage(t, "plain-metal", "0.2.0"), "--yes", "--cluster", "edge", "--client", config, "--file", l.fleetFile}, args...)
		return l.ta.run(context.Background(), append(args, l.addressArgs("n1")...))
	}
	if err := upgradeEdge("--until", "activate"); err != nil {
		t.Fatalf("%v\n%s", err, l.ta.stdout)
	}
	if n := l.nodes["n1"]; n.staged != "0.2.0" || n.stagedConfig != "" {
		t.Errorf("n1 stages %q with the config %q, want 0.2.0 without config", n.staged, n.stagedConfig)
	}
	out := l.ta.stdout.String()
	if line := "config not delivered: the operator role cannot deliver config; each node gives the image its pending config, else carries its own over\n"; strings.Count(out, line) != 1 || strings.Contains(out, "n1: config") {
		t.Errorf("output:\n%s\nwant %q once and no node's config line", out, line)
	}
	err := upgradeEdge("--diff")
	if err == nil || !strings.Contains(err.Error(), "upgrade --diff compares the config an upgrade delivers, which needs the admin role") {
		t.Errorf("upgrade --diff as an operator = %v", err)
	}
}

// declaringUpgradeImage returns a w-metal image whose secrets.json declares the chalktest materials
// and newToken. The lab's secrets file lacks newToken.
func declaringUpgradeImage(t *testing.T) string {
	t.Helper()
	img := testUpgradeImage(t, "w-metal", "0.2.0")
	d := secretstest.Declarations()
	d.Materials["newToken"] = materials.Material{Type: materials.Random, Bytes: 32}
	data, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(img, materials.File), string(data))
	return img
}

// TestUpgradeWithAContextClientChecksMaterials checks that the materials check also works with the
// client of a context. If the image declares a material that the secrets file lacks, the upgrade is
// refused, as with --secrets. chalkctl uses the context's secrets file for the check, or else the
// Cluster's.
func TestUpgradeWithAContextClientChecksMaterials(t *testing.T) {
	l := newUpgradeLab(t, 3)
	img := declaringUpgradeImage(t)
	want := "cluster lab: the image w-metal@" + shortOf(t, img)[:12]
	withSecrets := l.upgrade(img, "w1")
	if withSecrets == nil || !strings.Contains(withSecrets.Error(), "declares materials the secrets file lacks:\n  newToken (random)") {
		t.Fatalf("upgrade with --secrets = %v", withSecrets)
	}
	operator := l.ta.writeConfig(t, "ops", pki.RoleOperator, time.Hour, time.Now())
	upgrade := func() error {
		args := append([]string{"upgrade", "--image", img, "--yes", "w1", "--file", l.fleetFile}, l.addressArgs()...)
		return l.ta.app.run(context.Background(), args)
	}
	l.ta.setContext(t, "lab", contexts.Context{Client: operator, Secrets: filepath.Join(l.ta.dir, "secrets.json")})
	if err := upgrade(); err == nil || err.Error() != withSecrets.Error() || !strings.HasPrefix(err.Error(), want) {
		t.Errorf("upgrade with the context's client = %v, want %q", err, withSecrets)
	}
	// If the context has no secrets, the Cluster's spec.secrets.file is used.
	l.ta.setContext(t, "lab", contexts.Context{Client: operator})
	data, err := os.ReadFile(l.fleetFile)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, l.fleetFile, strings.Replace(string(data), "metadata: {name: lab}\nspec:\n", "metadata: {name: lab}\nspec:\n  secrets: {file: {path: secrets.json}}\n", 1))
	if err := upgrade(); err == nil || err.Error() != withSecrets.Error() {
		t.Errorf("upgrade with the context's client and the Cluster's secrets file = %v, want %q", err, withSecrets)
	}
	if got := l.takeEvents(); len(got) != 0 {
		t.Errorf("events %q, want none", got)
	}
}

// TestUpgradeWithAClientAndNoSecretsFileSaysTheCheckIsSkipped checks an upgrade with the client of
// a context when no secrets file is known. The upgrade works and prints one warning that the
// materials check was skipped.
func TestUpgradeWithAClientAndNoSecretsFileSaysTheCheckIsSkipped(t *testing.T) {
	l := newUpgradeLab(t, 3)
	img := declaringUpgradeImage(t)
	operator := l.ta.writeConfig(t, "ops", pki.RoleOperator, time.Hour, time.Now())
	l.ta.setContext(t, "lab", contexts.Context{Client: operator})
	args := append([]string{"upgrade", "--image", img, "--yes", "w1", "w2", "--max-unavailable", "2", "--until", "activate", "--file", l.fleetFile}, l.addressArgs()...)
	if err := l.ta.app.run(context.Background(), args); err != nil {
		t.Fatalf("%v\n%s", err, l.ta.stdout)
	}
	line := "chalkctl: warning: cluster lab: no secrets file is known, so the check that the images declare no material the secrets file lacks is skipped; name one in the context or the Cluster's spec.secrets.file, or pass --secrets\n"
	if got := l.ta.stderr.String(); strings.Count(got, line) != 1 {
		t.Errorf("stderr:\n%s\nwant %q once", got, line)
	}
	if v := l.images(); v["w1"] != "0.1.0" || l.nodes["w1"].staged != "0.2.0" || l.nodes["w2"].staged != "0.2.0" {
		t.Errorf("the nodes run %v; w1 stages %q, w2 %q", v, l.nodes["w1"].staged, l.nodes["w2"].staged)
	}
}

// TestUpgradeWithAnOperatorClientFileAlone checks an upgrade by an operator without cluster files.
// There is no config to deliver, so chalkctl does not report any as withheld. It prints that each
// node uses its own config.
func TestUpgradeWithAnOperatorClientFileAlone(t *testing.T) {
	l := newUpgradeLab(t, 1)
	config := l.ta.writeConfig(t, "ops", pki.RoleOperator, time.Hour, time.Now())
	args := []string{"upgrade", "--image", testUpgradeImage(t, "w-metal", "0.2.0"), "--client", config, "w1", "--until", "activate"}
	args = append(args, l.addressArgs()...)
	if err := l.ta.run(context.Background(), args); err != nil {
		t.Fatalf("%v\n%s", err, l.ta.stdout)
	}
	out := l.ta.stdout.String()
	if !strings.Contains(out, "w1: no cluster files to compare the config with; the node gives the image its pending config, else carries its own over") || strings.Contains(out, "config not delivered") {
		t.Errorf("output:\n%s\nwant the line without cluster files and none about withheld config", out)
	}
	if n := l.nodes["w1"]; n.staged != "0.2.0" || n.stagedConfig != "" {
		t.Errorf("w1 stages %q with the config %q, want 0.2.0 without config", n.staged, n.stagedConfig)
	}
}

// TestUpgradeWithAReaderClientFile checks that an upgrade without the operator role is refused
// before any node is contacted. The nodes themselves would refuse it only after one is held.
func TestUpgradeWithAReaderClientFile(t *testing.T) {
	l := newUpgradeLab(t, 1)
	config := l.ta.writeConfig(t, "viewer", pki.RoleReader, time.Hour, time.Now())
	l.ta.withoutSecrets(t)
	err := l.upgrade(testUpgradeImage(t, "w-metal", "0.2.0"), "--client", config, "w1")
	if err == nil || !strings.Contains(err.Error(), "upgrade needs the operator role; the reader role may not upgrade nodes") {
		t.Fatalf("upgrade as a reader = %v", err)
	}
	if got := l.takeEvents(); len(got) != 0 {
		t.Errorf("events %q, want none", got)
	}
}

// TestUpgradeWithholdsConfigANodeDoesNotShow checks that no config is sent to nodes that refuse to
// show theirs. The message about it is printed once.
func TestUpgradeWithholdsConfigANodeDoesNotShow(t *testing.T) {
	l := newUpgradeLab(t, 1)
	l.configDenied = true
	img := testUpgradeImage(t, "w-metal", "0.2.0")
	err := l.upgrade(img, "--diff")
	if err == nil || !strings.Contains(err.Error(), "w1 refuses to show its config to these credentials; upgrade --diff") {
		t.Errorf("upgrade --diff = %v, want w1's refusal named", err)
	}
	if err := l.upgrade(img, "w1", "w2", "--until", "activate", "--max-unavailable", "2"); err != nil {
		t.Fatalf("%v\n%s", err, l.ta.stdout)
	}
	for _, name := range []string{"w1", "w2"} {
		if n := l.nodes[name]; n.staged != "0.2.0" || n.stagedConfig != "" {
			t.Errorf("%s stages %q with the config %q, want 0.2.0 without config", name, n.staged, n.stagedConfig)
		}
	}
	out := l.ta.stdout.String()
	if line := "w1 refuses to show its config to these credentials; config not delivered, each node gives the image its pending config, else carries its own over\n"; strings.Count(out, line) != 1 || strings.Contains(out, "role cannot deliver config") {
		t.Errorf("output:\n%s\nwant %q once", out, line)
	}
}

// TestUpgradeWithholdsConfigBeforeHolding checks that chalkctl decides early not to deliver config
// if the first node refuses to show its own. It then asks for no passwords, and the upgrade
// continues without config.
func TestUpgradeWithholdsConfigBeforeHolding(t *testing.T) {
	l := newUpgradeLab(t, 1)
	l.configDenied = true
	img := testUpgradeImage(t, "w-metal", "0.2.0")
	withPasswordVolume(t, l, "w1", "w2")
	prompts := recordPrompts(l)
	l.nodes["w1"].staged, l.nodes["w1"].stagedRoot, l.nodes["w1"].stagedConfig = "0.2.0", rootOf(t, img), "{}"
	if err := l.upgrade(img, "w1", "w2"); err != nil {
		t.Fatalf("%v\n%s", err, l.ta.stdout)
	}
	events := l.takeEvents()
	if slices.Contains(events, "w1 upgrade") || !slices.Contains(events, "w2 upgrade") {
		t.Errorf("events %q, want the image sent to w2 alone", events)
	}
	if len(*prompts) != 0 {
		t.Errorf("asked %q", *prompts)
	}
	if out := l.ta.stdout.String(); !strings.Contains(out, "w1 refuses to show its config to these credentials") {
		t.Errorf("output:\n%s", out)
	}
	if v := l.images(); v["w1"] != "0.2.0" || v["w2"] != "0.2.0" {
		t.Errorf("the nodes run %v", v)
	}
}

// TestUpgradeAsksTheFirstNodeItInstallsForItsConfig checks that chalkctl requests the config of the
// first node that will get the image, not of a node that already runs it.
func TestUpgradeAsksTheFirstNodeItInstallsForItsConfig(t *testing.T) {
	l := newUpgradeLab(t, 1)
	img := testUpgradeImage(t, "w-metal", "0.2.0")
	withPasswordVolume(t, l, "w1", "w2")
	prompts := recordPrompts(l)
	l.nodes["w1"].image, l.nodes["w1"].root = "0.2.0", rootOf(t, img)
	l.configErrs = map[string]error{"w2": connect.NewError(connect.CodePermissionDenied, "GetConfig needs the admin role")}
	if err := l.upgrade(img, "w1", "w2", "--until", "activate"); err != nil {
		t.Fatalf("%v\n%s", err, l.ta.stdout)
	}
	if asked := l.asked(); asked["w2"] == 0 {
		t.Errorf("asked %v for their config, want w2", asked)
	}
	if len(*prompts) != 0 {
		t.Errorf("asked %q", *prompts)
	}
	if line := "w2 refuses to show its config to these credentials; config not delivered, each node gives the image its pending config, else carries its own over\n"; strings.Count(l.ta.stdout.String(), line) != 1 {
		t.Errorf("output:\n%s\nwant %q once", l.ta.stdout, line)
	}
	if n := l.nodes["w2"]; n.staged != "0.2.0" || n.stagedConfig != "" {
		t.Errorf("w2 stages %q with the config %q, want 0.2.0 without config", n.staged, n.stagedConfig)
	}
}

// TestUpgradeStopsWhenTheFirstNodeCannotShowItsConfig checks that the run stops if the config of
// the first node to be installed cannot be read. No password is requested and no node is held
// before that.
func TestUpgradeStopsWhenTheFirstNodeCannotShowItsConfig(t *testing.T) {
	l := newUpgradeLab(t, 1)
	img := testUpgradeImage(t, "w-metal", "0.2.0")
	withPasswordVolume(t, l, "w1")
	prompts := recordPrompts(l)
	l.configErrs = map[string]error{"w1": connect.NewError(connect.CodeUnavailable, "the node is busy")}
	err := l.upgrade(img, "w1")
	if connect.CodeOf(err) != connect.CodeUnavailable {
		t.Fatalf("upgrade = %v, want w1's error", err)
	}
	if len(*prompts) != 0 {
		t.Errorf("asked %q", *prompts)
	}
	if events := l.takeEvents(); len(events) != 0 {
		t.Errorf("events %q, want none", events)
	}
	if n := l.nodes["w1"]; n.staged != "" {
		t.Errorf("w1 stages %q", n.staged)
	}
}

// TestUpgradeAsksNoPasswordOfANodeItDoesNotInstall checks that no fallback password is requested
// for a node that gets neither the image nor a config, because it already has both.
func TestUpgradeAsksNoPasswordOfANodeItDoesNotInstall(t *testing.T) {
	l := newUpgradeLab(t, 1)
	img := testUpgradeImage(t, "w-metal", "0.2.0")
	withPasswordVolume(t, l, "w1", "w2")
	prompts := recordPrompts(l)
	l.nodes["w1"].image, l.nodes["w1"].root, l.nodes["w1"].config = "0.2.0", rootOf(t, img), l.fleetConfig("w1")
	l.nodes["w2"].staged, l.nodes["w2"].stagedRoot, l.nodes["w2"].stagedConfig = "0.2.0", rootOf(t, img), l.fleetConfig("w2")
	if err := l.upgrade(img, "w1", "w2", "--until", "activate"); err != nil {
		t.Fatalf("%v\n%s", err, l.ta.stdout)
	}
	if len(*prompts) != 0 {
		t.Errorf("asked %q", *prompts)
	}
	if events := l.takeEvents(); slices.Contains(events, "w1 upgrade") || slices.Contains(events, "w2 upgrade") {
		t.Errorf("events %q, want no image sent", events)
	}
}

// withPasswordVolume adds a fallback password and an encrypted volume to the config of the given
// nodes. The nodes do not have that volume yet.
func withPasswordVolume(t *testing.T, l *upgradeLab, names ...string) {
	t.Helper()
	volume := "apiVersion: storage.chalkos.dev/v1alpha1\nkind: Volume\nmetadata: {name: data}\nspec: {size: 1G, format: ext4, mountPoint: /srv/data, encryption: {mode: tpm2}}\n"
	for _, name := range names {
		path := filepath.Join(l.ta.dir, "nodes", name+".yaml")
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		writeFile(t, path, strings.Replace(string(data), n1SystemDisk, passwordSystemDisk, 1)+"---\n"+volume)
	}
}

// recordPrompts records each terminal prompt as an event of the lab. The slice it returns collects
// them too.
func recordPrompts(l *upgradeLab) *[]string {
	var prompts []string
	read := l.ta.readSecret
	l.ta.readSecret = func(ctx context.Context, prompt string) ([]byte, error) {
		l.record("prompt %s", prompt)
		l.mu.Lock()
		prompts = append(prompts, prompt)
		l.mu.Unlock()
		return read(ctx, prompt)
	}
	return &prompts
}

// TestUpgradeAsksForPasswordsBeforeHolding checks that the fallback password of each node is
// requested, one after the other, before any node is held.
func TestUpgradeAsksForPasswordsBeforeHolding(t *testing.T) {
	l := newUpgradeLab(t, 1)
	withPasswordVolume(t, l, "w1", "w2")
	l.ta.answers = []string{"one", "one", "two", "two"}
	recordPrompts(l)
	if err := l.upgrade(testUpgradeImage(t, "w-metal", "0.2.0"), "w1", "w2", "--max-unavailable", "2"); err != nil {
		t.Fatalf("%v\n%s", err, l.ta.stdout)
	}
	events := l.takeEvents()
	want := []string{
		"prompt Password that unlocks w1 when its TPM fails: ", "prompt Repeat the password: ",
		"prompt Password that unlocks w2 when its TPM fails: ", "prompt Repeat the password: ",
	}
	if len(events) < len(want) || !slices.Equal(events[:len(want)], want) {
		t.Errorf("events %q, want the prompts first, w1's then w2's", events)
	}
	if v := l.images(); v["w1"] != "0.2.0" || v["w2"] != "0.2.0" {
		t.Errorf("the nodes run %v", v)
	}
	for name, password := range map[string]string{"w1": "one", "w2": "two"} {
		if got := l.nodes[name].secret; got != password {
			t.Errorf("%s was sent the fallback secret %q, want %q", name, got, password)
		}
	}
}

// TestUpgradeChecksTheConfigBeforeHolding checks that an image is refused before any node changes
// if the cluster files' config does not suit it.
func TestUpgradeChecksTheConfigBeforeHolding(t *testing.T) {
	l := newUpgradeLab(t, 1)
	img := testUpgradeImage(t, "w-metal", "0.2.0")
	if err := os.Remove(filepath.Join(img, "schemas", "networkd.chalkos.dev_v1alpha1_Network.json")); err != nil {
		t.Fatal(err)
	}
	err := l.upgrade(img, "w1")
	if err == nil || !strings.Contains(err.Error(), `does not accept kind "Network"`) {
		t.Fatalf("upgrade = %v, want the config refused for an image without networkd's Network", err)
	}
	if events := l.takeEvents(); len(events) != 0 {
		t.Errorf("the nodes were asked %q", events)
	}
}

// TestUpgradeChecksEveryNodesConfigFirst checks that no node is held or receives the image if the
// config of any node does not suit it. That includes the nodes before the one with the unsuitable
// config.
func TestUpgradeChecksEveryNodesConfigFirst(t *testing.T) {
	l := newUpgradeLab(t, 1)
	path := filepath.Join(l.ta.dir, "nodes", "w2.yaml")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, path, strings.Replace(string(data), "spec: {network: {address:", "spec: {network: {gatway: 10.0.0.1, address:", 1))
	err = l.upgrade(testUpgradeImage(t, "w-metal", "0.2.0"), "w1", "w2")
	if err == nil || !strings.Contains(err.Error(), "w2") || !strings.Contains(err.Error(), "gatway") {
		t.Fatalf("upgrade = %v, want w2's config refused", err)
	}
	if events := l.takeEvents(); len(events) != 0 {
		t.Errorf("the nodes were asked %q", events)
	}
}

// TestUpgradeChecksTheImage checks that an image without a name, or with an image version in its
// UKI, is refused before any node changes.
func TestUpgradeChecksTheImage(t *testing.T) {
	l := newUpgradeLab(t, 3)
	for _, tc := range []struct {
		name string
		img  string
		want string
	}{
		{"an image version", testImageOf(t, "w-metal", "metal", "0.2.0", 512, func(o map[string]string) { o["IMAGE_VERSION"] = "0.2.0" }), "the image's UKI: the UKI's os-release sets IMAGE_VERSION to \"0.2.0\""},
		{"an image without a name", testUpgradeImage(t, "", "0.2.0"), "the image names no image name or platform in its os-release"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := l.upgrade(tc.img)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("upgrade = %v, want %q", err, tc.want)
			}
			if got := l.takeEvents(); len(got) != 0 {
				t.Errorf("asked %q", got)
			}
		})
	}
	if err := l.upgrade(testUpgradeImage(t, "w-metal", "0.2.0")); err != nil {
		t.Fatal(err)
	}
}

// TestUpgradeRetriesAFailedImage checks that --retry-failed installs an image again that a node
// fell back from. It does so once per run, so a second fallback stops the run.
func TestUpgradeRetriesAFailedImage(t *testing.T) {
	l := newUpgradeLab(t, 3)
	l.unhealthy["0.3.0"] = true
	img := testUpgradeImage(t, "w-metal", "0.3.0")
	if err := l.upgrade(img); err == nil || !strings.Contains(err.Error(), "rolled back to 010101010101") {
		t.Fatalf("upgrade = %v", err)
	}
	l.takeEvents()
	// The image is still unhealthy. It is tried once more, and then the run stops.
	if err := l.upgrade(img, "--retry-failed"); err == nil || !strings.Contains(err.Error(), "w1: upgrade to "+shortOf(t, img)+" failed: rolled back to 010101010101") {
		t.Fatalf("a retry of an image that stays unhealthy = %v", err)
	}
	if got := l.takeEvents(); !slices.Equal(got, []string{"w1 upgrade", "w1 hold", "w1 activate", "w1 reboot"}) {
		t.Errorf("events %q", got)
	}
	// The image is healthy now, as if the failure had a temporary cause outside the image.
	l.unhealthy["0.3.0"] = false
	if err := l.upgrade(img, "--retry-failed"); err != nil {
		t.Fatalf("%v\n%s", err, l.ta.stdout)
	}
	if !strings.Contains(l.ta.stdout.String(), "w1: fell back from "+shortOf(t, img)+" before; trying it again") {
		t.Errorf("output:\n%s", l.ta.stdout)
	}
	for _, w := range []string{"w1", "w2", "w3"} {
		if v := l.images()[w]; v != "0.3.0" {
			t.Errorf("%s runs %s", w, v)
		}
	}
}

// TestUpgradeHoldsOnlyNodesOfTheFlavor checks that the policy does not hold or release a node of
// another flavor.
func TestUpgradeHoldsOnlyNodesOfTheFlavor(t *testing.T) {
	l := newUpgradeLab(t, 3)
	l.nodes["w1"].flavor = "other"
	if err := l.upgrade(testUpgradeImage(t, "w-metal", "0.2.0"), "w1"); err != nil {
		t.Fatalf("%v\n%s", err, l.ta.stdout)
	}
	events := l.takeEvents()
	if !slices.Contains(events, "w1 upgrade") {
		t.Errorf("w1 was not upgraded: %q", events)
	}
	if slices.Contains(events, "w1 hold") || slices.Contains(events, "w1 release") {
		t.Errorf("a node of another flavor was held: %q", events)
	}
}

// TestUpgradeAsksOnlyCoordinatorsOfTheFlavor checks that a coordinator from --address is used to
// hold a node only if it has the policy's flavor.
func TestUpgradeAsksOnlyCoordinatorsOfTheFlavor(t *testing.T) {
	l := newUpgradeLab(t, 1)
	config := l.ta.writeConfig(t, "ops", pki.RoleOperator, time.Hour, time.Now())
	upgrade := func() error {
		args := []string{"upgrade", "--image", testUpgradeImage(t, "w-metal", "0.2.0"), "--client", config, "w1"}
		return l.ta.run(context.Background(), append(args, l.addressArgs("cp1", "w1")...))
	}
	l.nodes["cp1"].flavor = "other"
	if err := upgrade(); err == nil || !strings.Contains(err.Error(), "give a coordinator's address with --address") {
		t.Errorf("upgrade through a node of another flavor = %v", err)
	}
	l.nodes["cp1"].flavor = secretstest.Flavor
	if err := upgrade(); err != nil {
		t.Fatalf("%v\n%s", err, l.ta.stdout)
	}
	if events := l.takeEvents(); !slices.Contains(events, "w1 hold") {
		t.Errorf("w1 was not held: %q", events)
	}
}

// TestUpgradeContinuesOnceReady checks a node that booted the image but was still held when a run
// stopped. The next run releases it only once its flavor finds it ready.
func TestUpgradeContinuesOnceReady(t *testing.T) {
	l := newUpgradeLab(t, 3)
	img := testUpgradeImage(t, "w-metal", "0.2.0")
	if err := l.upgrade(img, "w1"); err != nil {
		t.Fatal(err)
	}
	// Simulate a run that stopped before it released w1, which is not ready.
	l.held["w1"] = true
	l.notReady["w1"] = true
	l.takeEvents()
	if err := l.upgrade(img, "w1", "--timeout", "200ms"); err == nil || !strings.Contains(err.Error(), "it is not ready") {
		t.Fatalf("upgrade = %v", err)
	}
	if got := l.takeEvents(); len(got) != 0 || !l.held["w1"] {
		t.Errorf("events %q; w1 held %v", got, l.held["w1"])
	}
	l.notReady["w1"] = false
	if err := l.upgrade(img, "w1"); err != nil {
		t.Fatal(err)
	}
	if got := l.takeEvents(); !slices.Equal(got, []string{"w1 release"}) {
		t.Errorf("events %q", got)
	}
}

// TestUpgradeComparesRootHashes checks that the image is sent to nodes that run or staged a
// different build with the same name.
func TestUpgradeComparesRootHashes(t *testing.T) {
	l := newUpgradeLab(t, 3)
	img := testUpgradeImage(t, "w-metal", "0.2.0")
	l.nodes["w1"].image, l.nodes["w1"].root = "0.2.0", bytes.Repeat([]byte{2}, 32)
	l.nodes["w3"].staged, l.nodes["w3"].stagedRoot = "0.2.0", bytes.Repeat([]byte{9}, 32)
	if err := l.upgrade(img); err != nil {
		t.Fatalf("%v\n%s", err, l.ta.stdout)
	}
	events := l.takeEvents()
	for _, w := range []string{"w1", "w3"} {
		if !slices.Contains(events, w+" upgrade") {
			t.Errorf("events %q, want the image sent to %s", events, w)
		}
		if n := l.nodes[w]; !bytes.Equal(n.root, rootOf(t, img)) {
			t.Errorf("%s runs the root hash %x", w, n.root)
		}
	}
}

// TestUpgradeSkipsOtherPlatforms checks that an image is only installed on nodes of its platform.
// Nodes that run an image of its name on another platform are skipped with a message. If such a
// node is given on the command line, the run stops.
func TestUpgradeSkipsOtherPlatforms(t *testing.T) {
	l := newUpgradeLab(t, 3)
	l.nodes["w3"].platform = "kvm"
	img := testUpgradeImage(t, "w-metal", "0.2.0")
	if err := l.upgrade(img); err != nil {
		t.Fatalf("%v\n%s", err, l.ta.stdout)
	}
	if v := l.images(); v["w1"] != "0.2.0" || v["w2"] != "0.2.0" || v["w3"] != "0.1.0" {
		t.Errorf("the workers run %v", v)
	}
	if out := l.ta.stdout.String(); !strings.Contains(out, "skipping w3 (kvm): the image is built for metal") {
		t.Errorf("output:\n%s", out)
	}
	l.takeEvents()
	if err := l.upgrade(img, "w3"); err == nil || !strings.Contains(err.Error(), "w3 runs on kvm; the image is built for metal") {
		t.Errorf("upgrade of w3 = %v", err)
	}
	if got := l.takeEvents(); len(got) != 0 {
		t.Errorf("asked %q", got)
	}
}

// TestUpgradeStopsAtAnotherPlatform checks an upgrade without --image. If a node's platform differs
// from that of its image in the cluster files, the run stops before any node receives anything.
func TestUpgradeStopsAtAnotherPlatform(t *testing.T) {
	l := newUpgradeLab(t, 3)
	l.nodes["w2"].platform = "kvm"
	l.useFleet(t, map[string]string{"w-metal": testUpgradeImage(t, "w-metal", "0.2.0")})
	want := "w2 runs an image built for kvm, but its image w-metal is built for metal; changing a node's platform is a reinstall"
	if err := l.run("upgrade", "w1", "w2"); err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("upgrade of the cluster files' images = %v, want %q", err, want)
	}
	if got := l.takeEvents(); len(got) != 0 {
		t.Errorf("asked %q", got)
	}
}

// TestUpgradeWithAClientFileAlone checks an upgrade without cluster files. It upgrades the nodes
// from --address that run an image of the same name.
func TestUpgradeWithAClientFileAlone(t *testing.T) {
	l := newUpgradeLab(t, 3)
	config := l.ta.writeConfig(t, "ops", pki.RoleAdmin, time.Hour, time.Now())
	addressed := func(args ...string) []string { return append(args, l.addressArgs()...) }
	if err := l.ta.run(context.Background(), addressed("upgrade", "--client", config)); err == nil || !strings.Contains(err.Error(), "pass --image") {
		t.Errorf("upgrade with a client file alone, without --image = %v", err)
	}
	if err := l.ta.run(context.Background(), []string{"upgrade", "--image", testUpgradeImage(t, "w-metal", "0.2.0"), "--client", config}); err == nil || !strings.Contains(err.Error(), "--address NODE=ADDR") {
		t.Errorf("upgrade without cluster files or addresses = %v", err)
	}
	// A member is held through a coordinator. Without cluster files, the coordinator is only known
	// if --address includes it.
	err := l.ta.run(context.Background(), []string{"upgrade", "--image", testUpgradeImage(t, "w-metal", "0.2.0"), "--client", config, "--address", "w1=" + l.addrs["w1"]})
	if err == nil || !strings.Contains(err.Error(), "give a coordinator's address with --address") {
		t.Errorf("upgrade of a member without a coordinator's address = %v", err)
	}
	if got := l.takeEvents(); len(got) != 0 {
		t.Errorf("asked %q", got)
	}
	if err := l.ta.run(context.Background(), addressed("upgrade", "--image", testUpgradeImage(t, "w-metal", "0.2.0"), "--client", config, "--yes")); err != nil {
		t.Fatalf("%v\n%s", err, l.ta.stdout)
	}
	if v := l.images(); v["w1"] != "0.2.0" || v["w2"] != "0.2.0" || v["w3"] != "0.2.0" || v["cp1"] != "0.1.0" || v["n1"] != "0.1.0" {
		t.Errorf("the nodes run %v", v)
	}
	if out := l.ta.stdout.String(); !strings.Contains(out, "w1: no cluster files to compare the config with; the node gives the image its pending config, else carries its own over") {
		t.Errorf("output lacks the line without cluster files:\n%s", out)
	}
}

// TestUpgradeNamedNodeOfAnotherImage checks that a node given on the command line can get an image
// with another name. An upgrade may change which image a node runs, and the node checks its config
// against the new image.
func TestUpgradeNamedNodeOfAnotherImage(t *testing.T) {
	l := newUpgradeLab(t, 3)
	if err := l.upgrade(testUpgradeImage(t, "w-metal", "0.2.0"), "cp1"); err != nil {
		t.Fatalf("%v\n%s", err, l.ta.stdout)
	}
	if v := l.images(); v["cp1"] != "0.2.0" || v["cp2"] != "0.1.0" || v["w1"] != "0.1.0" {
		t.Errorf("the nodes run %v", v)
	}
	if want := "cp1 runs the image cp-metal; it gets w-metal"; !strings.Contains(l.ta.stdout.String(), want) {
		t.Errorf("stdout = %q, want %q", l.ta.stdout, want)
	}
}

// TestUpgradeWithAnImageGivesItToTheNodesOfItsName checks that an image is only installed on nodes
// that run one of the same name. If no node runs one, the upgrade is refused before any node
// receives anything.
func TestUpgradeWithAnImageGivesItToTheNodesOfItsName(t *testing.T) {
	l := newUpgradeLab(t, 3)
	l.nodes["w2"].imageName = "plain-metal"
	if err := l.upgrade(testUpgradeImage(t, "w-metal", "0.2.0")); err != nil {
		t.Fatalf("%v\n%s", err, l.ta.stdout)
	}
	if v := l.images(); v["w1"] != "0.2.0" || v["w2"] != "0.1.0" || v["w3"] != "0.2.0" || v["cp1"] != "0.1.0" || v["n1"] != "0.1.0" {
		t.Errorf("the nodes run %v", v)
	}
	l.takeEvents()
	want := "the cluster has no node running the image node-metal"
	if err := l.upgrade(testUpgradeImage(t, "node-metal", "0.3.0")); err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("upgrade with an image no node runs = %v, want %q", err, want)
	}
	if got := l.takeEvents(); len(got) != 0 {
		t.Errorf("asked %q", got)
	}
}

// versionOf returns the version of a delivered config, or "" for an empty one.
func versionOf(text string) string {
	if text == "" {
		return ""
	}
	docs, err := config.Parse(strings.NewReader(text))
	if err != nil {
		return "unparsable"
	}
	v, _ := config.Hash(docs)
	return v
}

// fleetConfig returns the node's config from the cluster files, in the form chalkctl delivers it.
func (l *upgradeLab) fleetConfig(name string) string {
	l.t.Helper()
	set, err := fleet.Load(context.Background(), l.fleetFile, fleet.Options{})
	if err != nil {
		l.t.Fatal(err)
	}
	fc, err := set.NodeCluster(name)
	if err != nil {
		l.t.Fatal(err)
	}
	c, err := (&app{}).loadCluster(context.Background(), ctlflavor.ClusterFlags{File: l.fleetFile, Cluster: fc.Name()}, name)
	if err != nil {
		l.t.Fatal(err)
	}
	nc, err := c.config(name)
	if err != nil {
		l.t.Fatal(err)
	}
	e, err := config.Encode(nc.Documents)
	if err != nil {
		l.t.Fatal(err)
	}
	return e.Text
}

// TestUpgradeSendsTheConfig checks that each node receives its config from the cluster files
// together with the image. The node stores it for that image.
func TestUpgradeSendsTheConfig(t *testing.T) {
	l := newUpgradeLab(t, 1)
	if err := l.upgrade(testUpgradeImage(t, "w-metal", "0.2.0"), "w1", "--until", "activate"); err != nil {
		t.Fatalf("%v\n%s", err, l.ta.stdout)
	}
	if got := l.nodes["w1"].stagedConfig; got == "" || got != l.fleetConfig("w1") {
		t.Errorf("w1 was sent the config %q, want the cluster files'", got)
	}
}

// TestUpgradeSendsAStagedImageAgainForItsConfig checks a node that has already staged the image.
// The image is sent again only if its stored config differs from the cluster files, so that the
// node replaces it.
func TestUpgradeSendsAStagedImageAgainForItsConfig(t *testing.T) {
	l := newUpgradeLab(t, 1)
	img := testUpgradeImage(t, "w-metal", "0.2.0")
	l.nodes["w1"].staged, l.nodes["w1"].stagedRoot, l.nodes["w1"].stagedConfig = "0.2.0", rootOf(t, img), "{}"
	if err := l.upgrade(img, "w1", "--until", "activate"); err != nil {
		t.Fatalf("%v\n%s", err, l.ta.stdout)
	}
	if got := l.takeEvents(); !slices.Equal(got, []string{"w1 upgrade", "w1 activate"}) {
		t.Errorf("events %q, want the image sent again", got)
	}
	if got := l.nodes["w1"].stagedConfig; got != l.fleetConfig("w1") {
		t.Errorf("w1 keeps the config %q, want the cluster files'", got)
	}
	if err := l.upgrade(img, "w1", "--until", "activate"); err != nil {
		t.Fatal(err)
	}
	if got := l.takeEvents(); len(got) != 0 {
		t.Errorf("events %q, want the staged image left alone", got)
	}
}

// ApplyConfig stores the config for the running image, or with Staged for the staged image. If
// Staged is set and no image is staged, the config becomes pending. Config for the running image
// also replaces the config of the staged image, or the pending one. A dry run reports the plan for
// both.
func (n *upgradeFake) ApplyConfig(ctx context.Context, req *nodev1.ApplyConfigRequest) (*nodev1.ApplyConfigResponse, error) {
	if err := needsAdmin(ctx, "ApplyConfig"); err != nil {
		return nil, err
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	switch {
	case req.DiscardPending:
		var p *nodev1.PendingConfig
		if n.pending != "" {
			p = &nodev1.PendingConfig{Version: versionOf(n.pending), Since: timestamppb.New(pendingSince)}
		}
		n.pending = ""
		n.lab.record("%s discard pending", n.name)
		return &nodev1.ApplyConfigResponse{Pending: p}, nil
	case req.Staged && n.staged == "" && req.FallbackSecret != "":
		return nil, connect.NewError(connect.CodeInvalidArgument, "a pending config is stored without the fallback secret")
	case req.Staged && n.staged == "" && req.DryRun:
		return &nodev1.ApplyConfigResponse{Pending: &nodev1.PendingConfig{Version: versionOf(req.Config)}}, nil
	case req.Staged && n.staged == "":
		n.pending = req.Config
		n.lab.record("%s config apply pending", n.name)
		return &nodev1.ApplyConfigResponse{Pending: &nodev1.PendingConfig{Version: versionOf(n.pending), Since: timestamppb.New(pendingSince)}}, nil
	case req.Staged && req.DryRun:
		// The staged image checks the config and plans its version, but nothing is stored.
		plan := &nodev1.Plan{Version: versionOf(req.Config), Replaces: versionOf(n.stagedConfig)}
		return &nodev1.ApplyConfigResponse{Plan: plan, Changes: []*nodev1.StorageChange{{Volume: "extra", Reason: "new"}}}, nil
	case req.DryRun:
		resp := &nodev1.ApplyConfigResponse{Plan: &nodev1.Plan{Version: versionOf(req.Config), Replaces: versionOf(n.config)}}
		switch {
		case n.staged != "":
			resp.Staged = &nodev1.StagedSlot{Version: versionOf(req.Config), Replaces: versionOf(n.stagedConfig)}
		case n.pending != "":
			resp.Pending = &nodev1.PendingConfig{Version: versionOf(req.Config)}
		}
		return resp, nil
	case !req.Staged:
		if err := n.lab.refusedConfig(n.name); err != nil {
			return nil, err
		}
		if req.Try != nil {
			n.trial = &nodev1.ConfigTrial{Version: versionOf(req.Config), PreviousVersion: versionOf(n.config), Deadline: timestamppb.New(time.Now().Add(req.Try.AsDuration()))}
			n.trialPrevious = n.config
		}
		n.config = req.Config
		if ms := req.Materials; ms != nil {
			index, err := materials.IndexOf(ms)
			if err != nil {
				return nil, err
			}
			n.materials = index.Status()
		}
		resp := &nodev1.ApplyConfigResponse{}
		switch {
		case n.staged != "":
			resp.Staged = &nodev1.StagedSlot{Version: versionOf(req.Config), Replaces: versionOf(n.stagedConfig)}
			n.stagedConfig = req.Config
		case n.pending != "":
			n.pending = req.Config
			resp.Pending = &nodev1.PendingConfig{Version: versionOf(n.pending), Since: timestamppb.New(pendingSince)}
		}
		n.lab.record("%s config apply staged=false", n.name)
		n.lab.mu.Lock()
		if k := n.lab.dropAfterDelivery[n.name]; k > 0 {
			if n.lab.unreachable == nil {
				n.lab.unreachable = map[string]int{}
			}
			n.lab.unreachable[n.name] = k
		}
		if n.lab.hangAfterDelivery == n.name {
			n.lab.hanging = n.name
		}
		n.lab.mu.Unlock()
		return resp, nil
	default:
		n.stagedConfig = req.Config
	}
	n.lab.record("%s config apply staged=%v", n.name, req.Staged)
	return &nodev1.ApplyConfigResponse{}, nil
}

// Contract returns the contract of the running image. It has the fixture schemas and, for the lab's
// flavored images, the materials that the lab declares.
func (n *upgradeFake) Contract(context.Context, *nodev1.ContractRequest) (*nodev1.ContractResponse, error) {
	resp := &nodev1.ContractResponse{Platform: n.platform, Schemas: n.lab.schemas}
	if flavored(n.imageName) {
		resp.Secrets = n.lab.declarations
	}
	return resp, nil
}

// applyConfig runs chalkctl config apply on the lab's node with the given args.
func (l *upgradeLab) applyConfig(name string, args ...string) error {
	l.ta.stdout.Reset()
	l.ta.stderr.Reset()
	// With the other nodes' addresses given, the run's fence does not wait for the addresses in the
	// cluster files.
	return l.ta.run(context.Background(), append(append([]string{"config", "apply", name, "--file", l.fleetFile, "--address", l.addrs[name]}, l.otherAddresses(name)...), args...))
}

// otherAddresses returns the --address flags for every node except the given ones.
func (l *upgradeLab) otherAddresses(names ...string) []string {
	return l.addressArgs(slices.DeleteFunc(slices.Sorted(maps.Keys(l.addrs)), func(n string) bool { return slices.Contains(names, n) })...)
}

// TestApplyConfigStaged checks that config apply --staged delivers the cluster files' config for
// the staged image. The config is checked against the image from the cluster files.
func TestApplyConfigStaged(t *testing.T) {
	l := newUpgradeLab(t, 1)
	img := testUpgradeImage(t, "w-metal", "0.2.0")
	// Build the other nodes' images too, so that the delivery prints no warnings about them.
	l.useFleet(t, map[string]string{"cp-metal": testUpgradeImage(t, "cp-metal", "0.1.0"), "plain-metal": testUpgradeImage(t, "plain-metal", "0.1.0"), "w-metal": img})
	// n1 runs a plain image and is moved to its own cluster, so that w1's fixed fields are not
	// compared with it.
	l.splitN1(t)
	apply := func(args ...string) error {
		l.ta.stdout.Reset()
		l.ta.stderr.Reset()
		return l.runLab(append([]string{"config", "apply", "w1"}, args...)...)
	}
	n := l.nodes["w1"]
	n.staged, n.stagedRoot, n.stagedConfig = "0.2.0", rootOf(t, img), "{}"
	if err := apply("--staged"); err != nil {
		t.Fatal(err)
	}
	want := versionOf(l.fleetConfig("w1"))
	if n.stagedConfig != l.fleetConfig("w1") || n.config != "" {
		t.Errorf("w1 keeps %q for the staged image and %q for the running one", n.stagedConfig, n.config)
	}
	if !strings.Contains(l.ta.stdout.String(), "w1 boots config "+want+" with its staged image") {
		t.Errorf("stdout = %q", l.ta.stdout)
	}
	n.stagedConfig = "{}"
	if err := apply("--dry-run"); err != nil {
		t.Fatal(err)
	}
	if line := "w1: staged image's config " + versionOf("{}") + " → " + want + "\n"; !strings.HasSuffix(l.ta.stdout.String(), line) || n.stagedConfig != "{}" {
		t.Errorf("stdout = %q, want it to end with %q", l.ta.stdout, line)
	}
	if err := apply(); err != nil {
		t.Fatal(err)
	}
	if out := l.ta.stdout.String(); !strings.HasSuffix(out, "w1 runs config "+want+"\nw1 boots config "+want+" with its staged image too\n") || n.stagedConfig != l.fleetConfig("w1") || l.ta.stderr.Len() != 0 {
		t.Errorf("stdout = %q, stderr %q", out, l.ta.stderr)
	}
	n.stagedConfig = "{}"
	l.ta.stdout.Reset()
	if err := l.ta.run(context.Background(), []string{"status", "w1", "--cluster", "lab", "--file", l.fleetFile, "--address", l.addrs["w1"]}); err != nil {
		t.Fatal(err)
	}
	for _, line := range []string{"config " + want + " (the cluster files')", "staged config " + versionOf("{}") + " (not the cluster files'; chalkctl config apply --staged w1 delivers it)"} {
		if !strings.Contains(l.ta.stdout.String(), line) {
			t.Errorf("status lacks %q:\n%s", line, l.ta.stdout)
		}
	}
}

// config apply --staged --dry-run prints the diff and plan of the staged slot and changes nothing.
func TestApplyConfigStagedDryRun(t *testing.T) {
	l := newUpgradeLab(t, 1)
	img := testUpgradeImage(t, "w-metal", "0.2.0")
	l.useFleet(t, map[string]string{"w-metal": img})
	n := l.nodes["w1"]
	n.staged, n.stagedRoot, n.stagedConfig = "0.2.0", rootOf(t, img), "{}"
	if err := l.applyConfig("w1", "--staged", "--dry-run"); err != nil {
		t.Fatal(err)
	}
	if n.stagedConfig != "{}" {
		t.Errorf("w1 keeps %q for the staged image, want the config it had", n.stagedConfig)
	}
	want := "w1: staged image's config " + versionOf("{}") + " → " + versionOf(l.fleetConfig("w1")) + "\n" +
		"  storage:  volume extra: new\n"
	if out := l.ta.stdout.String(); !strings.HasSuffix(out, want) || strings.Contains(out, "outputs:") {
		t.Errorf("stdout = %q, want it to end with %q", out, want)
	}
}

// Some rules compare the new config with the node's current one. config apply --staged checks them
// against the running image's config, as the node does. The diff it prints compares with the staged
// image's config.
func TestApplyConfigStagedChecksRulesAgainstTheRunningConfig(t *testing.T) {
	l := newUpgradeLab(t, 1)
	img := testUpgradeImage(t, "w-metal", "0.2.0")
	path := filepath.Join(img, "schemas", "storage.chalkos.dev_v1alpha1_SystemDisk.json")
	var sch map[string]any
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &sch); err != nil {
		t.Fatal(err)
	}
	disk := sch["properties"].(map[string]any)["spec"].(map[string]any)["properties"].(map[string]any)["disk"].(map[string]any)
	serial := disk["properties"].(map[string]any)["serial"].(map[string]any)
	serial["x-chalkos-rules"] = []any{map[string]any{"rule": "self == oldSelf", "message": "the serial is fixed"}}
	data, err := json.Marshal(sch)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, path, string(data))
	l.useFleet(t, map[string]string{"w-metal": img})
	n := l.nodes["w1"]
	want := l.fleetConfig("w1")
	n.staged, n.stagedRoot, n.stagedConfig = "0.2.0", rootOf(t, img), want
	n.config = strings.Replace(want, `"serial":"chalk-target"`, `"serial":"chalk-other"`, 1)
	err = l.applyConfig("w1", "--staged")
	if err == nil || !strings.Contains(err.Error(), `SystemDisk/system: spec.disk.serial: the serial is fixed`) {
		t.Fatalf("err = %v", err)
	}
	if l.ta.stdout.String() != "w1: config unchanged\n" {
		t.Errorf("stdout = %q, want the staged config's diff", l.ta.stdout)
	}
}

// GetConfig returns the config of the running image, or with Staged that of the staged image. It is
// redacted like in chalkd.
func (n *upgradeFake) GetConfig(ctx context.Context, req *nodev1.GetConfigRequest) (*nodev1.GetConfigResponse, error) {
	n.lab.mu.Lock()
	denied, failure := n.lab.configDenied, n.lab.configErrs[n.name]
	if n.lab.configAsked == nil {
		n.lab.configAsked = map[string]int{}
	}
	n.lab.configAsked[n.name]++
	n.lab.mu.Unlock()
	if denied {
		return nil, connect.NewError(connect.CodePermissionDenied, "GetConfig needs the admin role")
	}
	if failure != nil {
		return nil, failure
	}
	if err := needsAdmin(ctx, "GetConfig"); err != nil {
		return nil, err
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	text := n.config
	switch {
	case req.Staged && n.staged != "":
		text = n.stagedConfig
	case req.Staged && n.pending != "":
		text = n.pending
	case req.Staged:
		return nil, connect.NewError(connect.CodeNotFound, "no image is staged, and the node holds no pending config")
	}
	docs, err := config.Parse(strings.NewReader(text))
	if err != nil {
		return nil, err
	}
	e, err := config.Encode(config.Redact(docs).Documents())
	if err != nil {
		return nil, err
	}
	if len(docs) == 0 {
		e.Text = ""
	}
	return &nodev1.GetConfigResponse{Documents: e.Text, Version: versionOf(text)}, nil
}

// TestApplyConfigPrintsWhatItChanges checks that config apply prints a one-line summary of the
// changes before it delivers the config. With --diff it prints the whole diff and delivers nothing.
func TestApplyConfigPrintsWhatItChanges(t *testing.T) {
	l := newUpgradeLab(t, 1)
	l.useFleet(t, map[string]string{"w-metal": testUpgradeImage(t, "w-metal", "0.2.0")})
	n := l.nodes["w1"]
	if err := l.applyConfig("w1"); err != nil {
		t.Fatal(err)
	}
	if want := "w1: config 3 added, 0 removed, 0 changed\n"; !strings.Contains(l.ta.stdout.String(), want) {
		t.Errorf("stdout = %q, want %q", l.ta.stdout, want)
	}
	// The images of the other nodes in the cluster files are not built here. config apply warns
	// about each and still delivers the config.
	if want := "chalkctl: warning: w1: the image of node cp1 cannot be read, so chalkctl compared node w1 with it only on the fields w1's image marks: "; !strings.Contains(l.ta.stderr.String(), want) {
		t.Errorf("stderr = %q, want %q", l.ta.stderr, want)
	}
	l.takeEvents()
	n.config = strings.Replace(n.config, "10.0.0.13/24", "10.0.0.99/24", 1) + "---\n" + `{"apiVersion":"storage.chalkos.dev/v1alpha1","kind":"Volume","metadata":{"name":"old"},"spec":{}}` + "\n"
	if err := l.applyConfig("w1", "--diff"); err != nil {
		t.Fatal(err)
	}
	want := `w1: config 0 added, 1 removed (Volume "old"), 1 changed
~ Network "10-uplink"
    spec.network.address[0]: "10.0.0.99/24" → "10.0.0.13/24"
- Volume "old" (on the node, not in the cluster files)
`
	if l.ta.stdout.String() != want {
		t.Errorf("stdout:\n%s\nwant:\n%s", l.ta.stdout, want)
	}
	if got := l.takeEvents(); len(got) != 0 {
		t.Errorf("--diff delivered: %q", got)
	}
}

// TestUpgradeDiff checks that --diff prints the difference from each node's running config and
// changes nothing. A normal upgrade prints a one-line summary of it before sending the image.
func TestUpgradeDiff(t *testing.T) {
	l := newUpgradeLab(t, 1)
	img := testUpgradeImage(t, "w-metal", "0.2.0")
	l.nodes["w1"].config = l.fleetConfig("w1")
	if err := l.upgrade(img, "--diff"); err != nil {
		t.Fatal(err)
	}
	if got := l.takeEvents(); len(got) != 0 {
		t.Errorf("--diff asked %q", got)
	}
	out := l.ta.stdout.String()
	if !strings.Contains(out, "w1: config unchanged\n") || !strings.Contains(out, "w2: config 3 added, 0 removed, 0 changed\n+ Endpoint \"api\"\n+ Network \"10-uplink\"\n") {
		t.Errorf("output:\n%s", out)
	}
	l.ta.stdout.Reset()
	if err := l.upgrade(img, "w1", "--until", "activate"); err != nil {
		t.Fatal(err)
	}
	if out := l.ta.stdout.String(); !strings.Contains(out, "w1: config unchanged\nw1: installed ") || strings.Contains(out, "when it first boots") {
		t.Errorf("output:\n%s", out)
	}
}

// TestUpgradeRollsBack checks that a rollback boots the nodes' previous image with the same steps
// as an upgrade. A second run changes nothing.
func TestUpgradeRollsBack(t *testing.T) {
	l := newUpgradeLab(t, 3)
	img := testUpgradeImage(t, "w-metal", "0.2.0")
	if err := l.upgrade(img, "w1", "w2"); err != nil {
		t.Fatalf("%v\n%s", err, l.ta.stdout)
	}
	l.takeEvents()
	l.ta.stdout.Reset()
	if err := l.run("upgrade", "--rollback", "w1", "w2"); err != nil {
		t.Fatalf("%v\n%s", err, l.ta.stdout)
	}
	want := []string{"w1 hold", "w1 rollback", "w1 reboot", "w1 release", "w2 hold", "w2 rollback", "w2 reboot", "w2 release"}
	if got := l.takeEvents(); !slices.Equal(got, want) {
		t.Errorf("events %q, want %q", got, want)
	}
	for _, w := range []string{"w1", "w2"} {
		if v := l.images()[w]; v != "0.1.0" {
			t.Errorf("%s runs %s, want 0.1.0", w, v)
		}
	}
	for _, line := range []string{"rolling back 2 nodes to 010101010101: w1, w2", "w1: rolling back to 010101010101",
		"w1: 010101010101 boots next as chalkos_3+3.efi", "w1: runs 010101010101, found healthy", "rolled back 2 nodes to 010101010101"} {
		if !strings.Contains(l.ta.stdout.String(), line) {
			t.Errorf("output lacks %q:\n%s", line, l.ta.stdout)
		}
	}
	// On the second run the nodes already run the image from the rollback, so nothing changes.
	if err := l.run("upgrade", "--rollback", "w1", "w2"); err != nil {
		t.Fatalf("%v\n%s", err, l.ta.stdout)
	}
	if got := l.takeEvents(); len(got) != 0 {
		t.Errorf("a second run asked %q", got)
	}
	if v := l.images()["w1"]; v != "0.1.0" {
		t.Errorf("after a second run w1 runs %s, want 0.1.0", v)
	}
	// Another upgrade undoes the rollback. The next rollback then boots the image from before that
	// upgrade.
	if err := l.upgrade(img, "w1", "w2"); err != nil {
		t.Fatalf("%v\n%s", err, l.ta.stdout)
	}
	if err := l.run("upgrade", "--rollback", "w1", "w2"); err != nil {
		t.Fatalf("%v\n%s", err, l.ta.stdout)
	}
	if v := l.images()["w2"]; v != "0.1.0" {
		t.Errorf("after the upgrade and another rollback w2 runs %s, want 0.1.0", v)
	}
}

// TestUpgradeRollbackContinues checks that running a stopped rollback again takes the remaining
// nodes to the same image.
func TestUpgradeRollbackContinues(t *testing.T) {
	l := newUpgradeLab(t, 3)
	if err := l.upgrade(testUpgradeImage(t, "w-metal", "0.2.0"), "w1", "w2"); err != nil {
		t.Fatalf("%v\n%s", err, l.ta.stdout)
	}
	l.refuseRollback = "w2"
	if err := l.run("upgrade", "--rollback", "w1", "w2"); err == nil || !strings.HasPrefix(err.Error(), "w2: ") {
		t.Fatalf("rollback = %v, want w2's refusal", err)
	}
	l.takeEvents()
	if err := l.run("upgrade", "--rollback", "w1", "w2"); err != nil {
		t.Fatalf("%v\n%s", err, l.ta.stdout)
	}
	if got, want := l.takeEvents(), []string{"w2 hold", "w2 rollback", "w2 reboot", "w2 release"}; !slices.Equal(got, want) {
		t.Errorf("events %q, want %q", got, want)
	}
	for _, w := range []string{"w1", "w2"} {
		if v := l.images()[w]; v != "0.1.0" {
			t.Errorf("%s runs %s, want 0.1.0", w, v)
		}
	}
}

// TestUpgradeRollbackSkipsNodesOnTheTarget checks that nodes already running the rollback's image
// are skipped.
func TestUpgradeRollbackSkipsNodesOnTheTarget(t *testing.T) {
	l := newUpgradeLab(t, 3)
	if err := l.upgrade(testUpgradeImage(t, "w-metal", "0.2.0"), "w1"); err != nil {
		t.Fatalf("%v\n%s", err, l.ta.stdout)
	}
	l.takeEvents()
	l.uncountedRollback = true
	l.ta.stdout.Reset()
	if err := l.run("upgrade", "--rollback", "--yes"); err != nil {
		t.Fatalf("%v\n%s", err, l.ta.stdout)
	}
	if got, want := l.takeEvents(), []string{"w1 hold", "w1 rollback", "w1 reboot", "w1 release"}; !slices.Equal(got, want) {
		t.Errorf("events %q, want %q", got, want)
	}
	for _, line := range []string{"w1: 010101010101 boots next as chalkos_3.efi, without boot counting", "w1: runs 010101010101, found healthy; its boots are not counted\n"} {
		if !strings.Contains(l.ta.stdout.String(), line) {
			t.Errorf("output lacks %q:\n%s", line, l.ta.stdout)
		}
	}
}

// TestUpgradeRollbackRefuses checks that a rollback is refused if the nodes do not all have the
// same previous image, or if conflicting flags are given.
func TestUpgradeRollbackRefuses(t *testing.T) {
	l := newUpgradeLab(t, 3)
	if err := l.run("upgrade", "--rollback", "--yes"); err == nil || !strings.Contains(err.Error(), "no node keeps a previous image to roll back to") {
		t.Errorf("without previous images: %v", err)
	}
	if err := l.upgrade(testUpgradeImage(t, "w-metal", "0.2.0"), "w1", "w2"); err != nil {
		t.Fatalf("%v\n%s", err, l.ta.stdout)
	}
	if err := l.upgrade(testUpgradeImage(t, "w-metal", "0.3.0"), "w1"); err != nil {
		t.Fatalf("%v\n%s", err, l.ta.stdout)
	}
	l.takeEvents()
	err := l.run("upgrade", "--rollback", "w1", "w2")
	if err == nil || !strings.Contains(err.Error(), "the nodes roll back to different images: ") || !strings.Contains(err.Error(), "roll them back separately by naming their nodes") {
		t.Errorf("different previous images: %v", err)
	}
	l.nodes["n1"].root = bytes.Repeat([]byte{9}, 32)
	if err := l.run("upgrade", "--rollback", "w2", "n1"); err == nil || !strings.Contains(err.Error(), "n1 does not run 010101010101, which the other nodes roll back to, and keeps no previous image") {
		t.Errorf("a node off the target without a previous image: %v", err)
	}
	if got := l.takeEvents(); len(got) != 0 {
		t.Errorf("refused runs asked %q", got)
	}
	img := testUpgradeImage(t, "w-metal", "0.4.0")
	for _, args := range [][]string{{"--image", img}, {"--diff"}, {"--retry-failed"}} {
		if err := l.run(append([]string{"upgrade", "--rollback"}, args...)...); err == nil || !strings.Contains(err.Error(), "--rollback") {
			t.Errorf("--rollback %s = %v, want a usage error", args[0], err)
		}
	}
}

// TestUpgradeRollbackWithoutAReboot checks that a rollback with --until activate stages the
// previous image without holding or rebooting the node.
func TestUpgradeRollbackWithoutAReboot(t *testing.T) {
	l := newUpgradeLab(t, 3)
	if err := l.upgrade(testUpgradeImage(t, "w-metal", "0.2.0"), "w1"); err != nil {
		t.Fatalf("%v\n%s", err, l.ta.stdout)
	}
	l.takeEvents()
	l.ta.stdout.Reset()
	if err := l.run("upgrade", "--rollback", "w1", "--until", "activate"); err != nil {
		t.Fatalf("%v\n%s", err, l.ta.stdout)
	}
	if got, want := l.takeEvents(), []string{"w1 rollback"}; !slices.Equal(got, want) {
		t.Errorf("events %q, want %q", got, want)
	}
	if line := "staged 010101010101 on 1 node; it boots with their next reboot"; !strings.Contains(l.ta.stdout.String(), line) {
		t.Errorf("output lacks %q:\n%s", line, l.ta.stdout)
	}
	l.ta.stdout.Reset()
	if err := l.run("upgrade", "--rollback", "w1"); err != nil {
		t.Fatalf("%v\n%s", err, l.ta.stdout)
	}
	if got, want := l.takeEvents(), []string{"w1 hold", "w1 reboot", "w1 release"}; !slices.Equal(got, want) {
		t.Errorf("events %q, want %q", got, want)
	}
	if line := "w1: 010101010101 is staged already"; !strings.Contains(l.ta.stdout.String(), line) {
		t.Errorf("output lacks %q:\n%s", line, l.ta.stdout)
	}
	if v := l.images()["w1"]; v != "0.1.0" {
		t.Errorf("w1 runs %s, want 0.1.0", v)
	}
}

// TestUpgradeRollbackWithoutFleetDocuments checks a rollback of the nodes from --address. It needs
// no cluster files, because it installs no image and delivers no config.
func TestUpgradeRollbackWithoutFleetDocuments(t *testing.T) {
	l := newUpgradeLab(t, 1)
	if err := l.upgrade(testUpgradeImage(t, "w-metal", "0.2.0"), "w1"); err != nil {
		t.Fatalf("%v\n%s", err, l.ta.stdout)
	}
	l.takeEvents()
	l.ta.stdout.Reset()
	if err := l.ta.run(context.Background(), append([]string{"upgrade", "--rollback"}, l.addressArgs("cp1", "w1")...)); err != nil {
		t.Fatalf("%v\n%s", err, l.ta.stdout)
	}
	if v := l.images()["w1"]; v != "0.1.0" {
		t.Errorf("w1 runs %s, want 0.1.0", v)
	}
	if got := l.takeEvents(); !slices.Contains(got, "w1 rollback") || !slices.Contains(got, "w1 reboot") {
		t.Errorf("events %q, want w1 rolled back and rebooted", got)
	}
	if line := "rolled back 2 nodes to 010101010101"; !strings.Contains(l.ta.stdout.String(), line) {
		t.Errorf("output lacks %q:\n%s", line, l.ta.stdout)
	}
}

// TestUpgradeRollbackFallsBack checks a node that falls back from the rollback's image. The run
// stops there, the error says which image the node fell back to, and the node stays held.
func TestUpgradeRollbackFallsBack(t *testing.T) {
	l := newUpgradeLab(t, 3)
	img := testUpgradeImage(t, "w-metal", "0.2.0")
	if err := l.upgrade(img, "w1"); err != nil {
		t.Fatalf("%v\n%s", err, l.ta.stdout)
	}
	l.takeEvents()
	l.unhealthy["0.1.0"] = true
	err := l.run("upgrade", "--rollback", "w1")
	if err == nil || !strings.Contains(err.Error(), "w1: rollback to 010101010101 failed: it fell back to "+shortOf(t, img)+"; it stays held by its flavor") {
		t.Fatalf("rollback = %v", err)
	}
	if got, want := l.takeEvents(), []string{"w1 hold", "w1 rollback", "w1 reboot"}; !slices.Equal(got, want) {
		t.Errorf("events %q, want %q", got, want)
	}
	if !l.held["w1"] {
		t.Error("w1 was released")
	}
}

// TestUpgradeRollbackOfACoordinator checks that a coordinator is held before its rollback and
// released once it is back, as in an upgrade.
func TestUpgradeRollbackOfACoordinator(t *testing.T) {
	l := newUpgradeLab(t, 3)
	if err := l.upgrade(testUpgradeImage(t, "cp-metal", "0.2.0"), "cp1"); err != nil {
		t.Fatalf("%v\n%s", err, l.ta.stdout)
	}
	l.takeEvents()
	if err := l.run("upgrade", "--rollback", "cp1"); err != nil {
		t.Fatalf("%v\n%s", err, l.ta.stdout)
	}
	if got, want := l.takeEvents(), []string{"cp1 hold", "cp1 rollback", "cp1 reboot", "cp1 release"}; !slices.Equal(got, want) {
		t.Errorf("events %q, want %q", got, want)
	}
	if v := l.images()["cp1"]; v != "0.1.0" {
		t.Errorf("cp1 runs %s, want 0.1.0", v)
	}
}

// TestUpgradeRefusesANodeOnTrial checks that upgrades and rollbacks stop before any change if a
// selected node runs a config on trial.
func TestUpgradeRefusesANodeOnTrial(t *testing.T) {
	l := newUpgradeLab(t, 3)
	l.nodes["w2"].trial = &nodev1.ConfigTrial{Version: "v2", PreviousVersion: "v1", Deadline: timestamppb.New(time.Date(2026, 10, 29, 12, 0, 0, 0, time.UTC))}
	want := "w2 runs config v2 on trial until 2026-10-29T12:00:00Z; confirm it with chalkctl config confirm w2, or roll it back with chalkctl config rollback w2, first"
	if err := l.upgrade(testUpgradeImage(t, "w-metal", "0.2.0")); err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("upgrade = %v, want %q", err, want)
	}
	if err := l.run("upgrade", "--rollback", "w2"); err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("upgrade --rollback = %v, want %q", err, want)
	}
	if got := l.takeEvents(); len(got) != 0 {
		t.Errorf("the refused runs asked %q", got)
	}
}

// eventOrder returns a function that gives the position of an event in events. It fails the test if
// the event is missing.
func eventOrder(t *testing.T, events []string) func(string) int {
	return func(e string) int {
		t.Helper()
		i := slices.Index(events, e)
		if i < 0 {
			t.Fatalf("no %q in %q", e, events)
		}
		return i
	}
}

// inOrder reports whether the node was upgraded, held, activated, rebooted and released in this
// order.
func inOrder(at func(string) int, node string) bool {
	prev := -1
	for _, step := range []string{"upgrade", "hold", "activate", "reboot", "release"} {
		i := at(node + " " + step)
		if i < prev {
			return false
		}
		prev = i
	}
	return true
}

// flavored reports whether the test image called imageName has the chalktest flavor. In the upgrade
// lab these are the images cp-*, w-* and all-*.
func flavored(imageName string) bool {
	kind, _, _ := strings.Cut(imageName, "-")
	return kind == "cp" || kind == "w" || kind == "all"
}

// TestNodeRebootSaysEachWaitState checks that node reboot prints a line each time the state it
// waits on changes. A state seen several times in a row is printed once.
func TestNodeRebootSaysEachWaitState(t *testing.T) {
	l := newUpgradeLab(t, 1)
	l.mu.Lock()
	l.flaky = 3
	l.mu.Unlock()
	if err := l.run("node", "reboot", "w2", "--no-drain", "--timeout", "1m"); err != nil {
		t.Fatalf("%v\n%s", err, l.ta.stdout)
	}
	golden.Check(t, "testdata/reboot-wait.golden", l.ta.stdout.String())
}

// An upgrade and a node reboot write a record of their run beside the secrets file. It has the
// run's kind, how it ended, each node's state and the last line of the trail. A failed run has a
// record too.
func TestRunsLeaveTheirRecord(t *testing.T) {
	l := newUpgradeLab(t, 1)
	read := func() *engine.Record {
		t.Helper()
		rec, err := engine.ReadRecord(filepath.Join(l.ta.dir, "runs"), "lab")
		if err != nil || rec == nil {
			t.Fatalf("the record: %+v, %v", rec, err)
		}
		return rec
	}
	if err := l.run("node", "reboot", "w2", "--no-drain"); err != nil {
		t.Fatalf("%v\n%s", err, l.ta.stdout)
	}
	rec := read()
	if rec.Kind != engine.KindReboot || rec.State != engine.Succeeded || rec.ID == "" || rec.Plan[0].Nodes["w2"].State != engine.Done || rec.Trail.Last != "w2: runs 010101010101, found healthy" {
		t.Errorf("the reboot's record: %+v", rec)
	}
	img := testUpgradeImage(t, "w-metal", "0.2.0")
	if err := l.upgrade(img, "w1", "--until", "stage"); err != nil {
		t.Fatalf("%v\n%s", err, l.ta.stdout)
	}
	next := read()
	if next.Kind != engine.KindUpgrade || next.State != engine.Stopped || next.Reason != "until" || next.Fence.Generation <= rec.Fence.Generation || next.Plan[0].Nodes["w1"].State != engine.Done {
		t.Errorf("the upgrade's record: %+v", next)
	}
	// This run fails because its node falls back, so its record ends as Failed.
	l.mu.Lock()
	l.unhealthy["0.3.0"] = true
	l.mu.Unlock()
	if err := l.upgrade(testUpgradeImage(t, "w-metal", "0.3.0"), "w3"); err == nil {
		t.Fatal("the upgrade to an image that falls back passed")
	}
	if failed := read(); failed.Kind != engine.KindUpgrade || failed.State != engine.Failed || failed.Plan[0].State != engine.Failed || failed.Plan[0].Nodes["w3"].State != engine.FellBack {
		t.Errorf("the failed upgrade's record: %+v", failed)
	}
}

// If another executor takes over a run, the run ends at the node that refuses it. chalkctl prints
// the node's refusal and one line about the newer fence, and exits with status 75. The record ends
// as Fenced.
func TestRunsEndWhenTakenOver(t *testing.T) {
	img := testUpgradeImage(t, "w-metal", "0.2.0")
	for _, tc := range []struct {
		name, takeOver string
		args           []string
		kind           engine.Kind
	}{
		{"upgrade", "w1 activate", []string{"upgrade", "--image", img, "w1"}, engine.KindUpgrade},
		{"node reboot", "w2 reboot", []string{"node", "reboot", "w2", "--no-drain"}, engine.KindReboot},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := newUpgradeLab(t, 1)
			l.mu.Lock()
			l.takeOver = tc.takeOver
			l.mu.Unlock()
			status, stderr := l.execute(tc.args...)
			if status != 75 {
				t.Errorf("status %d, want 75:\n%s", status, stderr)
			}
			// The output has the node's own refusal, and then the line about the newer fence
			// exactly once.
			node := strings.Fields(tc.takeOver)[0]
			refusal := regexp.MustCompile(`(?m)^chalkctl: ` + node + `: fence lab/\d+ is older than lab/100, which ` + node + ` accepted at 12:00:00`)
			took := "chalkctl: another run took over this cluster (fence lab/100); this run sent nothing else.\n  chalkctl runs describe --cluster lab --secrets " + filepath.Join(l.ta.dir, "secrets.json") + " shows what it did\n"
			if !refusal.MatchString(stderr) || strings.Count(stderr, "took over") != 1 || !strings.HasSuffix(stderr, took) {
				t.Errorf("stderr, want the node's refusal and one line naming the newer fence after it:\n%s", stderr)
			}
			rec, err := engine.ReadRecord(filepath.Join(l.ta.dir, "runs"), "lab")
			if err != nil || rec == nil || rec.Kind != tc.kind || rec.State != engine.FencedOut || rec.Reason != "lab/100" {
				t.Errorf("the record: %+v, %v", rec, err)
			}
		})
	}
}
