package upgrade

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/chalkos-dev/chalkos/pkg/esp"
	"github.com/chalkos-dev/chalkos/pkg/storage/gpt"
	"github.com/chalkos-dev/chalkos/pkg/storage/hostops"
	"github.com/chalkos-dev/chalkos/pkg/storage/hostops/hostopstest"
	"github.com/chalkos-dev/chalkos/pkg/storeslot"
	"github.com/chalkos-dev/chalkos/pkg/tool/tooltest"
)

// writeStore creates the content of an image's store under root. It contains the system x, whose
// etc links into the store with an absolute and a relative link, like NixOS's etc.
func writeStore(t *testing.T, root string) {
	t.Helper()
	store := filepath.Join(root, "nix", "store")
	for _, dir := range []string{"x/etc/chalkos", "y-schemas", "z-image"} {
		if err := os.MkdirAll(filepath.Join(store, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	files := map[string]string{"y-schemas/a.json": "{}", "z-image/image.json": "facts"}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(store, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for link, target := range map[string]string{
		"x/etc/chalkos/schemas": "/nix/store/y-schemas",
		"x/etc/chalkos/image":   "../../../z-image",
	} {
		if err := os.Symlink(target, filepath.Join(store, link)); err != nil {
			t.Fatal(err)
		}
	}
}

// TestStoreFollowsTheImagesLinks checks that a path of the image resolves within the mounted store.
// Absolute links refer to the image's paths, never to the running system's.
func TestStoreFollowsTheImagesLinks(t *testing.T) {
	root := t.TempDir()
	writeStore(t, root)
	s := Store{root: root, Toplevel: "/nix/store/x"}
	dir, err := s.Resolve(s.Toplevel + "/etc/chalkos/schemas")
	if err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 || entries[0].Name() != "a.json" {
		t.Errorf("schemas = %v, %v", entries, err)
	}
	if data, err := s.ReadFile(s.Toplevel + "/etc/chalkos/image/image.json"); err != nil || string(data) != "facts" {
		t.Errorf("image.json = %q, %v", data, err)
	}
	if _, err := s.ReadFile("/etc/os-release"); err == nil {
		t.Error("read a file outside the image's store")
	}
	if err := os.Symlink("loop", filepath.Join(root, "nix", "store", "loop")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ReadFile("/nix/store/loop"); err == nil || !strings.Contains(err.Error(), "too many symbolic links") {
		t.Errorf("a link to itself: %v", err)
	}
}

// fakeStore makes the node open and mount the store on a fake host when an upgrade checks it. Each
// mount creates the store's content again with writeStore. The returned runner records the commands
// the host ran.
func (l *lab) fakeStore() (*hostopstest.Fake, *tooltest.Runner) {
	r := &tooltest.Runner{}
	f := hostopstest.New(r)
	f.OnMount = func(_, dir, _ string) error {
		if err := os.RemoveAll(dir); err != nil {
			return err
		}
		writeStore(l.t, dir)
		return nil
	}
	l.node.Ops = f
	return f, r
}

// failMounts makes every mount on the fake host fail.
func failMounts(r *tooltest.Runner) {
	r.Rules = []tooltest.Rule{{Prefix: "mount ", Err: errors.New("wrong fs type")}}
}

// TestTheImageIsCheckedBeforeItBoots checks that the caller can check the written store before the
// image becomes the next boot. The store is opened through dm-verity with the image's root hash. If
// the image is refused, the running image stays the next boot and nothing of the image is left on
// the ESP. If it is accepted, it is activated. The store is closed in both cases.
func TestTheImageIsCheckedBeforeItBoots(t *testing.T) {
	old, img := newImage(t, "a", 3), newImage(t, "b", 2)
	l := newLab(t, old)
	mount := filepath.Join(t.TempDir(), "store")
	_, r := l.fakeStore()
	l.node.StoreMount = mount
	var toplevel string
	l.node.CheckStore = func(_ context.Context, s Store) error {
		toplevel = s.Toplevel
		if _, err := s.Resolve(s.Toplevel + "/../x/etc/chalkos/schemas"); err != nil {
			return err
		}
		return &CheckError{Err: errors.New("the config does not suit the image")}
	}
	_, err := l.install(img)
	if err == nil || !strings.Contains(err.Error(), "does not suit") {
		t.Fatalf("install = %v, want the check's refusal", err)
	}
	// The image was newly written, so this is not a StagedRetiredError.
	if _, ok := errors.AsType[*StagedRetiredError](err); ok {
		t.Errorf("install = %v, a StagedRetiredError", err)
	}
	if _, ok := errors.AsType[*CheckError](err); !ok {
		t.Errorf("install = %v, want a CheckError", err)
	}
	if toplevel != "/nix/store/x" {
		t.Errorf("toplevel = %q, want the UKI's init= directory", toplevel)
	}
	parts := l.table()
	open := "veritysetup open " + parts[5].Node + " " + StoreMapping + " " + parts[4].Node + " " + hex.EncodeToString(img.Root)
	if !slices.Contains(r.Calls, open) || !slices.Contains(r.Calls, "mount -t erofs -o ro,nosuid,nodev /dev/mapper/"+StoreMapping+" "+mount) ||
		r.Calls[len(r.Calls)-1] != "veritysetup close "+StoreMapping {
		t.Errorf("ran %q", r.Calls)
	}
	if e, name := l.boot(); name != old.Name {
		t.Errorf("after a refusal the disk boots %s from %s", name, e.File)
	}
	if temp := l.tempUKIs(); len(temp) != 0 || parts[5].Name != "_empty" {
		t.Errorf("after a refusal the ESP holds %v and the slot is labelled %q", temp, parts[5].Name)
	}

	if err := os.RemoveAll(mount); err != nil {
		t.Fatal(err)
	}
	l.node.CheckStore = func(context.Context, Store) error { return nil }
	if _, err := l.install(img); err != nil {
		t.Fatal(err)
	}
	l.boots(img, 2)
}

// TestALeftOpenStoreIsClosedFirst checks that an upgrade closes a store that an earlier check left
// open, for example because chalkd was stopped. Such a store keeps the slot's partitions busy. The
// upgrade closes it before it writes the slot, and stops there if the store is still busy.
func TestALeftOpenStoreIsClosedFirst(t *testing.T) {
	old, img := newImage(t, "a", 3), newImage(t, "b", 2)
	l := newLab(t, old)
	f, r := l.fakeStore()
	l.node.StoreMount = filepath.Join(t.TempDir(), "store")
	f.SetMapped(StoreMapping, l.disk+"5")
	f.SetMounted(hostops.Mapper(StoreMapping), l.node.StoreMount)
	l.node.CheckStore = func(context.Context, Store) error { return nil }
	partitions := l.node.OpenPartition
	l.node.OpenPartition = func(p gpt.Partition, write bool) (storeslot.PartitionFile, error) {
		if write && f.Mapped(StoreMapping) {
			return nil, errors.New("device or resource busy")
		}
		return partitions(p, write)
	}
	// If the store is still busy, the upgrade stops before it writes the slot.
	r.Rules = []tooltest.Rule{{Prefix: "umount", Err: errors.New("target is busy"), Times: 1}}
	if _, err := l.install(img); err == nil || !strings.Contains(err.Error(), "unmount the checked store: target is busy") {
		t.Fatalf("install = %v, want the unmount's error", err)
	}
	if e, name := l.boot(); name != old.Name {
		t.Errorf("the disk boots %s from %s", name, e.File)
	}
	r.ResetCalls()
	if _, err := l.install(img); err != nil {
		t.Fatal(err)
	}
	l.boots(img, 2)
	if len(r.Calls) < 2 || r.Calls[0] != "umount "+l.node.StoreMount || r.Calls[1] != "veritysetup close "+StoreMapping {
		t.Errorf("ran %q, want the store closed first", r.Calls)
	}
}

// TestAStoreThatDoesNotMountIsClosed checks that the dm-verity device is closed if the opened store
// cannot be mounted, and that nothing is unmounted.
func TestAStoreThatDoesNotMountIsClosed(t *testing.T) {
	old, img := newImage(t, "a", 3), newImage(t, "b", 2)
	l := newLab(t, old)
	_, r := l.fakeStore()
	failMounts(r)
	l.node.StoreMount = filepath.Join(t.TempDir(), "store")
	l.node.CheckStore = func(context.Context, Store) error { t.Error("checked a store that did not mount"); return nil }
	if _, err := l.install(img); err == nil || !strings.Contains(err.Error(), "mount the written store") {
		t.Fatalf("install = %v", err)
	}
	i := slices.IndexFunc(r.Calls, func(c string) bool { return strings.HasPrefix(c, "mount ") })
	if i < 0 || !slices.Equal(r.Calls[i+1:], []string{"veritysetup close " + StoreMapping}) {
		t.Errorf("ran %q, want the device closed and nothing unmounted after the mount", r.Calls)
	}
	if e, name := l.boot(); name != old.Name {
		t.Errorf("the disk boots %s from %s", name, e.File)
	}
}

// TestAStagedStoreThatDoesNotMountIsNoRefusal checks the staged image again when its store cannot
// be mounted. The image is retired as after a refusal, but the error contains no CheckError. The
// check never ran, so the image's config was not refused.
func TestAStagedStoreThatDoesNotMountIsNoRefusal(t *testing.T) {
	old, img := newImage(t, "a", 3), newImage(t, "b", 2)
	l := newLab(t, old)
	_, r := l.fakeStore()
	l.node.StoreMount = filepath.Join(t.TempDir(), "store")
	checks := 0
	l.node.CheckStore = func(context.Context, Store) error { checks++; return nil }
	if _, err := l.install(img); err != nil {
		t.Fatal(err)
	}
	failMounts(r)
	_, err := l.install(img)
	var retired *StagedRetiredError
	var check *CheckError
	if !errors.As(err, &retired) || errors.As(err, &check) || !strings.Contains(err.Error(), "mount the written store") || checks != 1 {
		t.Fatalf("install = %v after %d checks, want a StagedRetiredError of the mount without a CheckError", err, checks)
	}
	if e, name := l.boot(); name != old.Name {
		t.Errorf("the disk boots %s from %s", name, e.File)
	}
}

// TestARecheckThatDidNotRunKeepsTheImage checks two cases in which the image stays staged and boots
// next:
//
//   - The client goes away during a recheck. The check still runs to its end, because the client
//     cannot cancel its context.
//   - The check fails to run, for example because the image's checker does not finish. This is not
//     a refusal.
func TestARecheckThatDidNotRunKeepsTheImage(t *testing.T) {
	old, img := newImage(t, "a", 3), newImage(t, "b", 2)
	l := newLab(t, old)
	l.fakeStore()
	l.node.StoreMount = filepath.Join(t.TempDir(), "store")
	var failure error
	l.node.CheckStore = func(context.Context, Store) error { return failure }
	res, err := l.install(img)
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	l.node.CheckStore = func(ctx context.Context, _ Store) error {
		cancel()
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("the image's checker did not finish: %w", err)
		}
		return nil
	}
	if again, err := l.node.Upgrade(ctx, img.header, img.Stream()); err != nil || !again.AlreadyStaged {
		t.Fatalf("install again, canceled during the check = %+v, %v; want it staged and checked", again, err)
	}
	l.boots(img, 2)

	failure = errors.New("the image's checker did not finish: context deadline exceeded")
	l.node.CheckStore = func(context.Context, Store) error { return failure }
	var retired *StagedRetiredError
	if _, err := l.install(img); !errors.Is(err, failure) || errors.As(err, &retired) {
		t.Fatalf("install = %v, want the check's failure without a StagedRetiredError", err)
	}
	l.boots(img, 2)
	if l.file(res.Entry) == nil {
		t.Errorf("%s is gone after a check that did not run", res.Entry)
	}
}

func TestToplevel(t *testing.T) {
	for cmdline, want := range map[string]string{
		"init=/nix/store/x/init usrhash=ab":                   "/nix/store/x",
		"init=/nix/store/a/init quiet init=/nix/store/b/init": "/nix/store/b",
		"init=/nix/store/a/init -- init=/nix/store/b/init":    "/nix/store/a",
		"quiet usrhash=ab":          "",
		"init=init":                 "",
		"init=":                     "",
		"-- init=/nix/store/b/init": "",
	} {
		got, err := toplevel(cmdline)
		if got != want || (want == "") != (err != nil) {
			t.Errorf("toplevel(%q) = %q, %v; want %q", cmdline, got, err, want)
		}
	}
}

// TestAStagedImageIsCheckedAgain installs the image that already boots next. It is checked again,
// because the config may have changed. If it is accepted, nothing changes. If it is refused, the
// slot and the entry are retired and the running image boots next.
func TestAStagedImageIsCheckedAgain(t *testing.T) {
	old, img := newImage(t, "a", 3), newImage(t, "b", 2)
	l := newLab(t, old)
	_, r := l.fakeStore()
	l.node.StoreMount = filepath.Join(t.TempDir(), "store")
	checks := 0
	var refusal error
	l.node.CheckStore = func(_ context.Context, s Store) error {
		checks++
		if s.Toplevel != "/nix/store/x" {
			t.Errorf("toplevel = %q, want the staged UKI's init= directory", s.Toplevel)
		}
		return refusal
	}
	if _, err := l.install(img); err != nil {
		t.Fatal(err)
	}
	l.writes = map[int]int{}
	res, err := l.install(img)
	if err != nil || !res.AlreadyStaged || checks != 2 || len(l.writes) != 0 {
		t.Fatalf("install again = %+v, %v after %d checks, writes %v; want it staged and checked again", res, err, checks, l.writes)
	}
	l.boots(img, 2)

	refusal = &CheckError{Err: errors.New("the config does not suit the image")}
	// If the image is refused but cannot be retired, the error says that it still boots next.
	l.node.Change = func(what string) error {
		if strings.HasPrefix(what, "remove ") {
			return errCrash
		}
		return nil
	}
	var retired *StagedRetiredError
	if _, err := l.install(img); !errors.Is(err, refusal) || !errors.Is(err, errCrash) || !strings.Contains(err.Error(), "which still boots next") || errors.As(err, &retired) {
		t.Fatalf("install = %v, want the refusal and the failed retirement", err)
	}
	l.boots(img, 2)
	l.node.Change = nil

	var check *CheckError
	if _, err := l.install(img); !errors.Is(err, refusal) || !errors.As(err, &retired) || !errors.As(retired.Err, &check) {
		t.Fatalf("install = %v, want the check's refusal, which retired the staged image", err)
	}
	if e, name := l.boot(); name != old.Name || l.file(res.Entry) != nil {
		t.Errorf("after a refusal the disk boots %s from %s, and %s stayed: %v", name, e.File, res.Entry, l.file(res.Entry) != nil)
	}
	if parts := l.table(); parts[5].Name != "_empty" {
		t.Errorf("after a refusal the slot is labelled %q", parts[5].Name)
	}
	if r.Calls[len(r.Calls)-1] != "veritysetup close "+StoreMapping {
		t.Errorf("ran %q, want the store closed", r.Calls)
	}
}

// TestReadImage reads the store of an image in the inactive slot, like a check of a staged config
// after the upgrade does. The store is opened through dm-verity, with the system from the image's
// UKI, and closed again afterwards. The running image and an image that is not in the slot are
// refused.
func TestReadImage(t *testing.T) {
	old, img := newImage(t, "a", 3), newImage(t, "b", 2)
	l := newLab(t, old)
	_, r := l.fakeStore()
	l.node.StoreMount = filepath.Join(t.TempDir(), "store")
	l.node.CheckStore = func(context.Context, Store) error { return nil }
	if _, err := l.node.Install(context.Background(), img.header, img.Stream()); err != nil {
		t.Fatal(err)
	}
	// The image is read through its staged UKI while it is staged, and again once it is active.
	for _, state := range []string{"staged", "active"} {
		if state == "active" {
			if _, err := l.node.Activate(context.Background(), img.Root); err != nil {
				t.Fatal(err)
			}
		}
		r.ResetCalls()
		var toplevel string
		if err := l.node.ReadImage(context.Background(), img.Root, func(s Store) error {
			toplevel = s.Toplevel
			_, err := s.Resolve(s.Toplevel + "/../x/etc/chalkos/schemas")
			return err
		}); err != nil {
			t.Fatalf("%s: %v", state, err)
		}
		parts := l.table()
		open := "veritysetup open " + parts[5].Node + " " + StoreMapping + " " + parts[4].Node + " " + hex.EncodeToString(img.Root)
		if toplevel != "/nix/store/x" || !slices.Contains(r.Calls, open) || r.Calls[len(r.Calls)-1] != "veritysetup close "+StoreMapping {
			t.Errorf("%s: toplevel %q, ran %q", state, toplevel, r.Calls)
		}
	}
	for name, root := range map[string][]byte{"the running image": old.Root, "another image": bytes.Repeat([]byte{0xee}, 32)} {
		err := l.node.ReadImage(context.Background(), root, func(Store) error { t.Errorf("%s: read", name); return nil })
		if err == nil {
			t.Errorf("%s: read without an error", name)
		}
	}
}

// TestOnlyARecheckRetiresTheStagedImage installs the staged image again in two cases that must not
// return a StagedRetiredError: the install fails before the recheck, or the slot no longer has the
// image, so it is written again. In the second case the image may be gone afterwards. The caller
// must only report that the staged image was retired with its refused config if the recheck retired
// it.
func TestOnlyARecheckRetiresTheStagedImage(t *testing.T) {
	old, img := newImage(t, "a", 3), newImage(t, "b", 2)
	l := newLab(t, old)
	l.fakeStore()
	l.node.StoreMount = filepath.Join(t.TempDir(), "store")
	var refusal error
	l.node.CheckStore = func(context.Context, Store) error { return refusal }
	if _, err := l.install(img); err != nil {
		t.Fatal(err)
	}
	refusal = &CheckError{Err: errors.New("the config does not suit the image")}
	var retired *StagedRetiredError

	other := img
	other.header.Architecture = "arm64"
	if _, err := l.node.Install(context.Background(), other.header, other.Stream()); err == nil || errors.As(err, &retired) {
		t.Errorf("install for another architecture = %v, want a refusal that retired nothing", err)
	}
	l.boots(img, 2)

	// Another program changed the slot's UUIDs, so the image is written again and then checked.
	l.setUUID(5, gpt.NewUUID())
	if _, err := l.install(img); !errors.Is(err, refusal) || errors.As(err, &retired) {
		t.Errorf("install into a changed slot = %v, want the check's refusal without a StagedRetiredError", err)
	}
}

// TestARecheckRetiresAStagedImage installs an image again that is staged but not activated. It is
// checked again and stays staged if the check passes. A refusal retires it together with its staged
// UKI, and the disk boots the running image.
func TestARecheckRetiresAStagedImage(t *testing.T) {
	old, img := newImage(t, "a", 3), newImage(t, "b", 2)
	l := newLab(t, old)
	l.fakeStore()
	l.node.StoreMount = filepath.Join(t.TempDir(), "store")
	var refusal error
	checks := 0
	l.node.CheckStore = func(context.Context, Store) error { checks++; return refusal }
	stage := func() (Result, error) { return l.node.Install(context.Background(), img.header, img.Stream()) }
	if _, err := stage(); err != nil {
		t.Fatal(err)
	}
	if res, err := stage(); err != nil || !res.AlreadyStaged || res.Active || checks != 2 {
		t.Fatalf("stage again = %+v, %v after %d checks; want it staged and checked again", res, err, checks)
	}
	refusal = &CheckError{Err: errors.New("the config does not suit the image")}
	var retired *StagedRetiredError
	if _, err := stage(); !errors.Is(err, refusal) || !errors.As(err, &retired) {
		t.Fatalf("stage = %v, want the check's refusal, which retired the staged image", err)
	}
	if files, err := esp.StagedFiles(l.esp); err != nil || len(files) != 0 {
		t.Errorf("staged UKIs after the refusal = %q, %v; want none", files, err)
	}
	if e, name := l.boot(); name != old.Name {
		t.Errorf("after a refusal the disk boots %s from %s", name, e.File)
	}
	if parts := l.table(); parts[5].Name != "_empty" {
		t.Errorf("after a refusal the slot is labelled %q", parts[5].Name)
	}
}
