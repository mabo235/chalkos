package e2e

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	nodev1 "github.com/chalkos-dev/chalkos/pkg/api/node/v1"
	"github.com/chalkos-dev/chalkos/pkg/lab"
	"github.com/chalkos-dev/chalkos/pkg/ociimage"
)

// consoleFingerprint waits until chalkd prints its certificate's fingerprint on the console.
func consoleFingerprint(t *testing.T, vm *lab.VM) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	m, err := vm.Console.WaitFor(ctx, fingerprintRE)
	if err != nil {
		t.Fatal(err)
	}
	return m[1]
}

// TestInstallerInstallsOntoLVMDisk boots the signed installer under Secure Boot, with a second disk
// that has an LVM volume group. It installs onto this disk three times, and the node then boots
// from it:
//
//   - The first install is streamed from the host with --wipe-disk and cancelled while chalkd writes
//     slot A.
//   - The second is refused by the image's validator.
//   - The third continues on the disk from a registry, with the node's credentials.
func TestInstallerInstallsOntoLVMDisk(t *testing.T) {
	requireEnv(t, append([]string{"CHALKLAB_LVM_DISK", "CHALKLAB_OVMF_CODE", "CHALKLAB_OVMF_VARS_ENROLLED", "CHALKLAB_SB_KEYS", "CHALKLAB_INSTALLER_DIR", "CHALKLAB_IMAGE_DIR"}, chalkdEnv...)...)
	root := rootHash(t, "CHALKLAB_IMAGE_DIR")
	start := time.Now()
	dir := vmDir(t)
	reg := startImageRegistry(t, filepath.Join(dir, "registry"), "pull-s3cret")
	installer := prepareDisk(t, dir, diskOpts{imageEnv: "CHALKLAB_INSTALLER_DIR", sign: true})
	targetPath := filepath.Join(dir, "target.qcow2")
	if err := lab.CreateOverlay(context.Background(), os.Getenv("CHALKLAB_LVM_DISK"), targetPath, "16G"); err != nil {
		t.Fatal(err)
	}
	n := startNode(t, lab.VMConfig{
		Dir:           dir,
		FirmwareVars:  os.Getenv("CHALKLAB_OVMF_VARS_ENROLLED"),
		Disks:         []lab.VMDisk{installer, {Path: targetPath, Serial: "chalk-target"}},
		GuestForwards: []lab.GuestForward{{Guest: registryGuest, Host: reg.host}},
	})

	fingerprint := consoleFingerprint(t, n.VM)
	if info := waitForChalkd(t, n, 5*time.Minute); !info.Installer || info.ImageId != "chalkos-installer" {
		t.Fatalf("info = %+v, want the installer", info)
	}
	image := signedImage(t, dir, "CHALKLAB_IMAGE_DIR")
	inv, layers := publish(t, reg, image, ociDocs{
		base: "base", out: "install-oci.yaml", directory: "images/test-metal", repo: "chalkos/test",
		files: "nodes/chalklab-target.yaml", registry: "nodes/chalklab-target-registry.yaml",
	})
	install := []string{"install", "chalklab-target", "--fingerprint", fingerprint, "--file", inv}
	// The first install is streamed from the image's directory and wipes the target, whose volume
	// group stayed inactive. It is cancelled while chalkd writes slot A. The next one continues
	// from the registry without --wipe-disk.
	interrupted := cancelledInstall(t, n, "", append(slices.Clone(install), "--image", image, "--wipe-disk", "--yes"))
	// Only the store data, hash tree, UKI and boot loader are sent, not the whole raw image.
	m := regexp.MustCompile(`sending ([0-9.]+) MiB `).FindStringSubmatch(interrupted)
	if m == nil {
		t.Fatal("chalkctl did not say how many MiB it sends, less than a GiB")
	}
	if sent, _ := strconv.ParseFloat(m[1], 64); sent >= 400 {
		t.Errorf("chalkctl sent %s MiB, want less than 400 MiB", m[1])
	}
	// chalkctl's checks accept a Greeting in capitals. The image's validator refuses it once the
	// image's store is on the disk, and the target then boots nothing. The refused install must
	// continue on the disk where the cancelled one stopped, without a new layout, and pull the
	// store from the registry.
	out, err := chalkctl(t, n, "", "install", "chalklab-target", "--fingerprint", fingerprint, "--file", shoutingTarget(t, inv))
	if err == nil || !strings.Contains(out, "Greeting/hello: spec.message: the message shouts; write it in lower case; the target disk boots nothing") {
		t.Fatalf("an install of a Greeting that shouts: %v", err)
	}
	continued := func(which string) {
		t.Helper()
		logged, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if _, err := n.VM.Console.WaitFor(logged, regexp.MustCompile(`continuing the install on `)); err != nil {
			t.Fatalf("the %s install did not continue the one before it: %v", which, err)
		}
	}
	continued("refused")
	if _, ok := reg.served.Load(layers[ociimage.StoreType]); !ok {
		t.Errorf("the installer did not pull the %s layer from the registry", ociimage.StoreType)
	}
	// The install of the fixed config also continues on the disk. Slot A already has the store, so
	// the installer only pulls the layers after it.
	reg.served.Clear()
	pulled := time.Now()
	out, err = chalkctl(t, n, "", install...)
	if err != nil || !strings.Contains(out, "which the installer pulls from "+registryGuest+"/chalkos/test@sha256:") {
		t.Fatalf("install: %v", err)
	}
	t.Logf("pulled and installed in %v", time.Since(pulled).Round(time.Second))
	continued("final")
	if _, ok := reg.served.Load(layers[ociimage.BootLoaderType]); !ok {
		t.Errorf("the installer did not pull the %s layer from the registry", ociimage.BootLoaderType)
	}
	if _, ok := reg.served.Load(layers[ociimage.StoreType]); ok {
		t.Errorf("the installer pulled the %s layer, which slot A holds already", ociimage.StoreType)
	}

	// The VM boots the target because the installer added a boot entry.
	assertFacts(t, readFacts(t, n.VM, 5*time.Minute), map[string]string{
		"secureboot":      "1",
		"store_label":     "store_" + root[:16],
		"store_partition": "3",
		"slot_b_empty":    "2",
		"state_fstype":    "ext4",
		"var_fstype":      "ext4",
		"var_disk":        "vdb",
		"var_tpm2":        "1",
		"state_tpm2":      "1",
		"state_keyslots":  "2",
		"var_keyslots":    "2",
		"state_boots":     "1",
		"var_boots":       "1",
	})
	waitForNode(t, n, "chalklab-target")
	if out, err := chalkctl(t, n, "", "status", "chalklab-target", "--file", inv); err != nil || !strings.Contains(out, "(the cluster files')") ||
		!strings.Contains(out, "image "+root[:12]+", booted from chalkos_1.efi\n") {
		t.Errorf("status: %v", err)
	}
	t.Logf("the test took %v", time.Since(start).Round(time.Second))
}

// shoutingTarget writes a cluster file next to inv that also gives chalklab-target the Greeting in
// capitals and its token, and returns its path. chalkctl's checks accept this Greeting, and the
// image's validator refuses it.
func shoutingTarget(t *testing.T, inv string) string {
	t.Helper()
	files := "nodes/chalklab-target.yaml, nodes/chalklab-target-registry.yaml"
	return deriveDocs(t, inv, "install-shout.yaml", files+"]", files+", nodes/chalklab/greeting-token.yaml, nodes/chalklab/greeting-shout.yaml]")
}

// cancelledInstall runs chalkctl with the given cluster files and arguments, and returns its
// output. It kills chalkctl when chalkd has retired slot A of the target but not yet written the
// store there. It then waits until chalkd's install fails while receiving the store.
func cancelledInstall(t *testing.T, n *node, fleetName string, args []string) string {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	type result struct {
		out string
		err error
	}
	done := make(chan result, 1)
	go func() {
		out, err := chalkctlContext(ctx, t, n, fleetName, args...)
		done <- result{out, err}
	}()
	wait, stop := context.WithTimeout(context.Background(), 10*time.Minute)
	defer stop()
	if _, err := n.VM.Console.WaitFor(wait, regexp.MustCompile(`retired the slot of partitions 2 and 3`)); err != nil {
		t.Fatal(err)
	}
	cancel()
	r := <-done
	if r.err == nil {
		t.Fatal("the install completed before it was cancelled")
	}
	m, err := n.VM.Console.WaitFor(wait, regexp.MustCompile(`install failed: (.*)`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(m[1], "receive the store: ") {
		t.Fatalf("the install failed with %q, want it to fail while it receives the store", m[1])
	}
	return r.out
}

// TestInstallerISOBoots signs a copy of the generic installer, like chalkbuild sign does, and boots
// its ISO as a CD-ROM on firmware in Setup Mode. chalkd accepts any client in maintenance mode.
//
// chalkctl secureboot enroll writes the test keys, which signed the copy. Without --skip-checks,
// chalkd must find the boot loader and the UKI that the firmware started from the ISO's ESP. It
// also checks the NIC's option ROM in the TPM event log, whose digest --option-roms enrols.
//
// The installer then reboots with Secure Boot on, and chalkctl lists the machine's disks. The
// installer runs from the loop device on the CD-ROM and installs onto the blank disk.
func TestInstallerISOBoots(t *testing.T) {
	requireEnv(t, append([]string{"CHALKLAB_OVMF_CODE", "CHALKLAB_OVMF_VARS", "CHALKLAB_SB_KEYS", "CHALKLAB_GENERIC_INSTALLER_DIR", "CHALKLAB_IMAGE_DIR"}, chalkdEnv...)...)
	dir := vmDir(t)
	installer := signedImage(t, dir, "CHALKLAB_GENERIC_INSTALLER_DIR")
	isos, err := filepath.Glob(filepath.Join(installer, "*.iso"))
	if err != nil || len(isos) != 1 {
		t.Fatalf("want one ISO, found %v (%v)", isos, err)
	}
	blank := filepath.Join(dir, "blank.qcow2")
	if err := lab.CreateDisk(context.Background(), blank, "16G"); err != nil {
		t.Fatal(err)
	}
	n := startNode(t, lab.VMConfig{
		Dir:          dir,
		FirmwareVars: os.Getenv("CHALKLAB_OVMF_VARS"),
		CDROM:        isos[0],
		Disks:        []lab.VMDisk{{Path: blank, Serial: "chalk-target"}},
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	m, err := n.VM.Console.WaitFor(ctx, regexp.MustCompile(`maintenance mode, accepting any client; certificate fingerprint ([0-9a-f]{64})`))
	if err != nil {
		t.Fatal(err)
	}
	if info := waitForChalkd(t, n, time.Minute); info.SecureBoot != nodev1.SecureBoot_SECURE_BOOT_SETUP_MODE {
		t.Errorf("Secure Boot = %v, want Setup Mode", info.SecureBoot)
	}

	run := func(args ...string) (string, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
		defer cancel()
		return runLogged(t, exec.CommandContext(ctx, os.Getenv("CHALKLAB_CHALKCTL"), args...))
	}
	// OVMF loads the option ROM of the virtio NIC, which the test keys did not sign. --option-roms
	// enrols the digests from the TPM event log, and --db-hash another one.
	hash := strings.Repeat("0123456789abcdef", 4)
	out, err := run("secureboot", "enroll", "--keys", os.Getenv("CHALKLAB_SB_KEYS"), "--address", n.Addr, "--fingerprint", m[1], "--option-roms", "--db-hash", hash)
	if err != nil {
		t.Fatalf("secureboot enroll: %v", err)
	}
	// The firmware measured the NIC's option ROM. After the enrolment, db has its digest and the
	// one given with --db-hash.
	rom := regexp.MustCompile(`option ROMs the firmware measured:\n  sha256:([0-9a-f]{64}) PciRoot\(`).FindStringSubmatch(out)
	if rom == nil {
		t.Fatal("secureboot enroll listed no option ROM")
	}
	_, dbAfter, _ := strings.Cut(out, "db after:\n")
	dbAfter, _, _ = strings.Cut(dbAfter, "KEK before:")
	for _, want := range []string{"  CN=chalkos test db\n", "  sha256:" + rom[1] + "\n", "  sha256:" + hash + "\n"} {
		if !strings.Contains(dbAfter, want) {
			t.Errorf("db after the enrolment holds no %q", want)
		}
	}
	now := regexp.MustCompile(`fingerprint is now ([0-9a-f]{64})`).FindStringSubmatch(out)
	if now == nil {
		t.Fatal("secureboot enroll printed no new fingerprint")
	}

	err = poll(2*time.Minute, 2*time.Second, func() error {
		out, err = run("disks", "--address", n.Addr, "--fingerprint", now[1])
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`/dev/vda\s+16G\s+hdd\s+.*chalk-target`).MatchString(out) {
		t.Error("the blank disk is not listed")
	}
	if info := waitForChalkd(t, n, time.Minute); info.SecureBoot != nodev1.SecureBoot_SECURE_BOOT_ENABLED {
		t.Errorf("Secure Boot = %v, want enabled", info.SecureBoot)
	}

	image := signedImage(t, dir, "CHALKLAB_IMAGE_DIR")
	if _, err := chalkctl(t, n, "base", "install", "chalklab-target", "--fingerprint", now[1], "--image", image, "--yes"); err != nil {
		t.Fatalf("install from the ISO: %v", err)
	}
}
