package install

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"testing/iotest"
	"time"

	"github.com/chalkos-dev/chalkos/pkg/config/slot"
	"github.com/chalkos-dev/chalkos/pkg/esp"
	"github.com/chalkos-dev/chalkos/pkg/fencefile"
	"github.com/chalkos-dev/chalkos/pkg/image/imagetest"
	"github.com/chalkos-dev/chalkos/pkg/imagepart"
	"github.com/chalkos-dev/chalkos/pkg/installstate"
	"github.com/chalkos-dev/chalkos/pkg/secureboot"
	"github.com/chalkos-dev/chalkos/pkg/storage"
	"github.com/chalkos-dev/chalkos/pkg/storage/gpt"
	"github.com/chalkos-dev/chalkos/pkg/storage/hostops"
	"github.com/chalkos-dev/chalkos/pkg/storage/hostops/hostopstest"
	"github.com/chalkos-dev/chalkos/pkg/storage/storagetest"
	"github.com/chalkos-dev/chalkos/pkg/storeslot"
	"github.com/chalkos-dev/chalkos/pkg/tool"
	"github.com/chalkos-dev/chalkos/pkg/uki/ukitest"
	"github.com/chalkos-dev/chalkos/pkg/upgrade"
	"github.com/chalkos-dev/chalkos/pkg/upgrade/upgradetest"
)

// partsImage is a test image from upgradetest with a boot loader, and the header that describes it.
type partsImage struct {
	upgradetest.Image
	header upgrade.Header
}

// newPartsImage returns an image with random store data from the seed and a UKI that boots it. A
// small PE binary takes the place of systemd-boot.
func newPartsImage(t *testing.T, seed string) partsImage {
	t.Helper()
	return newPartsImageOfBlocks(t, seed, 300)
}

// newPartsImageOfBlocks is like newPartsImage with a store of the given number of 4 KiB blocks.
func newPartsImageOfBlocks(t *testing.T, seed string, blocks uint64) partsImage {
	t.Helper()
	return newPartsImageOf(t, seed, blocks, "chalkos")
}

// newPartsImageOf is like newPartsImageOfBlocks with the given image ID.
func newPartsImageOf(t *testing.T, seed string, blocks uint64, imageID string) partsImage {
	t.Helper()
	img := partsImage{Image: upgradetest.NewImage(t, upgradetest.Options{Name: seed, ImageID: imageID, BlockSize: 4096, Blocks: blocks, Tries: 3, BootLoader: true})}
	img.header = img.headerFor()
	return img
}

// headerFor returns the header that describes the image.
func (img partsImage) headerFor() upgrade.Header {
	return upgrade.Header{
		ImageID: img.ImageID, Platform: "metal", Architecture: "x86-64",
		Image: img.Slot(),
		UKI:   upgradetest.Part(img.UKI), BootLoader: upgradetest.Part(img.BootLoader),
	}
}

// labDefinitions are an image's definitions of the system region, with the smallest sizes that
// repart can format: 260 MiB for FAT32 and 32 MiB for ext4. When repart populates an ext4 file
// system, it sets user extended attributes for systemd-validatefs. The file systems of the build
// sandbox do not support these.
var labDefinitions = map[string]string{
	"00-esp.conf":            "[Partition]\nType=esp\nFormat=vfat\nSizeMinBytes=260M\nSizeMaxBytes=260M\n",
	"10-store-verity-a.conf": "[Partition]\nType=usr-x86-64-verity\nSizeMinBytes=256K\nSizeMaxBytes=256K\n",
	"20-store-a.conf":        "[Partition]\nType=usr-x86-64\nSizeMinBytes=2M\nSizeMaxBytes=2M\n",
	"30-store-verity-b.conf": "[Partition]\nType=usr-x86-64-verity\nLabel=_empty\nSizeMinBytes=256K\nSizeMaxBytes=256K\n",
	"40-store-b.conf":        "[Partition]\nType=usr-x86-64\nLabel=_empty\nSizeMinBytes=2M\nSizeMaxBytes=2M\n",
	"50-state.conf":          "[Partition]\nType=" + stateType + "\nLabel=state\nFormat=ext4\nAddValidateFS=no\nEncrypt=tpm2\nSizeMinBytes=32M\nSizeMaxBytes=32M\n",
}

// labTarget is the target disk, a disk image. VAR fills the remaining space.
var labTarget = storagetest.Disk{Name: "vdb", Devnum: "253:16", Size: 400 * mib, Props: map[string]string{"ID_PATH": "pci-0000:00:05.0", "ID_SERIAL": "chalk-target"}}

// partsLab is an installer that booted from vda, with a disk image as its target vdb. sfdisk,
// systemd-repart and blkid run on the image. Mounts, LUKS, the TPM and the firmware are emulated. A
// mounted file system is a directory for its partition UUID. Like a file system on a real disk, it
// still exists after an install stops, and a new disk layout has new ones.
type partsLab struct {
	t        *testing.T
	i        *Installer
	r        *fakeRunner
	disk     string
	fs       string
	repart   string
	efivars  string
	diskLog  *diskLog
	writes   int
	tpmFails bool
	// sector is the disk's sector size.
	sector int64
	// defs are the image's definitions of the system region.
	defs map[string]string
}

const labDev = "/dev/vdb"

func newPartsLab(t *testing.T) *partsLab {
	t.Helper()
	return newPartsLabOf(t, 512, labTarget.Size)
}

// newPartsLabOf returns a lab whose target has the given size in bytes and the given sector size.
// sfdisk and systemd-repart treat the disk image as a disk with these sectors.
func newPartsLabOf(t *testing.T, sector int64, size uint64) *partsLab {
	t.Helper()
	for _, tool := range []string{"sfdisk", "blkid", "mkfs.vfat", "mkfs.ext4"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not in PATH", tool)
		}
	}
	repart := os.Getenv("CHALKOS_TEST_REPART")
	if repart == "" {
		t.Skip("CHALKOS_TEST_REPART not set")
	}
	r := &fakeRunner{}
	target := labTarget
	target.Size = size
	i := newTestInstaller(t, r, vda, target)
	r.efi = &fakeEFI{entries: []efiEntry{{"0001", "UEFI Misc Device", ""}}, next: 2}
	dir := t.TempDir()
	l := &partsLab{t: t, i: i, r: r, disk: filepath.Join(dir, "vdb"), fs: filepath.Join(dir, "fs"), repart: repart, efivars: filepath.Join(dir, "efivars"), diskLog: &diskLog{}, sector: sector, defs: labDefinitions}
	if err := os.WriteFile(l.disk, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(l.disk, int64(size)); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(l.efivars, 0o755); err != nil {
		t.Fatal(err)
	}
	i.Run = l
	// Nothing is mounted or open yet. The mounts and volumes run their commands on the lab.
	r.host = hostopstest.New(l)
	r.host.OnMount = l.mount
	r.host.OnUnmount = l.umount
	i.Ops = r.host
	i.EFIVars = l.efivars
	i.OpenPartition = l.openPartition
	i.OpenDisk = func(_ context.Context, dev string) (Disk, error) {
		if dev != labDev {
			t.Errorf("opened %s, want %s", dev, labDev)
		}
		if r.holds(dev) {
			return nil, &os.PathError{Op: "open", Path: dev, Err: syscall.EBUSY}
		}
		f, err := os.OpenFile(l.disk, os.O_WRONLY, 0)
		return fileDisk{File: f, log: l.diskLog}, err
	}
	return l
}

// Exec runs the disk tools on the disk image and emulates the others.
func (l *partsLab) Exec(ctx context.Context, c tool.Cmd) ([]byte, error) {
	name, args := c.Name, c.Args
	switch {
	case name == "sfdisk" || name == "systemd-repart" || name == "blkid":
		l.record(c)
		return l.real(ctx, name, args)
	case name == "systemd-cryptsetup" && args[0] == "attach" && l.tpmFails:
		l.record(c)
		return nil, &tool.Error{Command: name, Code: 1, Stderr: "Failed to unseal secret using TPM2: State not recoverable"}
	case name == "efibootmgr":
		// The emulated firmware reads the ESP's partition UUID from the disk.
		l.r.partUUIDs = map[string]string{}
		for _, p := range l.table() {
			l.r.partUUIDs[labDev+" "+strconv.Itoa(p.Number)] = p.UUID
		}
	}
	return l.r.Exec(ctx, c)
}

// record records a command that the lab answers itself, like the fake runner.
func (l *partsLab) record(c tool.Cmd) {
	l.r.Calls = append(l.r.Calls, c.String())
	l.r.Cmds = append(l.r.Cmds, c)
}

// real runs a disk tool on the disk image. blkid gets the offset of the partition to probe.
func (l *partsLab) real(ctx context.Context, name string, args []string) ([]byte, error) {
	var argv []string
	for _, a := range args {
		switch {
		case a == labDev:
			argv = append(argv, l.disk)
		case strings.HasPrefix(a, labDev) && name == "blkid":
			n, _ := strconv.Atoi(strings.TrimPrefix(a, labDev))
			p, ok := l.table()[n]
			if !ok {
				return nil, &tool.Error{Command: name, Code: 2, Stderr: a + ": no such partition"}
			}
			argv = append(argv, "-O", strconv.FormatInt(p.Start*l.sector, 10), "-S", strconv.FormatInt(p.Size*l.sector, 10), l.disk)
		case strings.HasPrefix(a, "/dev/"):
			l.t.Errorf("%s ran on %s", name, a)
			return nil, errors.New("not the target disk")
		default:
			argv = append(argv, a)
		}
	}
	switch name {
	case "sfdisk":
		argv = append([]string{"--sector-size", strconv.FormatInt(l.sector, 10)}, argv...)
	case "systemd-repart":
		name = l.repart
		// repart reads the sector size from a disk. For a file it uses its own default.
		if l.sector != 512 {
			argv = append([]string{"--sector-size=" + strconv.FormatInt(l.sector, 10)}, argv...)
		}
	}
	out, err := tool.ExecRunner{}.Exec(ctx, tool.Cmd{Name: name, Args: argv, Quiet: true})
	if name == "blkid" && l.sector != 512 {
		// blkid treats a file as a disk with 512-byte sectors. For a 4Kn disk it then only finds
		// the protective MBR, but on the real disk it would find the GPT.
		out = bytes.ReplaceAll(out, []byte("PTTYPE=PMBR"), []byte("PTTYPE=gpt"))
	}
	out = bytes.ReplaceAll(out, []byte(l.disk), []byte(labDev))
	if te, ok := errors.AsType[*tool.Error](err); ok {
		te.Stderr = strings.ReplaceAll(te.Stderr, l.disk, labDev)
	}
	return out, err
}

// table returns the disk image's partitions by number.
func (l *partsLab) table() map[int]gpt.Partition {
	l.t.Helper()
	out, err := exec.Command("sfdisk", "--sector-size", strconv.FormatInt(l.sector, 10), "--json", l.disk).Output()
	if err != nil {
		return nil
	}
	list, err := gpt.ParseTable(l.disk, out)
	if err != nil {
		l.t.Fatal(err)
	}
	parts := map[int]gpt.Partition{}
	for _, p := range list {
		p.Node = labDev + strconv.Itoa(p.Number)
		parts[p.Number] = p
	}
	return parts
}

// mount mounts the file system of the partition, or of the LUKS device opened on it, at target.
// Mounting it read-write increases its mount count, as in ext4.
func (l *partsLab) mount(source, target, options string) error {
	dev := source
	if name, ok := strings.CutPrefix(source, "/dev/mapper/"); ok {
		backing, ok := l.r.host.Backing(name)
		if !ok {
			return &tool.Error{Command: "mount", Code: 32, Stderr: source + " does not exist"}
		}
		dev = backing
	}
	n, _ := strconv.Atoi(strings.TrimPrefix(dev, labDev))
	p, ok := l.table()[n]
	if !ok {
		return &tool.Error{Command: "mount", Code: 32, Stderr: dev + " does not exist"}
	}
	dir := filepath.Join(l.fs, p.UUID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if err := os.Remove(target); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.Symlink(dir, target); err != nil {
		return err
	}
	if slices.Contains(strings.Split(options, ","), "ro") {
		return nil
	}
	return l.countMount(source)
}

// leaveMounted mounts source at target read-only, as a crashed chalkd may have left it.
func (l *partsLab) leaveMounted(source, target string) {
	l.t.Helper()
	if err := l.mount(source, target, "ro"); err != nil {
		l.t.Fatal(err)
	}
	l.r.host.SetMounted(source, target)
}

// umount unmounts target and leaves an empty directory there.
func (l *partsLab) umount(target string) error {
	if err := os.Remove(target); err != nil {
		return err
	}
	return os.Mkdir(target, 0o755)
}

func (l *partsLab) openPartition(p gpt.Partition, write bool) (storeslot.PartitionFile, error) {
	if !strings.HasPrefix(p.Node, labDev) {
		l.t.Errorf("opened %s, a partition of another disk", p.Node)
		return nil, syscall.EBUSY
	}
	flag := os.O_RDONLY
	if write {
		l.writes++
		flag = os.O_RDWR
	}
	f, err := os.OpenFile(l.disk, flag, 0)
	if err != nil {
		return nil, err
	}
	return upgradetest.PartitionFile{F: f, Off: p.Start * l.sector, Size: p.Size * l.sector}, nil
}

// request returns a request to install img onto the lab's target. STATE and VAR are not encrypted,
// because the image tools need a TPM to create encrypted partitions.
func (l *partsLab) request(img partsImage) PartsRequest {
	l.t.Helper()
	section := testSection(storage.EncryptionNone, storage.FallbackNone, labDev)
	section.Disks[storage.SystemDisk].Repart["50-var.conf"] += "AddValidateFS=no\n"
	req := testRequest(l.t, section)
	// The image's checker accepts the config in the installer's translation.
	checked := Checked{Config: req.Config}
	req.Config = slot.Stored{}
	return PartsRequest{
		Request:           req,
		Target:            storage.Ref{Selector: storage.Selector{Serial: "chalk-target"}},
		Image:             img.header,
		Parts:             img.Stream(),
		SystemDefinitions: l.defs,
		Check:             func(context.Context, Store, string) (Checked, error) { return checked, nil },
	}
}

func (l *partsLab) install(img partsImage) error {
	return l.i.FromParts(context.Background(), l.request(img))
}

// esp returns the directory for the target's ESP, or an empty string if there is none.
func (l *partsLab) esp() string {
	for _, p := range l.table() {
		if p.Type == gpt.TypeESP {
			return filepath.Join(l.fs, p.UUID)
		}
	}
	return filepath.Join(l.fs, "none")
}

func (l *partsLab) file(path string) []byte {
	b, err := os.ReadFile(filepath.Join(l.esp(), path))
	if err != nil {
		return nil
	}
	return b
}

// bootable reports whether firmware could boot the target, which means that its ESP has a boot
// loader.
func (l *partsLab) bootable() bool {
	return l.file("EFI/BOOT/BOOTX64.EFI") != nil
}

// state returns the directory for the target's STATE, or an empty string if there is none.
func (l *partsLab) state() string {
	for _, p := range l.table() {
		if p.Name == stateLabel {
			return filepath.Join(l.fs, p.UUID)
		}
	}
	return ""
}

func (l *partsLab) installed() bool {
	if l.state() == "" {
		return false
	}
	installed, err := installstate.Installed(l.state())
	return err == nil && installed
}

// checkInstalled checks that the image is installed on the target:
//
//   - the system region is laid out;
//   - slot A has the image's store with its UUIDs and labels, and slot B is empty;
//   - the ESP has the UKI and the boot loader;
//   - STATE has the installed marker;
//   - the firmware boots the target next.
func (l *partsLab) checkInstalled(img partsImage) {
	l.t.Helper()
	parts := l.table()
	data, verityUUID := storeslot.PartitionUUIDs(img.Root)
	want := []struct{ typ, label, uuid string }{
		{gpt.TypeESP, "", ""},
		{x86.UsrVerity, "store-verity_" + storeslot.LabelID(img.Root), verityUUID},
		{x86.Usr, "store_" + storeslot.LabelID(img.Root), data},
		{x86.UsrVerity, "_empty", ""},
		{x86.Usr, "_empty", ""},
		{stateType, "state", ""},
		{varType, "var", ""},
	}
	if len(parts) != len(want) {
		l.t.Fatalf("the target has %d partitions, want %d", len(parts), len(want))
	}
	for n, w := range want {
		p := parts[n+1]
		if p.Type != w.typ || w.label != "" && p.Name != w.label || w.uuid != "" && p.UUID != w.uuid {
			l.t.Errorf("partition %d is %s %q %s, want %s %q %s", n+1, p.Type, p.Name, p.UUID, w.typ, w.label, w.uuid)
		}
	}
	w := &storeslot.Writer{OpenPartition: l.openPartition}
	if !w.Holds(storeslot.Slot{Verity: parts[2], Data: parts[3]}, img.header.Image) {
		l.t.Error("slot A does not hold the image's store")
	}
	if !bytes.Equal(l.file("EFI/Linux/chalkos_1.efi"), img.UKI) {
		l.t.Error("the ESP does not hold the image's UKI")
	}
	if !bytes.Equal(l.file("EFI/BOOT/BOOTX64.EFI"), img.BootLoader) {
		l.t.Error("the ESP does not hold the image's boot loader")
	}
	for _, dir := range []string{"EFI/Linux", "EFI/BOOT"} {
		files, _ := os.ReadDir(filepath.Join(l.esp(), dir))
		if len(files) != 1 {
			l.t.Errorf("%s holds %d files, want one", dir, len(files))
		}
	}
	if !l.installed() {
		l.t.Error("STATE holds no installed marker")
	}
	if s, found, err := slot.Read(slot.Dir(filepath.Join(l.state(), "config"), img.Root)); err != nil || !found || len(s.Identity) == 0 {
		l.t.Errorf("STATE holds no config slot of the image: %+v, %v", s, err)
	}
	var entry string
	for _, e := range l.r.efi.entries {
		if e.label == bootLabel && e.partUUID == parts[1].UUID {
			if entry != "" {
				l.t.Errorf("two boot entries for the target's ESP: %s and %s", entry, e.num)
			}
			entry = e.num
		}
	}
	if entry == "" || l.r.efi.bootNext != entry {
		l.t.Errorf("firmware boots %q next, want the target's entry %q", l.r.efi.bootNext, entry)
	}
}

func TestFromPartsInstallsOntoEmptyDisk(t *testing.T) {
	l := newPartsLab(t)
	img := newPartsImage(t, "a")
	if err := l.install(img); err != nil {
		t.Fatal(err)
	}
	l.checkInstalled(img)
	if !hasPrefix(l.r.Calls, "systemd-repart --dry-run=no --seed=random --definitions="+filepath.Join(l.i.WorkDir, "system")+" --tpm2-pcrs=7 --empty=require /dev/vdb") {
		t.Errorf("the target was not laid out with the image's definitions: %q", l.r.Calls)
	}
	if l.writes != 2 {
		t.Errorf("slot A's partitions were opened for writing %d times, want twice", l.writes)
	}
	if mounted, _ := l.r.host.Mounted(filepath.Join(l.i.WorkDir, "esp")); mounted {
		t.Error("the ESP is still mounted")
	}
}

// TestFromPartsOnFourKnDisk installs onto a disk with 4096-byte sectors, which sfdisk uses as the
// unit of sizes. A store larger than an eighth of the 2 MiB slot must fit. A store larger than the
// slot is refused before anything changes, both on an empty disk and on one from an earlier
// attempt.
func TestFromPartsOnFourKnDisk(t *testing.T) {
	img := newPartsImage(t, "a")
	l := newPartsLabOf(t, 4096, labTarget.Size)
	if err := l.install(img); err != nil {
		t.Fatal(err)
	}
	l.checkInstalled(img)
	l = newPartsLabOf(t, 4096, labTarget.Size)
	l.stopAt(img, "write the store")
	if err := l.install(img); err != nil {
		t.Fatal(err)
	}
	l.checkInstalled(img)

	large := newPartsImageOfBlocks(t, "a", 600)
	for _, laidOut := range []bool{false, true} {
		l := newPartsLabOf(t, 4096, labTarget.Size)
		if laidOut {
			l.stopAt(img, "write the store")
		}
		before := l.table()
		l.i.Change = func(what string) error {
			t.Errorf("changed: %s", what)
			return errStop
		}
		if err := l.install(large); err == nil || !strings.Contains(err.Error(), "not fit") {
			t.Errorf("install = %v, want the store refused as too large", err)
		}
		if after := l.table(); fmt.Sprint(after) != fmt.Sprint(before) {
			t.Errorf("the partitions changed:\n%v\n%v", before, after)
		}
	}
}

var errStop = errors.New("stop")

// TestFromPartsInterrupted stops an install before each change. The target must not boot until it
// has the boot loader, and must never count as installed too early. Running the install again
// completes it, and slot A is not written again if it already has the image.
func TestFromPartsInterrupted(t *testing.T) {
	img := newPartsImage(t, "a")
	var changes []string
	l := newPartsLab(t)
	l.i.Change = func(what string) error {
		changes = append(changes, what)
		return nil
	}
	if err := l.install(img); err != nil {
		t.Fatal(err)
	}
	t.Logf("changes: %q", changes)
	loaderAt, activatedAt := -1, -1
	for n, c := range changes {
		switch {
		case c == "name the boot loader":
			loaderAt = n
		case strings.HasPrefix(c, "label partition 3"):
			activatedAt = n
		}
	}
	if loaderAt < 0 || activatedAt < 0 {
		t.Fatal("the install names no boot loader or activates no slot")
	}
	for n, change := range changes {
		t.Run(change, func(t *testing.T) {
			l := newPartsLab(t)
			calls := 0
			l.i.Change = func(string) error {
				calls++
				if calls == n+1 {
					return errStop
				}
				return nil
			}
			if err := l.install(img); !errors.Is(err, errStop) {
				t.Fatalf("install = %v, want the stop", err)
			}
			if l.bootable() != (n > loaderAt) {
				t.Errorf("the target boots: %v, after a stop at %q", l.bootable(), change)
			}
			if l.installed() {
				t.Error("the target is installed")
			}
			if l.r.holds(labDev) {
				t.Error("the stopped install left a partition of the target mounted or open")
			}
			l.i.Change = nil
			l.writes = 0
			if err := l.install(img); err != nil {
				t.Fatal(err)
			}
			if n > activatedAt && l.writes != 0 {
				t.Errorf("slot A was written again after a stop at %q", change)
			}
			l.checkInstalled(img)
		})
	}
}

// TestFromPartsInterruptedTransfer cuts the stream in the middle of each part of the image.
func TestFromPartsInterruptedTransfer(t *testing.T) {
	img := newPartsImage(t, "a")
	store, hash, uki, loader := int64(len(img.Store)), int64(len(img.HashTree)), int64(len(img.UKI)), int64(len(img.BootLoader))
	for _, cut := range []int64{0, store / 2, store + hash/2, store + hash + uki/2, store + hash + uki + loader/2} {
		l := newPartsLab(t)
		req := l.request(img)
		req.Parts = io.LimitReader(img.Stream(), cut)
		if err := l.i.FromParts(context.Background(), req); err == nil || !strings.Contains(err.Error(), "receive") {
			t.Errorf("a stream cut after %d bytes: %v", cut, err)
		}
		if l.bootable() || l.installed() {
			t.Errorf("a stream cut after %d bytes left a bootable or installed target", cut)
		}
		if err := l.install(img); err != nil {
			t.Fatal(err)
		}
		l.checkInstalled(img)
	}
}

// foreignTable gives the target the GPT of another system.
func (l *partsLab) foreignTable() {
	l.t.Helper()
	sfdisk := exec.Command("sfdisk", "--quiet", l.disk)
	sfdisk.Stdin = strings.NewReader("label: gpt\nsize=16MiB, type=0FC63DAF-8483-4772-8E79-3D69D8477DE4, name=data\n")
	if out, err := sfdisk.CombinedOutput(); err != nil {
		l.t.Fatalf("sfdisk: %v: %s", err, out)
	}
}

// enforceSecureBoot turns Secure Boot on, with db as the certificates in db and revoked as those in
// dbx, if any.
func (l *partsLab) enforceSecureBoot(db []byte, revoked ...[]byte) {
	l.t.Helper()
	var dbx []byte
	for _, der := range revoked {
		dbx = append(dbx, ukitest.SignatureList(der)...)
	}
	for _, v := range []struct {
		name, vendor string
		value        []byte
	}{
		{"SecureBoot", secureboot.GlobalVendor, []byte{1}},
		{"SetupMode", secureboot.GlobalVendor, []byte{0}},
		{"db", secureboot.SecurityVendor, db},
		{"dbx", secureboot.SecurityVendor, dbx},
	} {
		write(l.t, filepath.Join(l.efivars, v.name+"-"+v.vendor), string(append([]byte{7, 0, 0, 0}, v.value...)))
	}
}

// TestFromPartsRefuses checks cases that an install refuses. The target must then neither boot nor
// count as installed.
func TestFromPartsRefuses(t *testing.T) {
	img := newPartsImage(t, "a")
	keys := t.TempDir()
	key, cert, der := imagetest.Signer(t, keys, "db")
	signed := img
	signed.UKI, signed.BootLoader = imagetest.Sign(t, img.UKI, key, cert), imagetest.Sign(t, img.BootLoader, key, cert)
	signed.header = signed.headerFor()
	unsignedLoader := signed
	unsignedLoader.BootLoader = img.BootLoader
	unsignedLoader.header = unsignedLoader.headerFor()
	// The boot loader is signed by another db certificate, which is listed in dbx.
	revokedKey, revokedCert, revokedDER := imagetest.Signer(t, keys, "revoked")
	revokedLoader := signed
	revokedLoader.BootLoader = imagetest.Sign(t, img.BootLoader, revokedKey, revokedCert)
	revokedLoader.header = revokedLoader.headerFor()
	armLoader := img
	armLoader.BootLoader = ukitest.WithMachine(img.BootLoader, 0xaa64)
	armLoader.header = armLoader.headerFor()
	for _, tc := range []struct {
		name  string
		setup func(l *partsLab)
		img   partsImage
		edit  func(r *PartsRequest)
		want  string
	}{
		{"a foreign partition table", func(l *partsLab) { l.foreignTable() }, img, nil, "is not one an earlier install of this image left"},
		{"a file system on the disk", func(l *partsLab) {
			if out, err := exec.Command("mkfs.ext4", "-q", l.disk).CombinedOutput(); err != nil {
				t.Fatalf("mkfs.ext4: %v: %s", err, out)
			}
		}, img, nil, "carries data (ext4)"},
		{"an installed disk", func(l *partsLab) {
			if err := l.install(img); err != nil {
				t.Fatal(err)
			}
			os.Remove(filepath.Join(l.esp(), "EFI/BOOT/BOOTX64.EFI"))
			l.r.efi.bootNext = ""
		}, img, nil, "holds an installed node"},
		{"STATE this machine's TPM does not open", func(l *partsLab) {
			l.stopAt(img, "write the UKI")
			l.luksState()
			l.tpmFails = true
		}, img, nil, "does not open on this machine"},
		{"an installed disk of another image", func(l *partsLab) {
			if err := l.install(img); err != nil {
				t.Fatal(err)
			}
			os.Remove(filepath.Join(l.esp(), "EFI/BOOT/BOOTX64.EFI"))
			l.r.efi.bootNext = ""
		}, newPartsImage(t, "b"), nil, "holds an installed node"},
		{"slot A of another image whose config STATE holds", func(l *partsLab) { l.stopAt(img, "write the boot loader") }, newPartsImage(t, "b"), nil, "of another image, whose config STATE holds"},
		{"a corrupt boot loader", nil, img, func(r *PartsRequest) { r.Image.BootLoader.SHA256 = upgradetest.Sum(nil) }, "the boot loader's SHA-256"},
		{"a boot loader for another machine", nil, armLoader, nil, "the boot loader is built for arm64, but the image names x86-64"},
		{"an unsigned boot loader", func(l *partsLab) { l.enforceSecureBoot(ukitest.SignatureList(der)) }, unsignedLoader, nil, "Secure Boot would refuse the boot loader"},
		{"a signer dbx lists", func(l *partsLab) { l.enforceSecureBoot(ukitest.SignatureList(der), der) }, signed, nil, "Secure Boot would refuse the UKI"},
		{"a boot loader signer dbx lists", func(l *partsLab) {
			l.enforceSecureBoot(append(ukitest.SignatureList(der), ukitest.SignatureList(revokedDER)...), revokedDER)
		}, revokedLoader, nil, "Secure Boot would refuse the boot loader"},
		{"a wrong store SHA-256 on a resumed install", func(l *partsLab) { l.stopAt(img, "write the UKI") }, img, func(r *PartsRequest) { r.Image.Store.SHA256 = upgradetest.Sum(nil) }, "the store's SHA-256"},
		{"a wrong hash tree SHA-256 on a resumed install", func(l *partsLab) { l.stopAt(img, "write the UKI") }, img, func(r *PartsRequest) { r.Image.Verity.SHA256 = upgradetest.Sum(nil) }, "the hash tree's SHA-256"},
		{"a header without a boot loader", nil, img, func(r *PartsRequest) { r.Image.BootLoader = imagepart.Part{} }, "brings no boot loader"},
		{"more than the header names", nil, img, func(r *PartsRequest) { r.Parts = io.MultiReader(img.Stream(), strings.NewReader("x")) }, "the stream goes on after the boot loader"},
		{"parts failing at their end", nil, img, func(r *PartsRequest) {
			r.Parts = io.MultiReader(img.Stream(), iotest.ErrReader(errors.New("connection reset")))
		}, "connection reset"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := newPartsLab(t)
			if tc.setup != nil {
				tc.setup(l)
			}
			before, image := l.table(), l.image()
			l.r.Calls = nil
			req := l.request(tc.img)
			if tc.edit != nil {
				tc.edit(&req)
			}
			err := l.i.FromParts(context.Background(), req)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("install = %v, want %q", err, tc.want)
			}
			if l.bootable() {
				t.Error("the target boots")
			}
			if strings.Contains(tc.want, "--wipe-disk") || strings.Contains(err.Error(), "--wipe-disk") {
				if after := l.table(); fmt.Sprint(after) != fmt.Sprint(before) {
					t.Errorf("the refused target's partitions changed:\n%v\n%v", before, after)
				}
				if !bytes.Equal(l.image(), image) {
					t.Error("the refused target changed")
				}
				if hasPrefix(l.r.Calls, "e2fsck") {
					t.Errorf("checked a file system of the refused target: %q", l.r.Calls)
				}
			}
			if l.tpmFails && !hasPrefix(l.r.Calls, "systemd-cryptsetup attach state /dev/vdb6 - tpm2-device=auto,headless=true,read-only") {
				t.Errorf("STATE was not opened read-only: %q", l.r.Calls)
			}
			if !strings.HasPrefix(tc.name, "an installed disk") && l.installed() {
				t.Error("the target is installed")
			}
			if l.r.efi.bootNext != "" {
				t.Errorf("firmware boots %s next", l.r.efi.bootNext)
			}
		})
	}
}

// stopAt runs an install of img that stops before the given change.
func (l *partsLab) stopAt(img partsImage, change string) {
	l.t.Helper()
	l.i.Change = func(what string) error {
		if what == change {
			return errStop
		}
		return nil
	}
	if err := l.install(img); !errors.Is(err, errStop) {
		l.t.Fatalf("install = %v, want the stop at %q", err, change)
	}
	l.i.Change = nil
}

// luksState writes a LUKS header to STATE, like on a node with an encrypted STATE.
func (l *partsLab) luksState() {
	l.t.Helper()
	if _, err := exec.LookPath("cryptsetup"); err != nil {
		l.t.Skip("cryptsetup not in PATH")
	}
	header := filepath.Join(l.t.TempDir(), "luks")
	if err := os.WriteFile(header, nil, 0o644); err != nil {
		l.t.Fatal(err)
	}
	if err := os.Truncate(header, 16*mib); err != nil {
		l.t.Fatal(err)
	}
	luks := exec.Command("cryptsetup", "luksFormat", "--batch-mode", "--type", "luks2", "--pbkdf", "pbkdf2", "--pbkdf-force-iterations", "1000", "--key-file", "-", header)
	luks.Stdin = strings.NewReader("key")
	if out, err := luks.CombinedOutput(); err != nil {
		l.t.Fatalf("cryptsetup: %v: %s", err, out)
	}
	data, err := os.ReadFile(header)
	if err != nil {
		l.t.Fatal(err)
	}
	for _, p := range l.table() {
		if p.Name == stateLabel {
			f, err := os.OpenFile(l.disk, os.O_WRONLY, 0)
			if err != nil {
				l.t.Fatal(err)
			}
			defer f.Close()
			if _, err := f.WriteAt(data, p.Start*l.sector); err != nil {
				l.t.Fatal(err)
			}
			return
		}
	}
	l.t.Fatal("no STATE")
}

// TestFromPartsWipesAForeignDisk checks that --wipe-disk lays out a disk that has another system.
func TestFromPartsWipesAForeignDisk(t *testing.T) {
	img := newPartsImage(t, "a")
	for _, setup := range []func(l *partsLab){
		func(l *partsLab) { l.foreignTable() },
		func(l *partsLab) {
			if err := l.install(newPartsImage(t, "b")); err != nil {
				t.Fatal(err)
			}
		},
	} {
		l := newPartsLab(t)
		setup(l)
		l.diskLog.reread = 0
		req := l.request(img)
		req.WipeDisk = true
		if err := l.i.FromParts(context.Background(), req); err != nil {
			t.Fatal(err)
		}
		l.checkInstalled(img)
		if l.diskLog.reread != 1 {
			t.Errorf("the partition table was reread %d times after the wipe, want once", l.diskLog.reread)
		}
	}
}

// TestFromPartsUnderSecureBoot installs an image whose UKI and boot loader are signed with a db
// certificate.
func TestFromPartsUnderSecureBoot(t *testing.T) {
	img := newPartsImage(t, "a")
	key, cert, der := imagetest.Signer(t, t.TempDir(), "db")
	img.UKI, img.BootLoader = imagetest.Sign(t, img.UKI, key, cert), imagetest.Sign(t, img.BootLoader, key, cert)
	img.header = img.headerFor()
	l := newPartsLab(t)
	l.enforceSecureBoot(ukitest.SignatureList(der))
	if err := l.install(img); err != nil {
		t.Fatal(err)
	}
	l.checkInstalled(img)
}

// diskLog records the changes to the target disk.
type diskLog struct {
	reread int
	writes []diskWrite
}

type diskWrite struct {
	off  int64
	n    int
	zero bool
}

// fileDisk uses a file as a disk. It records writes and rereads of the partition table.
type fileDisk struct {
	*os.File
	log *diskLog
}

func (d fileDisk) WriteAt(p []byte, off int64) (int, error) {
	d.log.writes = append(d.log.writes, diskWrite{off, len(p), !bytes.ContainsFunc(p, func(r rune) bool { return r != 0 })})
	return d.File.WriteAt(p, off)
}

func (d fileDisk) RereadPartitions() error { d.log.reread++; return nil }

const (
	// staleUUID is the ESP of an earlier attempt, which no longer exists on any disk.
	staleUUID = "5ca1ab1e-0000-4000-8000-000000000000"
	// otherUUID is the ESP of a chalkos node on another disk.
	otherUUID = "0717e400-0000-4000-8000-000000000000"
)

// TestFromPartsBootsTheNewEntry checks that the target's entry becomes the next boot. Entries of
// earlier attempts whose ESP no longer exists are deleted, and those of other disks stay.
func TestFromPartsBootsTheNewEntry(t *testing.T) {
	l := newPartsLab(t)
	links := filepath.Join(l.i.Host.DevRoot, "disk", "by-partuuid")
	if err := os.MkdirAll(links, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../../vda", filepath.Join(links, otherUUID)); err != nil {
		t.Fatal(err)
	}
	l.r.efi = &fakeEFI{
		entries: []efiEntry{{"0001", "UEFI Misc Device", ""}, {"0003", "chalkos", staleUUID}, {"0005", "chalkos", otherUUID}},
		next:    6,
	}
	img := newPartsImage(t, "a")
	if err := l.install(img); err != nil {
		t.Fatal(err)
	}
	l.checkInstalled(img)
	want := []efiEntry{{"0001", "UEFI Misc Device", ""}, {"0005", "chalkos", otherUUID}, {"0006", "chalkos", l.table()[1].UUID}}
	if !reflect.DeepEqual(l.r.efi.entries, want) || l.r.efi.bootNext != "0006" {
		t.Errorf("boot entries = %+v, next %s; want %+v, next 0006", l.r.efi.entries, l.r.efi.bootNext, want)
	}
	if !reflect.DeepEqual(l.r.efi.deleted, []string{"0003"}) {
		t.Errorf("deleted boot entries %v, want only the stale 0003", l.r.efi.deleted)
	}
}

// TestFromPartsRefusesBeforeTouchingTheDisk checks that requests that cannot be installed are
// refused before any tool runs.
func TestFromPartsRefusesBeforeTouchingTheDisk(t *testing.T) {
	img := newPartsImage(t, "a")
	for _, tc := range []struct {
		name  string
		setup func(l *partsLab, r *PartsRequest)
		want  string
	}{
		{"the installer's disk", func(_ *partsLab, r *PartsRequest) { r.Target = storage.Ref{Path: "/dev/vda"} }, "the installer runs from"},
		{"a dangling boot disk link", func(l *partsLab, _ *PartsRequest) { l.linkBootDisk("../vdz") }, "find the disk the installer runs from"},
		{"a boot disk link to a partition", func(l *partsLab, _ *PartsRequest) { l.linkBootDisk("../vda1") }, "not a whole disk"},
		{"an invalid storage section", func(_ *partsLab, r *PartsRequest) {
			r.Section.Volumes["data"] = storage.Volume{Disk: storage.SystemDisk, Label: "state", Format: "ext4"}
		}, `label "state"`},
		{"a machine of an unknown architecture", func(l *partsLab, _ *PartsRequest) { l.i.Architecture = "" }, "builds no images for this machine's architecture"},
		{"an image of another architecture", func(_ *partsLab, r *PartsRequest) { r.Image.Architecture = "arm64" }, "the image is built for arm64, this machine for x86-64"},
		{"missing Pi firmware", func(l *partsLab, r *PartsRequest) {
			l.i.Architecture, r.Image.Architecture = "arm64", "arm64"
			l.i.BootESP = t.TempDir()
			r.Image.Platform = "raspberry-pi-4"
		}, "raspberry-pi-4 from the installer's PIBOOT"},
		{"definitions without STATE", func(_ *partsLab, r *PartsRequest) {
			r.SystemDefinitions = maps.Clone(labDefinitions)
			delete(r.SystemDefinitions, "50-state.conf")
		}, "an ESP, two store slots and STATE"},
		{"definitions that do not format the ESP", func(_ *partsLab, r *PartsRequest) {
			r.SystemDefinitions = maps.Clone(labDefinitions)
			r.SystemDefinitions["00-esp.conf"] = "[Partition]\nType=esp\n"
		}, "does not format the ESP"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := newPartsLab(t)
			req := l.request(img)
			req.WipeDisk = true
			tc.setup(l, &req)
			err := l.i.FromParts(context.Background(), req)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
			if len(l.r.Calls) != 0 || len(l.diskLog.writes) != 0 {
				t.Errorf("ran %v and wrote %v", l.r.Calls, l.diskLog.writes)
			}
		})
	}
}

// linkBootDisk makes the boot disk's link point to target.
func (l *partsLab) linkBootDisk(target string) {
	l.t.Helper()
	link := filepath.Join(l.i.Host.DevRoot, "disk", "chalk-boot-disk")
	if err := os.Remove(link); err != nil {
		l.t.Fatal(err)
	}
	write(l.t, filepath.Join(l.i.Host.DevRoot, "vda1"), "")
	if err := os.Symlink(target, link); err != nil {
		l.t.Fatal(err)
	}
}

// TestFromPartsWithoutABootDiskLink checks that an install works if the installer's disk is unknown
// because udev created no link to it.
func TestFromPartsWithoutABootDiskLink(t *testing.T) {
	l := newPartsLab(t)
	if err := os.Remove(filepath.Join(l.i.Host.DevRoot, "disk", "chalk-boot-disk")); err != nil {
		t.Fatal(err)
	}
	img := newPartsImage(t, "a")
	if err := l.install(img); err != nil {
		t.Fatal(err)
	}
	l.checkInstalled(img)
}

// TestFromPartsFromTheInstallerISO checks an install from the installer's ISO. Its boot disk link
// points to the loop device that systemd attaches to the CD-ROM, which is not a disk.
func TestFromPartsFromTheInstallerISO(t *testing.T) {
	l := newPartsLab(t)
	write(t, filepath.Join(l.i.Host.DevRoot, "loop0"), "")
	l.linkBootDisk("../loop0")
	img := newPartsImage(t, "a")
	if err := l.install(img); err != nil {
		t.Fatal(err)
	}
	l.checkInstalled(img)
}

func TestFromPartsRefusesDiskInUse(t *testing.T) {
	l := newPartsLab(t)
	l.i.OpenDisk = func(context.Context, string) (Disk, error) {
		return nil, &os.PathError{Op: "open", Path: labDev, Err: syscall.EBUSY}
	}
	if err := l.install(newPartsImage(t, "a")); err == nil || !strings.Contains(err.Error(), "is in use") {
		t.Fatalf("err = %v", err)
	}
}

// TestFromPartsReleasesTheTarget checks that an install first releases what a crashed chalkd left
// in use: the target's STATE, its ESP and the store in slot A, in this order. It releases STATE
// again if the install fails.
func TestFromPartsReleasesTheTarget(t *testing.T) {
	img := newPartsImage(t, "a")
	l := newPartsLab(t)
	l.stopAt(img, "write the identity")
	if l.r.holds(labDev) {
		t.Fatal("the failed install left the target's STATE mounted or open")
	}
	for _, p := range l.table() {
		if p.Name == stateLabel {
			l.r.host.SetMapped("state", p.Node)
			l.leaveMounted(hostops.Mapper("state"), l.i.StateDir)
		}
	}
	espDir, storeDir := filepath.Join(l.i.WorkDir, "esp"), filepath.Join(l.i.WorkDir, "store")
	l.leaveMounted(labDev+"1", espDir)
	l.r.host.SetMapped(upgrade.StoreMapping, labDev+"3")
	l.leaveMounted(hostops.Mapper(upgrade.StoreMapping), storeDir)
	l.r.Calls = nil
	if err := l.install(img); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, l.r.Calls[:5], []string{"umount " + l.i.StateDir, "systemd-cryptsetup detach state", "umount " + espDir, "umount " + storeDir, "veritysetup close " + upgrade.StoreMapping})
	l.checkInstalled(img)
}

// TestOpenExclusiveGivesUp checks that waiting for a disk locked by another program ends at the
// context's deadline. If the install ignores its client's cancellation, it ends after diskLockWait.
func TestOpenExclusiveGivesUp(t *testing.T) {
	path := filepath.Join(t.TempDir(), "disk")
	write(t, path, "")
	d, err := openExclusive(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	defer func(wait time.Duration) { diskLockWait = wait }(diskLockWait)
	diskLockWait = 300 * time.Millisecond
	deadline, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
	defer cancel()
	uncanceled, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for _, tc := range []struct {
		ctx  context.Context
		want string
	}{
		{deadline, "the target disk is locked by another process"},
		{context.WithoutCancel(uncanceled), "another program kept the target disk " + path + " locked for 300ms"},
	} {
		start := time.Now()
		if _, err := openExclusive(tc.ctx, path); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("err = %v, want %q", err, tc.want)
		}
		if waited := time.Since(start); waited > 2*time.Second {
			t.Errorf("waited %s for the lock", waited)
		}
	}
}

// countMount increases the mount count in the superblock of an ext4 file system that is not marked
// read-only, like the kernel. Such a mount writes to the disk.
func (l *partsLab) countMount(source string) error {
	n, err := strconv.Atoi(strings.TrimPrefix(source, labDev))
	if err != nil || !strings.HasPrefix(source, labDev) {
		return nil
	}
	p := l.table()[n]
	f, err := os.OpenFile(l.disk, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	sb := make([]byte, 1024)
	off := p.Start*l.sector + 1024
	if _, err := f.ReadAt(sb, off); err != nil {
		return err
	}
	if binary.LittleEndian.Uint16(sb[56:]) != 0xef53 {
		return nil
	}
	binary.LittleEndian.PutUint16(sb[52:], binary.LittleEndian.Uint16(sb[52:])+1)
	// With metadata_csum, the superblock ends with its CRC32C.
	if binary.LittleEndian.Uint32(sb[100:])&0x400 != 0 {
		binary.LittleEndian.PutUint32(sb[1020:], ^crc32.Checksum(sb[:1020], crc32.MakeTable(crc32.Castagnoli)))
	}
	_, err = f.WriteAt(sb, off)
	return err
}

// image returns the content of the target disk.
func (l *partsLab) image() []byte {
	l.t.Helper()
	data, err := os.ReadFile(l.disk)
	if err != nil {
		l.t.Fatal(err)
	}
	return data
}

// TestFromPartsWithTheImageDefinitions installs with the definitions from the test image, on a disk
// large enough for its system region. It also continues an install that stopped after the disk was
// laid out. This proves that the partitions created by repart match the definitions.
func TestFromPartsWithTheImageDefinitions(t *testing.T) {
	dir := os.Getenv("CHALKOS_TEST_IMAGE_DEFINITIONS")
	if dir == "" {
		t.Skip("CHALKOS_TEST_IMAGE_DEFINITIONS not set")
	}
	defs, err := readDefinitions(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(defs) == 0 {
		t.Fatalf("no definitions in %s", dir)
	}
	for name, text := range defs {
		// The file systems of the build sandbox do not support user extended attributes; see
		// labDefinitions.
		if strings.Contains(text, "Format=ext4") {
			defs[name] = text + "AddValidateFS=no\n"
		}
	}
	img := newPartsImage(t, "a")
	l := newPartsLabOf(t, 512, 5<<30)
	l.defs = defs
	laidOut := false
	l.i.Change = func(what string) error {
		if laidOut {
			return errStop
		}
		laidOut = what == "lay out the target disk"
		return nil
	}
	if err := l.install(img); !errors.Is(err, errStop) {
		t.Fatalf("install = %v, want the stop after the layout", err)
	}
	l.i.Change = nil
	if err := l.install(img); err != nil {
		t.Fatal(err)
	}
	l.checkInstalled(img)
}

// TestFromPartsUnbootsAResumedTarget stops an install after the boot loader is written and the
// target is set to boot next. The next run is then refused because of a signature. It must have
// removed the boot loader and BootNext first, so that the unfinished target does not boot.
func TestFromPartsUnbootsAResumedTarget(t *testing.T) {
	img := newPartsImage(t, "a")
	l := newPartsLab(t)
	l.stopAt(img, "mark the node installed")
	if !l.bootable() || l.r.efi.bootNext == "" {
		t.Fatal("the stopped install left no boot loader or BootNext")
	}
	_, _, der := imagetest.Signer(t, t.TempDir(), "db")
	l.enforceSecureBoot(ukitest.SignatureList(der))
	if err := l.install(img); err == nil || !strings.Contains(err.Error(), "Secure Boot would refuse the UKI") {
		t.Fatalf("install = %v, want the unsigned UKI refused", err)
	}
	if l.bootable() {
		t.Error("the refused run left the boot loader")
	}
	if l.r.efi.bootNext != "" {
		t.Errorf("firmware boots %s next", l.r.efi.bootNext)
	}
	if l.installed() {
		t.Error("the target is installed")
	}
	os.Remove(filepath.Join(l.efivars, "SecureBoot-8be4df61-93ca-11d2-aa0d-00e098032b8c"))
	if err := l.install(img); err != nil {
		t.Fatal(err)
	}
	l.checkInstalled(img)
}

// TestFromPartsLeavesOneUKI continues an install on an ESP with other UKIs: with higher
// generations, with names that have no generation, half-written, staged by an upgrade, and with
// another image ID. Only the install's own chalkos_1.efi must stay, so that systemd-boot boots it.
func TestFromPartsLeavesOneUKI(t *testing.T) {
	img := newPartsImage(t, "a")
	l := newPartsLab(t)
	l.stopAt(img, "name the UKI chalkos_1.efi")
	other := ukitest.UKI(map[string]string{"IMAGE_ID": "chalkos", "IMAGE_VERSION": "", "CHALKOS_BOOT_TRIES": "3"}, fmt.Sprintf("usrhash=%x", upgradetest.Sum([]byte("another store"))))
	acme := ukitest.UKI(map[string]string{"IMAGE_ID": "acme"}, fmt.Sprintf("usrhash=%x", upgradetest.Sum([]byte("acme"))))
	for name, data := range map[string][]byte{
		"chalkos_5+0-3.efi": other,
		// An image that an upgrade staged on the disk earlier.
		esp.StagedName("chalkos", 6): other,
		"chalkos.efi":                other,
		"acme_1.efi":                 acme,
	} {
		if err := os.WriteFile(filepath.Join(l.esp(), "EFI/Linux", name), data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	staged, err := esp.Temporary(l.esp(), upgradetest.Sum(nil))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(staged, other[:100], 0o644); err != nil {
		t.Fatal(err)
	}
	if err := l.install(img); err != nil {
		t.Fatal(err)
	}
	files, _ := os.ReadDir(filepath.Join(l.esp(), "EFI/Linux"))
	var names []string
	for _, f := range files {
		names = append(names, f.Name())
	}
	if !slices.Equal(names, []string{"chalkos_1.efi"}) || !bytes.Equal(l.file("EFI/Linux/chalkos_1.efi"), img.UKI) {
		t.Errorf("the ESP holds %q, want the image's UKI as chalkos_1.efi alone", names)
	}
}

// TestFromPartsRecordsTheImage checks that the provenance record in the request is written to STATE
// at the path that chalkd reads.
func TestFromPartsRecordsTheImage(t *testing.T) {
	img := newPartsImage(t, "a")
	l := newPartsLab(t)
	req := l.request(img)
	record := []byte(`{"` + hex.EncodeToString(img.Root) + `": {"revision": "a1b2c3d4e5f6", "tag": "v1.5.0"}}` + "\n")
	req.Images = record
	if err := l.i.FromParts(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	for _, p := range l.table() {
		if p.Name != stateLabel {
			continue
		}
		if got, err := os.ReadFile(filepath.Join(l.fs, p.UUID, upgrade.ImagesRecord)); err != nil || !bytes.Equal(got, record) {
			t.Errorf("STATE's %s = %q, %v; want %q", upgrade.ImagesRecord, got, err, record)
		}
	}
}

// TestFromPartsSeedsTheFence checks that the fence in the request is written to STATE at the path
// that chalkd reads.
func TestFromPartsSeedsTheFence(t *testing.T) {
	img := newPartsImage(t, "a")
	l := newPartsLab(t)
	req := l.request(img)
	fence := fencefile.Record{Cluster: "lab", Generation: 3, Accepted: time.Date(2026, 12, 2, 10, 44, 31, 0, time.UTC)}
	req.Fence = &fence
	if err := l.i.FromParts(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	for _, p := range l.table() {
		if p.Name != stateLabel {
			continue
		}
		if got, err := fencefile.Read(filepath.Join(l.fs, p.UUID)); err != nil || got == nil || *got != fence {
			t.Errorf("STATE's %s = %+v, %v; want %+v", fencefile.Path, got, err, fence)
		}
	}
}

// TestFromPartsChecksTheConfigWithTheImage checks when and how the image checks the config. Slot A
// already has the store, mounted through dm-verity, and the ESP has the UKI. STATE has none of the
// node's data yet, and the target does not boot. The check gets the system that the UKI boots. The
// install then writes the config slot and payloads that the check returned.
func TestFromPartsChecksTheConfigWithTheImage(t *testing.T) {
	img := newPartsImage(t, "a")
	l := newPartsLab(t)
	req := l.request(img)
	passed, err := req.Check(context.Background(), nil, "")
	if err != nil {
		t.Fatal(err)
	}
	passed.Config.Version = "checked"
	passed.State = []func(string) error{func(dir string) error { return os.WriteFile(filepath.Join(dir, "payload"), []byte("checked"), 0o600) }}
	checks := 0
	req.Check = func(_ context.Context, _ Store, system string) (Checked, error) {
		checks++
		if system != "/nix/store/x" {
			t.Errorf("the check got the system %q, want the UKI's init= directory", system)
		}
		if !slices.Contains(l.r.Calls, "mount -t erofs -o ro,nosuid,nodev /dev/mapper/"+upgrade.StoreMapping+" "+filepath.Join(l.i.WorkDir, "store")) {
			t.Errorf("the store is not mounted for the check: %q", l.r.Calls)
		}
		if !bytes.Equal(l.file("EFI/Linux/chalkos_1.efi"), img.UKI) {
			t.Error("the ESP does not hold the UKI at the check")
		}
		if l.bootable() || l.r.efi.bootNext != "" {
			t.Error("the target boots before the check")
		}
		if mounted, _ := l.r.host.Mounted(l.i.StateDir); mounted {
			t.Error("STATE is open at the check")
		}
		return passed, nil
	}
	if err := l.i.FromParts(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	l.checkInstalled(img)
	if checks != 1 {
		t.Errorf("the image checked the config %d times, want once", checks)
	}
	parts := l.table()
	open := "veritysetup open " + parts[3].Node + " " + upgrade.StoreMapping + " " + parts[2].Node + " " + hex.EncodeToString(img.Root)
	if !slices.Contains(l.r.Calls, open) || !slices.Contains(l.r.Calls, "veritysetup close "+upgrade.StoreMapping) {
		t.Errorf("the store was not opened through dm-verity with the root hash and closed: %q", l.r.Calls)
	}
	if mounted, _ := l.r.host.Mounted(filepath.Join(l.i.WorkDir, "store")); mounted {
		t.Error("the install left the store mounted")
	}
	if l.r.host.Mapped(upgrade.StoreMapping) {
		t.Error("the install left the store's dm-verity device open")
	}
	if s, _, err := slot.Read(slot.Dir(filepath.Join(l.state(), "config"), img.Root)); err != nil || s.Version != "checked" {
		t.Errorf("STATE holds the config %q, want the one the check gave: %v", s.Version, err)
	}
	if got, err := os.ReadFile(filepath.Join(l.state(), "payload")); err != nil || string(got) != "checked" {
		t.Errorf("STATE holds the payload %q, want the one the check gave: %v", got, err)
	}
}

// TestFromPartsRefusedByTheImage checks the target after the image refuses the config. It has no
// boot loader, BootNext or boot entry, and none of the node's data on STATE. Another install of the
// image with a valid config continues without writing slot A again.
func TestFromPartsRefusedByTheImage(t *testing.T) {
	img := newPartsImage(t, "a")
	l := newPartsLab(t)
	req := l.request(img)
	req.Check = func(context.Context, Store, string) (Checked, error) {
		return Checked{}, errors.New("the config is refused: Greeting/hello: spec.message: the message shouts")
	}
	err := l.i.FromParts(context.Background(), req)
	if err == nil || err.Error() != "the config is refused: Greeting/hello: spec.message: the message shouts; the target disk boots nothing, and an install of the image continues on it" {
		t.Fatalf("install = %v, want the image's refusal", err)
	}
	if l.bootable() || l.r.efi.bootNext != "" || l.installed() {
		t.Errorf("the refused target boots: %v, next %q, installed %v", l.bootable(), l.r.efi.bootNext, l.installed())
	}
	for _, e := range l.r.efi.entries {
		if e.label == bootLabel {
			t.Errorf("the refused install added the boot entry %s", e.num)
		}
	}
	if _, err := os.Stat(filepath.Join(l.state(), "config")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("STATE holds config after the refusal: %v", err)
	}
	if l.r.holds(labDev) {
		t.Error("the refused install left the store or STATE open")
	}
	l.writes = 0
	if err := l.install(img); err != nil {
		t.Fatal(err)
	}
	if l.writes != 0 {
		t.Error("the install after the refusal wrote slot A again")
	}
	l.checkInstalled(img)
}

// TestFromPartsWritesAnotherImageOverAnUninstalledTarget installs another image onto a target from
// an earlier install that stopped before STATE had any of the node's data, for example because the
// image's checker refused the config.
//
// Without --wipe-disk, the install overwrites slot A and replaces the other image's UKI. If that
// UKI stayed and its image ID sorted first, systemd-boot would boot it without its store.
func TestFromPartsWritesAnotherImageOverAnUninstalledTarget(t *testing.T) {
	other := newPartsImage(t, "b")
	for _, imageID := range []string{"chalkos", "acme"} {
		img := newPartsImageOf(t, "a", 300, imageID)
		for name, setup := range map[string]func(l *partsLab){
			"refused by the image": func(l *partsLab) {
				req := l.request(img)
				req.Check = func(context.Context, Store, string) (Checked, error) {
					return Checked{}, errors.New("the config is refused")
				}
				if err := l.i.FromParts(context.Background(), req); err == nil {
					t.Fatal("the install was not refused")
				}
			},
			"stopped before STATE": func(l *partsLab) { l.stopAt(img, "open STATE") },
		} {
			t.Run(imageID+" "+name, func(t *testing.T) {
				l := newPartsLab(t)
				setup(l)
				if l.file("EFI/Linux/"+esp.EntryName(imageID, 1)) == nil {
					t.Fatalf("the earlier install left no UKI %s", esp.EntryName(imageID, 1))
				}
				l.r.Calls = nil
				if err := l.install(other); err != nil {
					t.Fatal(err)
				}
				if hasPrefix(l.r.Calls, "systemd-repart --dry-run=no --seed=random --definitions="+filepath.Join(l.i.WorkDir, "system")+" --tpm2-pcrs=7 --empty=require") {
					t.Error("the target was laid out anew")
				}
				l.checkInstalled(other)
			})
		}
	}
}

// TestFromPartsRefusesAnotherStorageSection checks that the config is refused if the storage
// section from the image's checker differs from the one used to lay out the target. STATE must have
// none of the node's data at that point.
func TestFromPartsRefusesAnotherStorageSection(t *testing.T) {
	img := newPartsImage(t, "a")
	l := newPartsLab(t)
	req := l.request(img)
	other := testSection(storage.EncryptionTPM2, storage.FallbackNone, labDev)
	other.Volumes["data"] = storage.Volume{Disk: storage.SystemDisk, Label: "data", Format: "ext4"}
	text, err := json.Marshal(map[string]any{"hostname": "n1", "storage": other})
	if err != nil {
		t.Fatal(err)
	}
	req.Check = func(context.Context, Store, string) (Checked, error) {
		return Checked{Config: slot.Stored{Identity: text}}, nil
	}
	err = l.i.FromParts(context.Background(), req)
	if err == nil || !strings.Contains(err.Error(), "they differ in the encryption policy, disk system, volume data, volume var; the target disk boots nothing") {
		t.Fatalf("install = %v, want the storage refused", err)
	}
	if l.bootable() || l.installed() {
		t.Error("the refused target boots or is installed")
	}
	if _, err := os.Stat(filepath.Join(l.state(), "config")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("STATE holds config after the refusal: %v", err)
	}
}

// TestFromPartsRefusesACheckerWithoutAnIdentity checks that the config is refused if the image's
// checker returns no identity or an invalid one. The error must say that the target boots nothing.
func TestFromPartsRefusesACheckerWithoutAnIdentity(t *testing.T) {
	img := newPartsImage(t, "a")
	for name, tc := range map[string]struct {
		identity []byte
		want     string
	}{
		"none":        {nil, "the image's checker gave no identity"},
		"not as JSON": {[]byte("hostname"), "parse the identity the image's checker gave: "},
	} {
		t.Run(name, func(t *testing.T) {
			l := newPartsLab(t)
			req := l.request(img)
			req.Check = func(context.Context, Store, string) (Checked, error) {
				return Checked{Config: slot.Stored{Identity: tc.identity}}, nil
			}
			if err := l.i.FromParts(context.Background(), req); err == nil || !strings.Contains(err.Error(), tc.want) || !strings.HasSuffix(err.Error(), "; the target disk boots nothing, and an install of the image continues on it") {
				t.Fatalf("install = %v, want %q", err, tc.want)
			}
			if l.bootable() || l.installed() {
				t.Error("the refused target boots or is installed")
			}
		})
	}
}

// A section without volumes equals one with an empty list of volumes.
func TestSectionDifferenceTakesMissingForEmpty(t *testing.T) {
	a := testSection(storage.EncryptionNone, storage.FallbackNone, labDev)
	b := testSection(storage.EncryptionNone, storage.FallbackNone, labDev)
	a.Volumes, b.Volumes = nil, map[string]storage.Volume{}
	if diff := sectionDifference(a, b); len(diff) != 0 {
		t.Errorf("difference = %q, want none", diff)
	}
}
