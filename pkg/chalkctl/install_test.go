package chalkctl

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/chalkos-dev/chalkos/pkg/chalkd"
	"github.com/chalkos-dev/chalkos/pkg/clustersecrets"
	"github.com/chalkos-dev/chalkos/pkg/clustersecrets/secretstest"
	imagecontract "github.com/chalkos-dev/chalkos/pkg/contract"
	"github.com/chalkos-dev/chalkos/pkg/flavor"
	"github.com/chalkos-dev/chalkos/pkg/imagecheck"
	"github.com/chalkos-dev/chalkos/pkg/install"
	"github.com/chalkos-dev/chalkos/pkg/materials"
	"github.com/chalkos-dev/chalkos/pkg/pki"
	"github.com/chalkos-dev/chalkos/pkg/schema/schematest"
	"github.com/chalkos-dev/chalkos/pkg/sdk/sdktest"
	"github.com/chalkos-dev/chalkos/pkg/statusview"
	"github.com/chalkos-dev/chalkos/pkg/storage"
	"github.com/chalkos-dev/chalkos/pkg/upgrade"
)

func TestInstallInPlace(t *testing.T) {
	ta := newTestApp(t)
	s := sdktest.Maintenance()
	var got install.Request
	s.InPlace = func(_ context.Context, req install.Request, _ []byte) error { got = req; return nil }
	addr := ta.startNode(t, s)

	if err := ta.run(context.Background(), ta.args([]string{"install", "n1", "--insecure"}, addr)); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(ta.stderr.String(), "fingerprint is "+s.Fingerprint) {
		t.Errorf("stderr = %q, want the observed fingerprint", ta.stderr)
	}
	if !strings.Contains(ta.stdout.String(), "n1 is installed and reboots") {
		t.Errorf("stdout = %q", ta.stdout)
	}
	want := ta.configVersion(t)
	if got.Config.Version != want || got.Section.Disks[storage.SystemDisk].Ref.Selector.Serial != "chalk-target" {
		t.Errorf("install request config = %+v, section = %+v; want the config of version %s", got.Config, got.Section, want)
	}
	key, _ := clustersecrets.RecoveryKey(ta.secrets.RecoverySecret, "n1")
	if got.FallbackSecret != key {
		t.Errorf("fallback secret = %q, want the node's recovery key", got.FallbackSecret)
	}
	nodeCert, err := pki.VerifyNode(string(got.NodeCertificate), string(got.NodeKey), ta.secrets.CA.Current.Certificate, time.Now())
	if err != nil {
		t.Fatalf("node certificate: %v", err)
	}
	cert := nodeCert.Leaf
	if err := cert.VerifyHostname("n1"); err != nil {
		t.Errorf("node certificate: %v", err)
	}
	if issuer, _ := pki.ParseCertificate([]byte(secretstest.NodeIssuer(t, ta.secrets).Certificate)); cert.CheckSignatureFrom(issuer) != nil {
		t.Error("the node certificate is not the node issuer's")
	}
	if len(cert.IPAddresses) != 1 || !cert.IPAddresses[0].Equal(net.ParseIP("10.0.0.11")) {
		t.Errorf("node certificate addresses = %v, want the static address", cert.IPAddresses)
	}
	if string(got.CA) != ta.secrets.CA.Current.Certificate {
		t.Error("the cluster CA was not sent")
	}
}

// TestInstallInPlaceWithAReadOnlySecretsFile proves that an install works with a secrets file
// chalkctl cannot write, such as one in the Nix store. The check of the file just before the
// install only reads it.
func TestInstallInPlaceWithAReadOnlySecretsFile(t *testing.T) {
	ta := newTestApp(t)
	s := sdktest.Maintenance()
	installs := 0
	s.InPlace = func(context.Context, install.Request, []byte) error { installs++; return nil }
	addr := ta.startNode(t, s)
	path := readOnlySecrets(t, ta)
	if err := ta.run(context.Background(), ta.args([]string{"install", "n1", "--insecure", "--secrets", path}, addr)); err != nil {
		t.Fatal(err)
	}
	if installs != 1 {
		t.Errorf("installed %d times, want once", installs)
	}
}

// TestInstallRefusesARetiredName proves that a node with a retired name is not installed. Its
// certificate would be refused everywhere.
func TestInstallRefusesARetiredName(t *testing.T) {
	ta := newTestApp(t)
	if _, err := ta.secrets.Retire("n1"); err != nil {
		t.Fatal(err)
	}
	ta.saveSecrets(t)
	s := sdktest.Maintenance()
	called := false
	s.InPlace = func(context.Context, install.Request, []byte) error { called = true; return nil }
	addr := ta.startNode(t, s)
	err := ta.run(context.Background(), ta.args([]string{"install", "n1", "--insecure"}, addr))
	if want := "n1 is retired; a retired name can't be issued again. Give the machine a new name"; err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("install = %v, want %q", err, want)
	}
	if called {
		t.Error("installed a retired node")
	}
}

// TestInstallInPlaceRefusesAStaleSecretsFile proves that install reports an outdated secrets file
// when it reaches an installed node with newer trust. The error must not only say that the node is
// installed.
func TestInstallInPlaceRefusesAStaleSecretsFile(t *testing.T) {
	ta := newTestApp(t)
	s, _ := installedNode(t, ta, nil)
	addr := ta.startNode(t, s)
	file, node := newerTrust(t, ta, s)
	err := ta.run(context.Background(), ta.args([]string{"install", "n1", "--insecure"}, addr))
	want := fmt.Sprintf("the secrets file is stale: trust generation %d is older than %d, which n1 holds", file, node)
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("install = %v, want %q", err, want)
	}
}

// TestInstallInPlaceRefusesAnotherPlatform proves that a node is not installed in place if it runs
// an image of another platform than its image in the cluster files.
func TestInstallInPlaceRefusesAnotherPlatform(t *testing.T) {
	ta := newTestApp(t)
	writeImageDir(t, filepath.Join(ta.dir, "images", "test-metal"), "test-kvm", "kvm", testRootHash, false)
	s := sdktest.Maintenance()
	called := false
	s.InPlace = func(context.Context, install.Request, []byte) error { called = true; return nil }
	addr := ta.startNode(t, s)
	err := ta.run(context.Background(), ta.args([]string{"install", "n1", "--fingerprint", s.Fingerprint}, addr))
	if want := "n1 runs an image built for metal, but its image test-metal is built for kvm; changing a node's platform is a reinstall"; err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("install = %v, want %q", err, want)
	}
	if called {
		t.Error("installed a node of another platform")
	}
}

func TestInstallRefusesWrongFingerprint(t *testing.T) {
	ta := newTestApp(t)
	s := sdktest.Maintenance()
	called := false
	s.InPlace = func(context.Context, install.Request, []byte) error { called = true; return nil }
	addr := ta.startNode(t, s)
	err := ta.run(context.Background(), ta.args([]string{"install", "n1", "--fingerprint", strings.Repeat("00", 32)}, addr))
	if err == nil || !strings.Contains(err.Error(), "fingerprint") {
		t.Fatalf("err = %v", err)
	}
	if called {
		t.Error("installed a node whose fingerprint did not match")
	}
	if err := ta.run(context.Background(), ta.args([]string{"install", "n1"}, addr)); err == nil || !strings.Contains(err.Error(), "--fingerprint") {
		t.Errorf("err = %v, want a demand for --fingerprint or --insecure", err)
	}
}

// TestInstallNamesTheSourceOfAnUnreachableAddress proves that the error for an unreachable address
// says where the address comes from, as for status.
func TestInstallNamesTheSourceOfAnUnreachableAddress(t *testing.T) {
	ta := newTestApp(t)
	err := ta.run(context.Background(), ta.args([]string{"install", "n1", "--insecure"}, unreachableAddress))
	if err == nil || !strings.Contains(err.Error(), unreachableAddress+" (from --address)") {
		t.Errorf("an unreachable --address: %v, want it named with --address", err)
	}
}

// TestInstallFromPartsStreamsTheImage proves that the installer gets the image's store, hash tree,
// UKI and boot loader, the header that describes them, and the image's definitions. The image may
// have another name than the node's image in the cluster files, because the installer checks the
// config against the image's own schemas.
func TestInstallFromPartsStreamsTheImage(t *testing.T) {
	ta := newTestApp(t)
	imageDir := testUpgradeImage(t, "gpu-metal", "0.1.0")
	schematest.Copy(t, filepath.Join(imageDir, "schemas"), sdktest.Schemas...)
	writeFile(t, filepath.Join(imageDir, "repart.d", "50-state.conf"), "[Partition]\nLabel=state\n")
	// Add a revision and a tag to the metadata, for the node to record.
	md, err := os.ReadFile(filepath.Join(imageDir, "metadata.json"))
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(imageDir, "metadata.json"), strings.Replace(string(md), `"kinds"`, `"revision": "a1b2c3d4e5f60718293a4b5c6d7e8f9012345678", "tag": "v1.5.0", "kinds"`, 1))
	s := sdktest.Maintenance()
	s.Installer = true
	var got install.PartsRequest
	var streamed []byte
	s.FromParts = func(_ context.Context, req install.PartsRequest) error {
		got = req
		var err error
		streamed, err = io.ReadAll(req.Parts)
		return err
	}
	addr := ta.startNode(t, s)
	fp := s.Fingerprint

	if err := ta.run(context.Background(), ta.args([]string{"install", "n1", "--fingerprint", fp, "--image", imageDir}, addr)); err != nil {
		t.Fatal(err)
	}
	h := got.Image
	if h.ImageID != "chalkos" || len(h.RootHash) != 32 || h.Platform != "metal" || h.BootLoader.Size == 0 ||
		h.Provenance != (upgrade.Provenance{Revision: "a1b2c3d4e5f60718293a4b5c6d7e8f9012345678", Tag: "v1.5.0"}) {
		t.Errorf("image = %+v", h)
	}
	if want := "chalkos " + statusview.ImageName(h.RootHash, h.Provenance.Revision, h.Provenance.Tag) + ", sending"; !strings.Contains(ta.stdout.String(), want) || !strings.Contains(want, "(v1.5.0, a1b2c3d4e5f6)") {
		t.Errorf("output lacks %q:\n%s", want, ta.stdout)
	}
	size := h.Store.Size + h.Verity.Size + h.UKI.Size + h.BootLoader.Size
	loader := sha256.Sum256(streamed[max(len(streamed)-int(h.BootLoader.Size), 0):])
	if int64(len(streamed)) != size || !bytes.Equal(loader[:], h.BootLoader.SHA256) {
		t.Errorf("streamed %d bytes, want %d ending in the boot loader", len(streamed), size)
	}
	if !strings.Contains(ta.stdout.String(), "sending "+binarySize(uint64(size))+" of store") {
		t.Errorf("chalkctl printed %q, not the size it sends", ta.stdout)
	}
	if got.Target != (storage.Ref{Selector: storage.Selector{Serial: "chalk-target"}}) || got.WipeDisk {
		t.Errorf("target = %+v, wipe = %v", got.Target, got.WipeDisk)
	}
	if !reflect.DeepEqual(got.SystemDefinitions, map[string]string{"50-state.conf": "[Partition]\nLabel=state\n"}) {
		t.Errorf("definitions = %v", got.SystemDefinitions)
	}
}

// TestInstallChecksThePlatform proves that an image of another platform than the node's image in
// the cluster files is refused before anything is sent to the installer.
func TestInstallChecksThePlatform(t *testing.T) {
	ta := newTestApp(t)
	s := sdktest.Maintenance()
	s.Installer = true
	sent := false
	s.FromParts = func(context.Context, install.PartsRequest) error {
		sent = true
		return nil
	}
	addr := ta.startNode(t, s)
	img := testImageOf(t, "test-kvm", "kvm", "0.1.0", 512, nil)
	writeFile(t, filepath.Join(img, "repart.d", "50-state.conf"), "[Partition]\nLabel=state\n")
	schematest.Copy(t, filepath.Join(img, "schemas"), sdktest.Schemas...)
	err := ta.run(context.Background(), ta.args([]string{"install", "n1", "--fingerprint", s.Fingerprint, "--image", img}, addr))
	if err == nil || !strings.Contains(err.Error(), "n1 runs on metal; the image is built for kvm") {
		t.Errorf("install = %v, want the platform refused", err)
	}
	if sent {
		t.Error("the installer was sent the image")
	}
}

func TestInstallReportsNodeRefusal(t *testing.T) {
	ta := newTestApp(t)
	s := sdktest.Maintenance()
	s.InPlace = func(context.Context, install.Request, []byte) error {
		return errors.New("the identity places the system on /dev/vdb, but the node runs from /dev/vda")
	}
	addr := ta.startNode(t, s)
	err := ta.run(context.Background(), ta.args([]string{"install", "n1", "--insecure"}, addr))
	if err == nil || !strings.Contains(err.Error(), "runs from /dev/vda") {
		t.Fatalf("err = %v", err)
	}
}

// TestInstallInPlaceOnAnImageOfAnotherName proves that a node can be installed in place when its
// image has another name than the one in the cluster files. The node checks the config against its
// own image's schemas.
func TestInstallInPlaceOnAnImageOfAnotherName(t *testing.T) {
	ta := newTestApp(t)
	s := sdktest.Maintenance()
	called := false
	s.InPlace = func(context.Context, install.Request, []byte) error { called = true; return nil }
	s.Paths.OSRelease = filepath.Join(t.TempDir(), "os-release")
	writeFile(t, s.Paths.OSRelease, "IMAGE_ID=chalkos\nIMAGE_VERSION=\"\"\nCHALKOS_IMAGE=w-metal\nCHALKOS_PLATFORM=metal\n")
	addr := ta.startNode(t, s)
	if err := ta.run(context.Background(), ta.args([]string{"install", "n1", "--fingerprint", s.Fingerprint}, addr)); err != nil {
		t.Fatal(err)
	}
	if !called {
		t.Error("the node was not installed in place")
	}
}

// checkerStore is an image store for install.Store. Its system /nix/store/x contains a checker and
// the fixture schemas.
type checkerStore string

func newCheckerStore(t *testing.T) checkerStore {
	t.Helper()
	root := t.TempDir()
	system := filepath.Join(root, "nix/store/x")
	writeFile(t, filepath.Join(system, "sw/bin/chalkd"), "")
	schematest.Copy(t, filepath.Join(system, "etc/chalkos/schemas"), sdktest.Schemas...)
	return checkerStore(root)
}

func (d checkerStore) ReadFile(name string) ([]byte, error) {
	return os.ReadFile(filepath.Join(string(d), name))
}

func (d checkerStore) Resolve(name string) (string, error) {
	p := filepath.Join(string(d), name)
	_, err := os.Stat(p)
	return p, err
}

func (d checkerStore) Dir() string { return filepath.Join(string(d), "nix", "store") }

// checkingFromParts replaces s's install from the installer with one that handles only the config,
// like FromParts. It records the request and the image's parts. The image with the store st then
// checks the config, with s's own code as the checker, and the result is recorded in checked.
func checkingFromParts(s *chalkd.Server, st checkerStore, got *install.PartsRequest, parts *[]byte, checked *install.Checked) {
	s.CheckImage = imagecheck.Local{Check: s.Check}
	s.FromParts = func(ctx context.Context, req install.PartsRequest) error {
		*got = req
		var err error
		if *parts, err = io.ReadAll(req.Parts); err != nil {
			return err
		}
		c, err := req.Check(ctx, st, "/nix/store/x")
		*checked = c
		return err
	}
}

// This config passes chalkctl's own checks, but the image's validator refuses it. The install then
// fails with the image's message, and the node is not installed.
func TestInstallFromPartsRefusedByTheImage(t *testing.T) {
	ta := newTestApp(t)
	imageDir := testUpgradeImage(t, "test-metal", "0.1.0")
	writeFile(t, filepath.Join(imageDir, "repart.d", "50-state.conf"), "[Partition]\nLabel=state\n")
	s := sdktest.Maintenance()
	s.Installer = true
	st := newCheckerStore(t)
	validate := filepath.Join(t.TempDir(), "validate")
	writeFile(t, validate, "#!/bin/sh\necho '{\"refusals\": [{\"kind\": \"SystemDisk\", \"name\": \"system\", \"path\": \"spec.disk\", \"message\": \"the image takes no such disk\"}]}'\n")
	if err := os.Chmod(validate, 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(string(st), "nix/store/x/etc/chalkos/validators.json"), `{"disk": {"inputs": ["SystemDisk"], "program": ["`+validate+`"]}}`)
	var got install.PartsRequest
	var checked install.Checked
	checkingFromParts(s, st, &got, new([]byte), &checked)
	addr := ta.startNode(t, s)
	err := ta.run(context.Background(), ta.args([]string{"install", "n1", "--fingerprint", s.Fingerprint, "--image", imageDir}, addr))
	if err == nil || !strings.HasSuffix(err.Error(), "install n1: failed_precondition: install: the config is refused: SystemDisk/system: spec.disk: the image takes no such disk") {
		t.Fatalf("install = %v, want the image's refusal", err)
	}
	if strings.Contains(ta.stdout.String(), "is installed") {
		t.Errorf("stdout = %q, want no install", ta.stdout)
	}
}

// TestInstallFromPartsSendsTheImageContract proves that the installer gets the schemas of the image
// it installs and checks the config with them.
func TestInstallFromPartsSendsTheImageContract(t *testing.T) {
	ta := newTestApp(t)
	flavorCluster(t, ta.fleetFile, secretstest.Flavor)
	imageDir := testUpgradeImage(t, "gpu-metal", "0.1.0")
	schematest.Copy(t, filepath.Join(imageDir, "schemas"), sdktest.Schemas...)
	declared, err := json.Marshal(secretstest.Declarations())
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(imageDir, materials.File), string(declared))
	// Give the image the flavor of n1's cluster.
	md, err := os.ReadFile(filepath.Join(imageDir, "metadata.json"))
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(imageDir, "metadata.json"), strings.Replace(string(md), `"flavor": ""`, `"flavor": "chalktest"`, 1))
	writeFile(t, filepath.Join(imageDir, "repart.d", "50-state.conf"), "[Partition]\nLabel=state\n")
	s := sdktest.Maintenance()
	s.Installer = true
	// The installer's own image has no flavor.
	s.Flavor = flavor.None
	// The installer's own image has no schemas either, so the config can only be checked against
	// those that were sent.
	none := t.TempDir()
	if err := os.Mkdir(filepath.Join(none, imagecontract.SchemasDir), 0o755); err != nil {
		t.Fatal(err)
	}
	sdktest.LoadContract(t, s, none)
	var got install.PartsRequest
	var checked install.Checked
	checkingFromParts(s, newCheckerStore(t), &got, new([]byte), &checked)
	addr := ta.startNode(t, s)
	if err := ta.run(context.Background(), ta.args([]string{"install", "n1", "--fingerprint", s.Fingerprint, "--image", imageDir}, addr)); err != nil {
		t.Fatal(err)
	}
	if _, ok := got.Section.Disks[storage.SystemDisk]; !ok {
		t.Errorf("install request section = %+v, want the one of the installer's translation", got.Section)
	}
	if checked.Config.Version == "" {
		t.Errorf("checked config = %+v, want it translated for the image sent", checked.Config)
	}
	// An install delivers no materials. The node gets them with its first config apply.
	if len(checked.State) != 0 {
		t.Errorf("the install writes %d parts of STATE, want none", len(checked.State))
	}
}

// wipingInstall starts a node in maintenance mode that runs the installer, and creates an image
// directory for it. It returns the arguments of an install of n1 with --wipe-disk. installs counts
// the installs the installer received.
func wipingInstall(t *testing.T, ta *testApp, extra ...string) (args []string, installs *int) {
	t.Helper()
	imageDir := testUpgradeImage(t, "gpu-metal", "0.1.0")
	schematest.Copy(t, filepath.Join(imageDir, "schemas"), sdktest.Schemas...)
	writeFile(t, filepath.Join(imageDir, "repart.d", "50-state.conf"), "[Partition]\nLabel=state\n")
	s := sdktest.Maintenance()
	s.Installer = true
	installs = new(int)
	s.FromParts = func(_ context.Context, req install.PartsRequest) error {
		*installs++
		_, err := io.Copy(io.Discard, req.Parts)
		return err
	}
	addr := ta.startNode(t, s)
	return ta.args(append([]string{"install", "n1", "--fingerprint", s.Fingerprint, "--image", imageDir, "--wipe-disk"}, extra...), addr), installs
}

// TestInstallRefusesARetirementCommittedMeanwhile proves that the secrets file is checked again
// before the installer gets the header. Here a name is retired while install asks about wiping the
// disk. The installed node would otherwise have outdated lists, and no trust update reaches it in
// maintenance mode.
func TestInstallRefusesARetirementCommittedMeanwhile(t *testing.T) {
	ta := newTestApp(t)
	args, installs := wipingInstall(t, ta)
	ta.ask = func(context.Context, string) (string, error) {
		ta.changeSecrets(t, func(s *clustersecrets.Secrets) error {
			_, err := s.Retire("n1")
			return err
		})
		return "n1", nil
	}
	err := ta.run(context.Background(), args)
	if want := "the secrets file moved on to trust generation "; err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("install = %v, want %q", err, want)
	}
	if *installs != 0 {
		t.Error("installed a node retired during the install")
	}
}

// TestInstallIgnoreRevokedConfirmsBeforeTheCutoff proves that install asks about wiping the disk
// before it moves the revoked node's cutoff. If the user declines, the cutoff stays where it was.
func TestInstallIgnoreRevokedConfirmsBeforeTheCutoff(t *testing.T) {
	ta := newTestApp(t)
	ta.changeSecrets(t, func(s *clustersecrets.Secrets) error {
		_, err := s.Revoke("n1", "", time.Now().Add(-time.Minute))
		return err
	})
	before, _ := ta.readSecrets(t).CutoffOf("n1")
	args, installs := wipingInstall(t, ta, "--ignore-revoked")
	ta.ask = func(context.Context, string) (string, error) { return "no", nil }
	if err := ta.run(context.Background(), args); err == nil {
		t.Fatal("a declined install succeeded")
	}
	if after, _ := ta.readSecrets(t).CutoffOf("n1"); !after.Equal(before) || *installs != 0 {
		t.Errorf("cutoff %v → %v, %d installs; want the cutoff kept and nothing installed", before, after, *installs)
	}
}
