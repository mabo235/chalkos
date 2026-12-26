package chalkd

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect/v2"

	nodev1 "github.com/chalkos-dev/chalkos/pkg/api/node/v1"
	"github.com/chalkos-dev/chalkos/pkg/chalkd/rpc"
	"github.com/chalkos-dev/chalkos/pkg/config"
	"github.com/chalkos-dev/chalkos/pkg/config/slot"
	"github.com/chalkos-dev/chalkos/pkg/identity"
	"github.com/chalkos-dev/chalkos/pkg/pki"
	"github.com/chalkos-dev/chalkos/pkg/storage"
	"github.com/chalkos-dev/chalkos/pkg/testwait"
	"github.com/chalkos-dev/chalkos/pkg/tool/tooltest"
	"github.com/chalkos-dev/chalkos/pkg/upgrade"
)

// The images on stagedServer's ESP, with the root hashes writeESP uses. The node runs the first,
// booted from chalkos_2.efi. The second is staged as chalkos_3+3.efi and boots next.
var (
	runningImage = bytes.Repeat([]byte{'2'}, 32)
	stagedImage  = bytes.Repeat([]byte{'3'}, 32)
)

// stagedServer returns a configServer after an upgrade without a reboot. The slots of the running
// and the staged image both have baseConfig. ReadImage mounts a store for the staged image that has
// the given schemas.
func stagedServer(t *testing.T, schemas map[string][]byte) (*Server, *tooltest.Runner) {
	t.Helper()
	return stagedServerOf(t, schemas, "chalkos_2.efi", "chalkos_3+3.efi")
}

// stagedServerOf is stagedServer with other UKI names. staged is the staged image's UKI: an entry's
// name if the image is active, or .staged-chalkos_3.efi if it is only staged. booted is the running
// image's entry that the node booted from.
func stagedServerOf(t *testing.T, schemas map[string][]byte, booted, staged string) (*Server, *tooltest.Runner) {
	t.Helper()
	s, r := configServer(t)
	_, held, _, err := s.runningSlot()
	if err != nil {
		t.Fatal(err)
	}
	// The boot loader identifies the entry by its ID, which is the name without the tries.
	id, _, _ := strings.Cut(booted, "+")
	writeESP(t, s.Paths.ESP, s.Paths.EFIVars, s.Paths.Cmdline, strings.TrimSuffix(id, ".efi")+".efi", booted, staged)
	for _, h := range [][]byte{runningImage, stagedImage} {
		if err := slot.Write(slot.Dir(s.Loader.Slots, h), held); err != nil {
			t.Fatal(err)
		}
	}
	if err := slot.Retire(s.Loader.Slots, [][]byte{runningImage, stagedImage}); err != nil {
		t.Fatal(err)
	}
	img := imageWith(t, s, schemas, "")
	fakeImageSlots(t, s).read = func(_ context.Context, rootHash []byte, read func(imageStore, string) error) error {
		if !bytes.Equal(rootHash, stagedImage) {
			return errors.New("the inactive slot does not hold the image")
		}
		return read(img, "/nix/store/x")
	}
	return s, r
}

func slotVersion(t *testing.T, s *Server, rootHash []byte) string {
	t.Helper()
	v, err := slot.Version(slot.Dir(s.Loader.Slots, rootHash))
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func sendStaged(s *Server, text string) error {
	_, err := s.ApplyConfig(context.Background(), &nodev1.ApplyConfigRequest{Config: text, Staged: true})
	return err
}

// TestApplyConfigStaged checks that staged config is checked by the staged image and written only
// to that image's slot. The running slot does not change and nothing restarts.
//
// An image that is staged but not active is treated like one that boots next, also by GetConfig and
// Status, and the boot status reports which of the two it is. Neither is the known-good image, even
// if the running image's boot was not found healthy, because a staged UKI has no tries.
func TestApplyConfigStaged(t *testing.T) {
	for _, tc := range []struct {
		booted, staged string
		state          nodev1.SlotState
	}{
		{"chalkos_2.efi", "chalkos_3+3.efi", nodev1.SlotState_SLOT_STATE_ACTIVE},
		{"chalkos_2.efi", ".staged-chalkos_3.efi", nodev1.SlotState_SLOT_STATE_STAGED},
		{"chalkos_2+2-1.efi", ".staged-chalkos_3.efi", nodev1.SlotState_SLOT_STATE_STAGED},
	} {
		t.Run(tc.booted+" "+tc.staged, func(t *testing.T) {
			s, r := stagedServerOf(t, fixtureSchemas(t), tc.booted, tc.staged)
			next := strings.Replace(baseConfig, "name: first", "name: second", 1)
			if err := sendStaged(s, next); err != nil {
				t.Fatal(err)
			}
			if v := slotVersion(t, s, stagedImage); v != hashOf(t, next) {
				t.Errorf("staged version = %q, want the delivered config's", v)
			}
			if v := slotVersion(t, s, runningImage); v != hashOf(t, baseConfig) {
				t.Errorf("running version = %q, want it unchanged", v)
			}
			if len(r.Calls) != 0 {
				t.Errorf("ran %v", r.Calls)
			}
			got := status(t, s)
			if got.StagedConfigVersion != hashOf(t, next) || got.ConfigVersion != hashOf(t, baseConfig) {
				t.Errorf("status names the versions %q and staged %q", got.ConfigVersion, got.StagedConfigVersion)
			}
			if !bytes.Equal(got.Boot.GetStaged().GetRootHash(), stagedImage) || got.Boot.GetStagedState() != tc.state || got.Boot.GetStagedKnownGood() {
				t.Errorf("status names the staged image %x, %v, known-good %v", got.Boot.GetStaged().GetRootHash(), got.Boot.GetStagedState(), got.Boot.GetStagedKnownGood())
			}
			resp, err := s.GetConfig(context.Background(), &nodev1.GetConfigRequest{Staged: true})
			if err != nil || resp.Version != hashOf(t, next) {
				t.Errorf("GetConfig of the staged image = %v, %v", resp, err)
			}
		})
	}
}

// TestRecordImagesKeepsTheStagedSlot checks that recordImages removes the config slots of images
// that no UKI boots. It keeps the slot of an image that is staged but not active, because the image
// boots with that slot once activated.
func TestRecordImagesKeepsTheStagedSlot(t *testing.T) {
	s, _ := stagedServerOf(t, fixtureSchemas(t), "chalkos_2.efi", ".staged-chalkos_3.efi")
	s.recordImages(nil)
	if !s.keepsSlot(stagedImage) || !s.keepsSlot(runningImage) {
		t.Errorf("the slots kept: staged %v, running %v", s.keepsSlot(stagedImage), s.keepsSlot(runningImage))
	}
	if err := os.Remove(filepath.Join(s.Paths.ESP, "EFI", "Linux", ".staged-chalkos_3.efi")); err != nil {
		t.Fatal(err)
	}
	s.recordImages(nil)
	if s.keepsSlot(stagedImage) {
		t.Error("the slot of an image no UKI boots stayed")
	}
}

// TestApplyConfigStagedRefuses checks which staged configs are refused: one the staged image does
// not accept, one that changes the machine's storage destructively, and one sent with node state.
// The staged slot does not change.
func TestApplyConfigStagedRefuses(t *testing.T) {
	withoutDemo := fixtureSchemas(t)
	delete(withoutDemo, "demo.example.org_v1alpha1_Demo.json")
	for name, tc := range map[string]struct {
		schemas map[string][]byte
		req     *nodev1.ApplyConfigRequest
		code    connect.Code
		want    string
	}{
		"an unknown kind":       {withoutDemo, &nodev1.ApplyConfigRequest{Config: baseConfig, Staged: true}, connect.CodeInvalidArgument, `does not accept kind "Demo"`},
		"a VAR of another size": {fixtureSchemas(t), &nodev1.ApplyConfigRequest{Config: strings.Replace(baseConfig, "{disk: {path: /dev/vda}}", "{disk: {path: /dev/vda}, var: {size: 1G}}", 1), Staged: true}, connect.CodeFailedPrecondition, "only a reinstall of"},
		"no config":             {fixtureSchemas(t), &nodev1.ApplyConfigRequest{Staged: true}, connect.CodeInvalidArgument, "delivers config alone"},
		"a share":               {fixtureSchemas(t), &nodev1.ApplyConfigRequest{Config: baseConfig, Staged: true, Materials: &nodev1.Materials{}}, connect.CodeInvalidArgument, "delivers config alone"},
	} {
		t.Run(name, func(t *testing.T) {
			s, r := stagedServer(t, tc.schemas)
			_, err := s.ApplyConfig(context.Background(), tc.req)
			if codeOf(err) != tc.code || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v, want %v naming %q", err, tc.code, tc.want)
			}
			if v := slotVersion(t, s, stagedImage); v != hashOf(t, baseConfig) {
				t.Errorf("staged version = %q, want it unchanged", v)
			}
			if len(r.Calls) != 0 {
				t.Errorf("ran %v", r.Calls)
			}
		})
	}
}

// TestApplyConfigStagedAddsAVolume checks that a volume added by staged config is created at once
// with the fallback secret, while the running image runs, and that the response reports it.
func TestApplyConfigStagedAddsAVolume(t *testing.T) {
	s, r := stagedServer(t, fixtureSchemas(t))
	r.Rules = volumeRules(s)
	resp, err := s.ApplyConfig(context.Background(), &nodev1.ApplyConfigRequest{Config: extraConfig("ext4"), Staged: true, FallbackSecret: secret})
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.Changes) != 1 || resp.Changes[0].Volume != "extra" {
		t.Errorf("changes = %v, want the new volume", resp.Changes)
	}
	if !contains(r.Calls, "systemctl start systemd-cryptsetup@extra.service srv-extra.mount") {
		t.Errorf("the volume was not created: %v", r.Calls)
	}
	if v := slotVersion(t, s, stagedImage); v != hashOf(t, extraConfig("ext4")) {
		t.Errorf("staged version = %q, want the delivered config's", v)
	}
	if v := slotVersion(t, s, runningImage); v != hashOf(t, baseConfig) {
		t.Errorf("running version = %q, want it unchanged", v)
	}
}

// TestApplyConfigCoversTheStagedImage checks that config delivered to the running image is also
// written to the staged image's slot, whether that image is active or not. The staged image's
// checker checks it first, and the write happens after the running image applied the config. The
// response has the staged slot's versions.
func TestApplyConfigCoversTheStagedImage(t *testing.T) {
	for _, staged := range []string{"chalkos_3+3.efi", ".staged-chalkos_3.efi"} {
		t.Run(staged, func(t *testing.T) {
			s, r := stagedServerOf(t, fixtureSchemas(t), "chalkos_2.efi", staged)
			next := strings.Replace(baseConfig, "name: first", "name: second", 1)
			resp, err := sendConfig(s, next)
			if err != nil {
				t.Fatal(err)
			}
			for name, image := range map[string][]byte{"running": runningImage, "staged": stagedImage} {
				if v := slotVersion(t, s, image); v != hashOf(t, next) {
					t.Errorf("%s version = %q, want the delivered config's", name, v)
				}
			}
			if got := resp.Staged; got.GetVersion() != hashOf(t, next) || got.GetReplaces() != hashOf(t, baseConfig) {
				t.Errorf("the answer names the staged slot %v", got)
			}
			if !contains(r.Calls, "systemctl try-restart demo.service") {
				t.Errorf("the running image did not apply the config: %v", r.Calls)
			}
		})
	}
}

// TestApplyConfigRefusedByEitherImage checks that config refused by either image changes nothing.
// Both slots stay, no command runs and no effects baseline is left. A refusal by the staged image
// says which image it is.
func TestApplyConfigRefusedByEitherImage(t *testing.T) {
	withoutDemo := fixtureSchemas(t)
	delete(withoutDemo, "demo.example.org_v1alpha1_Demo.json")
	for name, tc := range map[string]struct {
		schemas map[string][]byte
		config  string
		code    connect.Code
		want    string
	}{
		"by the staged image":  {withoutDemo, strings.Replace(baseConfig, "name: first", "name: second", 1), connect.CodeInvalidArgument, `the image 333333333333 staged in the inactive slot: the config does not suit the image: `},
		"by the running image": {fixtureSchemas(t), strings.Replace(baseConfig, "{disk: {path: /dev/vda}}", "{disk: {path: /dev/vda}, var: {size: 1G}}", 1), connect.CodeFailedPrecondition, "only a reinstall of"},
	} {
		t.Run(name, func(t *testing.T) {
			s, r := stagedServer(t, tc.schemas)
			_, err := sendConfig(s, tc.config)
			if codeOf(err) != tc.code || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %v naming %q", err, tc.code, tc.want)
			}
			for name, image := range map[string][]byte{"running": runningImage, "staged": stagedImage} {
				if v := slotVersion(t, s, image); v != hashOf(t, baseConfig) {
					t.Errorf("%s version = %q, want it unchanged", name, v)
				}
			}
			if changed := withoutChecks(r.Calls); len(changed) != 0 {
				t.Errorf("a refused config ran %v", changed)
			}
			if _, err := os.Stat(s.Paths.EffectsBaseline); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("baseline after a refusal: %v", err)
			}
		})
	}
}

// TestStagedRefusalNamesTheFallbackSecret checks that a refusal by the staged image keeps its code
// and says which image refused. If the staged image's storage needs a fallback secret that the
// request lacks, the error also suggests config apply --staged, which sends the secret.
func TestStagedRefusalNamesTheFallbackSecret(t *testing.T) {
	s, _ := stagedServer(t, fixtureSchemas(t))
	refusal := rpc.Reasonf(connect.CodeInvalidArgument, storage.ReasonNoFallbackSecret, "volume extra is encrypted and the node's fallback is recovery-key, but %s", storage.NoFallbackSecret)
	err := s.stagedRefusal(stagedImage, refusal, "")
	want := "the image 333333333333 staged in the inactive slot: volume extra is encrypted and the node's fallback is recovery-key, but no fallback secret was sent; the staged image's storage enrolls the fallback secret on a volume the running image's does not, and chalkctl sends the secret for the running image's storage alone: chalkctl config apply --staged n1 --secrets FILE delivers the config to the staged image with the secret"
	if codeOf(err) != connect.CodeInvalidArgument || !strings.HasSuffix(err.Error(), want) {
		t.Errorf("err = %v, want %q", err, want)
	}
	for name, tc := range map[string]struct {
		err    error
		secret string
	}{
		"with a secret": {refusal, secret},
		"other":         {rpc.Errorf(connect.CodeFailedPrecondition, "the config does not suit the image"), ""},
		// The refusal is recognised by its reason, not by its text.
		"the words alone": {rpc.Errorf(connect.CodeInvalidArgument, "volume extra is encrypted, but %s", storage.NoFallbackSecret), ""},
	} {
		err := s.stagedRefusal(stagedImage, tc.err, tc.secret)
		if codeOf(err) != codeOf(tc.err) || strings.Contains(err.Error(), "--staged") || !strings.Contains(err.Error(), "the image 333333333333 staged in the inactive slot: ") {
			t.Errorf("%s: err = %v", name, err)
		}
	}
}

// TestApplyConfigAddsAVolumeForBothImages checks that a new volume is added to the machine only
// once. The running image adds and records it when it applies the config. The staged image checks
// its config against that storage, so writing its slot adds nothing more.
func TestApplyConfigAddsAVolumeForBothImages(t *testing.T) {
	s, r := stagedServer(t, fixtureSchemas(t))
	r.Rules = volumeRules(s)
	m, err := s.ApplyConfig(context.Background(), &nodev1.ApplyConfigRequest{Config: extraConfig("ext4"), FallbackSecret: secret})
	if err != nil {
		t.Fatal(err)
	}
	if got := m.Changes; len(got) != 1 || got[0].Volume != "extra" {
		t.Errorf("changes = %v, want the new volume once", got)
	}
	for name, image := range map[string][]byte{"running": runningImage, "staged": stagedImage} {
		if v := slotVersion(t, s, image); v != hashOf(t, extraConfig("ext4")) {
			t.Errorf("%s version = %q, want the config with the volume", name, v)
		}
	}
}

// TestApplyConfigNamesAStagedSlotItCouldNotWrite checks a delivery whose write of the staged
// image's slot fails after the running image applied the config. To cause this, the test puts
// something that is not a config link in place of the slot's previous config.
//
// The running image runs the new config and the staged slot keeps its earlier one. The error says
// so and lists the units the running image restarted. Delivering the config again writes the staged
// slot.
func TestApplyConfigNamesAStagedSlotItCouldNotWrite(t *testing.T) {
	s, _ := stagedServer(t, fixtureSchemas(t))
	blocker := slot.Previous(slot.Dir(s.Loader.Slots, stagedImage))
	write(t, blocker, "")
	next := strings.Replace(baseConfig, "name: first", "name: second", 1)
	_, err := sendConfig(s, next)
	want := "the node runs config " + hashOf(t, next) + " (restarted demo.service), but writing the config slot of the image 333333333333 staged in the inactive slot failed, so it keeps config " + hashOf(t, baseConfig) + ": "
	if codeOf(err) != connect.CodeInternal || !strings.Contains(err.Error(), want) || !strings.HasSuffix(err.Error(), "; deliver the config again to write it") {
		t.Fatalf("err = %v, want %q", err, want)
	}
	if v := slotVersion(t, s, runningImage); v != hashOf(t, next) {
		t.Errorf("running version = %q, want the delivered config's", v)
	}
	if v := slotVersion(t, s, stagedImage); v != hashOf(t, baseConfig) {
		t.Errorf("staged version = %q, want it kept", v)
	}
	if err := os.Remove(blocker); err != nil {
		t.Fatal(err)
	}
	if _, err := sendConfig(s, next); err != nil {
		t.Fatal(err)
	}
	if v := slotVersion(t, s, stagedImage); v != hashOf(t, next) {
		t.Errorf("staged version after the second delivery = %q, want the delivered config's", v)
	}
}

// TestStagedSlotOfItsOwnVolumeIsWrittenAfterIt checks the order of writes when the staged image's
// config adds a volume of its own. The volume is made on top of the running image's changes and
// recorded in storage.json before the slot is written.
//
// If the slot cannot be written, the volume stays made and recorded, and the error says so along
// with what the running image's delivery did. A repeated delivery writes the slot and does not make
// the volume again.
func TestStagedSlotOfItsOwnVolumeIsWrittenAfterIt(t *testing.T) {
	s, r := stagedServer(t, fixtureSchemas(t))
	r.Rules = volumeRules(s)
	schemas := s.Loader.Contract.Schemas
	next, err := configure("n1", extraConfig("ext4"), schemas, config.Target{Platform: "metal"})
	if err != nil {
		t.Fatal(err)
	}
	var id identity.Identity
	if err := json.Unmarshal(next.Identity, &id); err != nil {
		t.Fatal(err)
	}
	w := secondWrite{image: stagedImage, held: hashOf(t, baseConfig), slot: slotWrite{next: next, machine: machineChange{section: id.Storage}}}
	blocker := slot.Previous(slot.Dir(s.Loader.Slots, stagedImage))
	write(t, blocker, "")
	resp := &nodev1.ApplyConfigResponse{RestartedUnits: []string{"demo.service"}, Warnings: []string{"careful"}}
	err = w.write(context.Background(), s, "v1", secret, resp)
	want := "the node runs config v1 (volume extra: new volume on new disk extra; restarted demo.service; warning: careful), but writing the config slot of the image 333333333333 staged in the inactive slot failed, so it keeps config " + hashOf(t, baseConfig) + ": "
	if codeOf(err) != connect.CodeInternal || !strings.Contains(err.Error(), want) {
		t.Fatalf("err = %v, want %q", err, want)
	}
	if !contains(r.Calls, "systemctl start systemd-cryptsetup@extra.service srv-extra.mount") {
		t.Errorf("the volume was not created: %v", r.Calls)
	}
	recorded, _, err := s.recorded()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := recorded.Volumes["extra"]; !ok {
		t.Errorf("storage.json records %v, want the new volume", recorded.Volumes)
	}
	if v := slotVersion(t, s, stagedImage); v != hashOf(t, baseConfig) {
		t.Errorf("staged version = %q, want it kept", v)
	}
	if err := os.Remove(blocker); err != nil {
		t.Fatal(err)
	}
	resp = &nodev1.ApplyConfigResponse{}
	if err := w.write(context.Background(), s, "v1", secret, resp); err != nil {
		t.Fatal(err)
	}
	if len(resp.Changes) != 0 || resp.Staged.GetVersion() != next.Version {
		t.Errorf("written again: changes %v, staged %v; want no change and the slot", resp.Changes, resp.Staged)
	}
	if v := slotVersion(t, s, stagedImage); v != next.Version {
		t.Errorf("staged version = %q, want the config with the volume", v)
	}
}

// TestStagedStorageChangeFailingPartWay checks a storage change for the staged image that fails
// after it recorded a volume, here because the volume's units do not start. The delivery's error
// lists the volume and the slot stays as it was. A change that fails before it records anything
// lists no volume.
func TestStagedStorageChangeFailingPartWay(t *testing.T) {
	for name, tc := range map[string]struct {
		fail string
		want string
	}{
		"after the record":  {"systemctl start systemd-cryptsetup@extra.service", "the node runs config v1 (volume extra: new volume on new disk extra), but "},
		"before the record": {"systemd-repart --dry-run=no", "the node runs config v1, but "},
	} {
		t.Run(name, func(t *testing.T) {
			s, r := stagedServer(t, fixtureSchemas(t))
			r.Rules = append([]tooltest.Rule{{Prefix: tc.fail, Err: errors.New("exit status 1")}}, volumeRules(s)...)
			schemas := s.Loader.Contract.Schemas
			next, err := configure("n1", extraConfig("ext4"), schemas, config.Target{Platform: "metal"})
			if err != nil {
				t.Fatal(err)
			}
			var id identity.Identity
			if err := json.Unmarshal(next.Identity, &id); err != nil {
				t.Fatal(err)
			}
			w := secondWrite{image: stagedImage, held: hashOf(t, baseConfig), slot: slotWrite{next: next, machine: machineChange{section: id.Storage}}}
			err = w.write(context.Background(), s, "v1", secret, &nodev1.ApplyConfigResponse{})
			if err == nil || !strings.Contains(err.Error(), tc.want+"writing the config slot of the image 333333333333 staged in the inactive slot failed") {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
			if v := slotVersion(t, s, stagedImage); v != hashOf(t, baseConfig) {
				t.Errorf("staged version = %q, want it kept", v)
			}
		})
	}
}

// TestFailedEffectsWriteTheStagedSlot checks that the staged image's slot is written, or the
// pending config replaced, even if an effect fails after the running image took the config. The
// error says the delivery is applied. The image that boots next then boots with the same config.
func TestFailedEffectsWriteTheStagedSlot(t *testing.T) {
	fail := tooltest.Rule{Prefix: "systemctl try-restart demo.service", Err: errors.New("exit status 1")}
	t.Run("staged image", func(t *testing.T) {
		s, r := stagedServer(t, fixtureSchemas(t))
		r.Rules = append([]tooltest.Rule{fail}, r.Rules...)
		if _, err := sendConfig(s, nextConfig); err == nil || !strings.Contains(err.Error(), "the delivery is applied") {
			t.Fatalf("err = %v, want the failed restart", err)
		}
		for name, image := range map[string][]byte{"running": runningImage, "staged": stagedImage} {
			if v := slotVersion(t, s, image); v != hashOf(t, nextConfig) {
				t.Errorf("%s version = %q, want the delivered config's", name, v)
			}
		}
	})
	t.Run("pending config", func(t *testing.T) {
		s, r := configServer(t)
		sendPending(t, s, baseConfig)
		r.Rules = append([]tooltest.Rule{fail}, r.Rules...)
		if _, err := sendConfig(s, nextConfig); err == nil || !strings.Contains(err.Error(), "the delivery is applied") {
			t.Fatalf("err = %v, want the failed restart", err)
		}
		if v := pendingVersion(t, s); v != hashOf(t, nextConfig) {
			t.Errorf("pending version = %q, want the delivered config's", v)
		}
	})
}

// TestRollbackConfigCoversTheStagedImage checks that a rollback outside a trial also writes its
// config to the staged image's slot, or replaces the pending config, as a delivery does. If the
// staged image refuses that config, its slot stays as it was. The running image is still rolled
// back, with a warning.
func TestRollbackConfigCoversTheStagedImage(t *testing.T) {
	t.Run("staged image", func(t *testing.T) {
		s, _ := stagedServer(t, fixtureSchemas(t))
		if _, err := sendConfig(s, nextConfig); err != nil {
			t.Fatal(err)
		}
		resp, err := sendRollback(s, hashOf(t, baseConfig))
		if err != nil {
			t.Fatal(err)
		}
		for name, image := range map[string][]byte{"running": runningImage, "staged": stagedImage} {
			if v := slotVersion(t, s, image); v != hashOf(t, baseConfig) {
				t.Errorf("%s version = %q, want the config rolled back to", name, v)
			}
		}
		if len(resp.Warnings) != 0 {
			t.Errorf("warnings = %v", resp.Warnings)
		}
	})
	t.Run("pending config", func(t *testing.T) {
		s, _ := configServer(t)
		if _, err := sendConfig(s, nextConfig); err != nil {
			t.Fatal(err)
		}
		sendPending(t, s, nextConfig)
		if _, err := sendRollback(s, hashOf(t, baseConfig)); err != nil {
			t.Fatal(err)
		}
		if v := pendingVersion(t, s); v != hashOf(t, baseConfig) {
			t.Errorf("pending version = %q, want the config rolled back to", v)
		}
	})
	t.Run("refused by the staged image", func(t *testing.T) {
		s, _ := stagedServer(t, fixtureSchemas(t))
		if _, err := sendConfig(s, nextConfig); err != nil {
			t.Fatal(err)
		}
		fakeImageSlots(t, s).read = func(context.Context, []byte, func(imageStore, string) error) error {
			return rpc.Errorf(connect.CodeInvalidArgument, "the config does not suit the image")
		}
		resp, err := sendRollback(s, hashOf(t, baseConfig))
		if err != nil {
			t.Fatal(err)
		}
		if v := slotVersion(t, s, runningImage); v != hashOf(t, baseConfig) {
			t.Errorf("running version = %q, want the config rolled back to", v)
		}
		if v := slotVersion(t, s, stagedImage); v != hashOf(t, nextConfig) {
			t.Errorf("staged version = %q, want it kept", v)
		}
		want := "the image 333333333333 staged in the inactive slot: the config does not suit the image"
		if len(resp.Warnings) != 1 || !strings.Contains(resp.Warnings[0], want) || !strings.Contains(resp.Warnings[0], "not config "+hashOf(t, baseConfig)) {
			t.Errorf("warnings = %v, want the staged image's refusal", resp.Warnings)
		}
	})
}

// TestRollbackConfigWarnsOfASecondWriteThatFails checks a rollback whose write of the staged image's
// slot or of the pending config fails. The running image is rolled back, so the rollback succeeds
// with a warning. A failed one would be tried again, and that would undo it. The next delivery
// writes the rest.
func TestRollbackConfigWarnsOfASecondWriteThatFails(t *testing.T) {
	for name, tc := range map[string]struct {
		server func(t *testing.T) *Server
		// dir is the slot that cannot be written.
		dir  func(s *Server) string
		want string
	}{
		"staged image": {
			func(t *testing.T) *Server { s, _ := stagedServer(t, fixtureSchemas(t)); return s },
			func(s *Server) string { return slot.Dir(s.Loader.Slots, stagedImage) },
			"but writing the config slot of the image 333333333333 staged in the inactive slot failed, so it keeps config ",
		},
		"pending config": {
			func(t *testing.T) *Server { s, _ := configServer(t); sendPending(t, s, nextConfig); return s },
			func(s *Server) string { return slot.Pending(s.Loader.Slots) },
			"but replacing the pending config " + hashOf(t, nextConfig) + " with it failed, so it stays: ",
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := tc.server(t)
			if _, err := sendConfig(s, nextConfig); err != nil {
				t.Fatal(err)
			}
			blocker := slot.Previous(tc.dir(s))
			write(t, blocker, "")
			resp, err := sendRollback(s, hashOf(t, baseConfig))
			if err != nil {
				t.Fatalf("err = %v, want a warning", err)
			}
			if len(resp.Warnings) != 1 || !strings.Contains(resp.Warnings[0], tc.want) || !strings.HasSuffix(resp.Warnings[0], "; the next chalkctl config apply writes its config there too") {
				t.Errorf("warnings = %q, want %q", resp.Warnings, tc.want)
			}
			if _, v, err := s.runningVersion(); err != nil || v != hashOf(t, baseConfig) {
				t.Errorf("running version = %q, %v; want the config rolled back to", v, err)
			}
			if v, err := slot.Version(tc.dir(s)); err != nil || v != hashOf(t, nextConfig) {
				t.Errorf("the other slot's version = %q, %v; want it kept", v, err)
			}
			if err := os.Remove(blocker); err != nil {
				t.Fatal(err)
			}
			if _, err := sendConfig(s, baseConfig); err != nil {
				t.Fatal(err)
			}
			if v, err := slot.Version(tc.dir(s)); err != nil || v != hashOf(t, baseConfig) {
				t.Errorf("the other slot's version after the next delivery = %q, %v; want its config", v, err)
			}
		})
	}
}

// TestRollbackConfigNamesARefusalWhenAnEffectFails checks that the error of a rollback with a
// failed effect includes the staged image's refusal. There is no response in that case to carry the
// warning.
func TestRollbackConfigNamesARefusalWhenAnEffectFails(t *testing.T) {
	s, r := stagedServer(t, fixtureSchemas(t))
	if _, err := sendConfig(s, nextConfig); err != nil {
		t.Fatal(err)
	}
	fakeImageSlots(t, s).read = func(context.Context, []byte, func(imageStore, string) error) error {
		return rpc.Errorf(connect.CodeInvalidArgument, "the config does not suit the image")
	}
	r.Rules = append([]tooltest.Rule{{Prefix: "systemctl try-restart demo.service", Err: errors.New("exit status 1")}}, r.Rules...)
	_, err := sendRollback(s, hashOf(t, baseConfig))
	if err == nil || !strings.Contains(err.Error(), "the delivery is applied") || !strings.Contains(err.Error(), "the image 333333333333 staged in the inactive slot: the config does not suit the image") {
		t.Errorf("err = %v, want the failed restart and the staged image's refusal", err)
	}
	if v := slotVersion(t, s, stagedImage); v != hashOf(t, nextConfig) {
		t.Errorf("staged version = %q, want it kept", v)
	}
}

// TestRollbackConfigNamesAFailedSecondWriteWhenAnEffectFails checks that the error of a rollback with
// a failed effect also has the whole error of a second write that failed.
func TestRollbackConfigNamesAFailedSecondWriteWhenAnEffectFails(t *testing.T) {
	s, r := stagedServer(t, fixtureSchemas(t))
	if _, err := sendConfig(s, nextConfig); err != nil {
		t.Fatal(err)
	}
	write(t, slot.Previous(slot.Dir(s.Loader.Slots, stagedImage)), "")
	r.Rules = append([]tooltest.Rule{{Prefix: "systemctl try-restart demo.service", Err: errors.New("exit status 1")}}, r.Rules...)
	_, err := sendRollback(s, hashOf(t, baseConfig))
	if err == nil || !strings.Contains(err.Error(), "the delivery is applied") ||
		!strings.Contains(err.Error(), "but writing the config slot of the image 333333333333 staged in the inactive slot failed") || !strings.HasSuffix(err.Error(), "; deliver the config again to write it") {
		t.Errorf("err = %v, want the failed restart and the failed write", err)
	}
}

// TestConsoleRollbackKeepsTheStagedSlot checks that a rollback from the console only affects the
// running image. The console has no admin credentials, so it must not change the staged image's
// slot or the pending config, which only an admin's delivery may write.
func TestConsoleRollbackKeepsTheStagedSlot(t *testing.T) {
	t.Run("staged image", func(t *testing.T) {
		s, _ := stagedServer(t, fixtureSchemas(t))
		s.ConsoleActions = true
		if _, err := sendConfig(s, nextConfig); err != nil {
			t.Fatal(err)
		}
		if _, err := serveConsole(t, s).RollbackConfig(context.Background(), &nodev1.RollbackConfigRequest{Version: hashOf(t, baseConfig)}); err != nil {
			t.Fatal(err)
		}
		if v := slotVersion(t, s, runningImage); v != hashOf(t, baseConfig) {
			t.Errorf("running version = %q, want the config rolled back to", v)
		}
		if v := slotVersion(t, s, stagedImage); v != hashOf(t, nextConfig) {
			t.Errorf("staged version = %q, want it kept", v)
		}
	})
	t.Run("pending config", func(t *testing.T) {
		s, _ := configServer(t)
		s.ConsoleActions = true
		if _, err := sendConfig(s, nextConfig); err != nil {
			t.Fatal(err)
		}
		sendPending(t, s, nextConfig)
		if _, err := serveConsole(t, s).RollbackConfig(context.Background(), &nodev1.RollbackConfigRequest{Version: hashOf(t, baseConfig)}); err != nil {
			t.Fatal(err)
		}
		if v := pendingVersion(t, s); v != hashOf(t, nextConfig) {
			t.Errorf("pending version = %q, want it kept", v)
		}
	})
}

// TestDryRunPlansTheStagedSlot checks that a dry run has both images check the config and changes
// nothing. The response has the planned staged slot and the storage its config adds. A refusal by
// the staged image refuses the dry run.
func TestDryRunPlansTheStagedSlot(t *testing.T) {
	s, r := stagedServer(t, fixtureSchemas(t))
	r.Rules = volumeRules(s)
	m, err := s.ApplyConfig(context.Background(), &nodev1.ApplyConfigRequest{Config: extraConfig("ext4"), FallbackSecret: secret, DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	resp := m
	if got := resp.Staged; got.GetVersion() != hashOf(t, extraConfig("ext4")) || got.GetReplaces() != hashOf(t, baseConfig) {
		t.Errorf("the plan names the staged slot %v", got)
	}
	if len(resp.Changes) != 1 || resp.Changes[0].Volume != "extra" {
		t.Errorf("changes = %v, want the running image's new volume alone", resp.Changes)
	}
	if v := slotVersion(t, s, stagedImage); v != hashOf(t, baseConfig) {
		t.Errorf("staged version = %q, want it unchanged", v)
	}
	if changed := withoutChecks(r.Calls); len(changed) != 0 {
		t.Errorf("a dry run ran %v", changed)
	}
	withoutDemo := fixtureSchemas(t)
	delete(withoutDemo, "demo.example.org_v1alpha1_Demo.json")
	s, _ = stagedServer(t, withoutDemo)
	if _, err := dryRun(s, baseConfig); codeOf(err) != connect.CodeInvalidArgument || !strings.Contains(err.Error(), "the image 333333333333 staged in the inactive slot: ") {
		t.Errorf("a dry run the staged image refuses = %v", err)
	}
}

// TestApplyConfigLeavesTheKnownGoodImage checks that a delivery does not change or check the config
// of the known-good image a rollback staged, and warns about it. Status reports the image as
// known-good, so clients do not advise a delivery for it.
func TestApplyConfigLeavesTheKnownGoodImage(t *testing.T) {
	s, _ := knownGoodServer(t)
	if b := status(t, s).Boot; !bytes.Equal(b.GetStaged().GetRootHash(), stagedImage) || !b.GetStagedKnownGood() {
		t.Errorf("status names the staged image %x, known-good %v", b.GetStaged().GetRootHash(), b.GetStagedKnownGood())
	}
	next := strings.Replace(baseConfig, "name: first", "name: second", 1)
	resp, err := sendConfig(s, next)
	if err != nil {
		t.Fatal(err)
	}
	if v := slotVersion(t, s, stagedImage); v != hashOf(t, baseConfig) {
		t.Errorf("known-good version = %q, want it kept", v)
	}
	if resp.Staged != nil || len(resp.Warnings) != 1 || !strings.Contains(resp.Warnings[0], "is the one the node falls back to while the boot of chalkos_2+1-2.efi is not found healthy; its config stays as it last ran") {
		t.Errorf("answer = %v", resp)
	}
}

// TestTrialWritesTheStagedSlotOnceConfirmed checks that the staged image also checks config on
// trial, but its slot is written only when the trial is confirmed, from the copy the trial keeps.
// After a rollback the slot is as it was. The copy is removed in both cases.
func TestTrialWritesTheStagedSlotOnceConfirmed(t *testing.T) {
	copyOf := func(s *Server) string { return slotVersionAt(t, filepath.Join(s.Paths.StateDir, trialStagedSlot)) }
	for _, confirm := range []bool{true, false} {
		t.Run(fmt.Sprintf("confirmed %v", confirm), func(t *testing.T) {
			s, _ := stagedServer(t, fixtureSchemas(t))
			stopTrials(t, s)
			resp, err := sendTrial(s, nextConfig, time.Hour)
			if err != nil {
				t.Fatal(err)
			}
			if got := resp.Staged; got.GetVersion() != hashOf(t, nextConfig) || got.GetReplaces() != hashOf(t, baseConfig) {
				t.Errorf("the answer names the staged slot %v", got)
			}
			if v := slotVersion(t, s, stagedImage); v != hashOf(t, baseConfig) {
				t.Errorf("staged version on trial = %q, want it kept", v)
			}
			if v := copyOf(s); v != hashOf(t, nextConfig) {
				t.Errorf("the trial's copy holds %q", v)
			}
			want := hashOf(t, baseConfig)
			if confirm {
				m, err := s.ConfirmConfig(context.Background(), &nodev1.ConfirmConfigRequest{Version: hashOf(t, nextConfig)})
				if err != nil || len(m.Warnings) != 0 {
					t.Fatalf("confirm = %v, %v", m, err)
				}
				want = hashOf(t, nextConfig)
			} else if _, err := s.RollbackConfig(context.Background(), &nodev1.RollbackConfigRequest{Version: hashOf(t, baseConfig)}); err != nil {
				t.Fatal(err)
			}
			if v := slotVersion(t, s, stagedImage); v != want {
				t.Errorf("staged version = %q, want %q", v, want)
			}
			if v := copyOf(s); v != "" {
				t.Errorf("the trial's copy stayed, holding %q", v)
			}
		})
	}
}

// stagedTrial returns a stagedServer with nextConfig on trial for an hour. The trial keeps the
// staged slot's new config in its copy.
func stagedTrial(t *testing.T) *Server {
	t.Helper()
	s, _ := stagedServer(t, fixtureSchemas(t))
	stopTrials(t, s)
	if _, err := sendTrial(s, nextConfig, time.Hour); err != nil {
		t.Fatal(err)
	}
	return s
}

// trialCopy returns the config version in a trial's copy of the staged image's slot, or "" if there
// is no copy.
func trialCopy(t *testing.T, s *Server) string {
	t.Helper()
	return slotVersionAt(t, filepath.Join(s.Paths.StateDir, trialStagedSlot))
}

// TestConfirmConfigKeepsTheStagedSlotWhileTheTrialStays checks that a confirmation that cannot
// remove the trial's record fails and does not write the staged slot. A later rollback, at the
// deadline or on request, then leaves both slots as they were before the trial.
func TestConfirmConfigKeepsTheStagedSlotWhileTheTrialStays(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes to read-only directories")
	}
	s := stagedTrial(t)
	dir := filepath.Dir(filepath.Join(s.Paths.StateDir, trialFile))
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(dir, 0o755) })
	if err := sendConfirm(s, hashOf(t, nextConfig)); codeOf(err) != connect.CodeInternal || !strings.Contains(err.Error(), "end the trial: ") {
		t.Fatalf("confirm = %v, want the record's removal failed", err)
	}
	if v := slotVersion(t, s, stagedImage); v != hashOf(t, baseConfig) {
		t.Errorf("staged version = %q, want it kept while the trial stays", v)
	}
	if !trialOpenOn(t, s) || trialCopy(t, s) != hashOf(t, nextConfig) {
		t.Errorf("the trial is open %v with the copy %q, want both kept", trialOpenOn(t, s), trialCopy(t, s))
	}
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := sendRollback(s, hashOf(t, baseConfig)); err != nil {
		t.Fatal(err)
	}
	if v := slotVersion(t, s, stagedImage); v != hashOf(t, baseConfig) || trialCopy(t, s) != "" {
		t.Errorf("after the rollback the staged slot holds %q and the copy %q", v, trialCopy(t, s))
	}
}

// TestALeftoverTrialCopyIsNeverWritten checks the state after a crash that removed the trial's
// record but left the copy of the staged slot. Nothing writes that copy. A repeated confirmation
// succeeds and warns that the staged slot was not written. The boot and chalkd's start remove the
// copy, and delivering the config again writes the staged slot.
func TestALeftoverTrialCopyIsNeverWritten(t *testing.T) {
	confirmAgain := func(t *testing.T, s *Server) []string {
		t.Helper()
		m, err := s.ConfirmConfig(context.Background(), &nodev1.ConfirmConfigRequest{Version: hashOf(t, nextConfig)})
		if err != nil {
			t.Fatalf("a confirmation sent again = %v", err)
		}
		return m.Warnings
	}
	for name, remove := range map[string]func(*Server) error{
		"at boot": func(s *Server) error { return RestoreTrialAtBoot(s.Paths.StateDir, s.Loader.Slots) },
		"as chalkd starts": func(s *Server) error {
			s.ResumeTrial(t.Context())
			return nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := stagedTrial(t)
			if err := removeTrialRecord(s.Paths.StateDir); err != nil {
				t.Fatal(err)
			}
			want := "config " + hashOf(t, nextConfig) + " is confirmed, but the confirmation that ended its trial stopped before it wrote the config slot of the image 333333333333 staged in the inactive slot, which keeps config " + hashOf(t, baseConfig) + "; deliver the config again to write it"
			if w := confirmAgain(t, s); len(w) != 1 || w[0] != want {
				t.Errorf("warnings = %q, want %q", w, want)
			}
			if v := slotVersion(t, s, stagedImage); v != hashOf(t, baseConfig) {
				t.Errorf("staged version = %q, want the copy left unwritten", v)
			}
			if err := remove(s); err != nil {
				t.Fatal(err)
			}
			if v := trialCopy(t, s); v != "" {
				t.Errorf("the copy stayed, holding %q", v)
			}
			if v := slotVersion(t, s, stagedImage); v != hashOf(t, baseConfig) {
				t.Errorf("staged version = %q, want the copy left unwritten", v)
			}
			if _, err := sendConfig(s, nextConfig); err != nil {
				t.Fatal(err)
			}
			if v := slotVersion(t, s, stagedImage); v != hashOf(t, nextConfig) {
				t.Errorf("staged version after the delivery = %q, want the config's", v)
			}
			// There is no warning if the slot was written and only the removal of the copy failed.
			held, _, err := slot.Read(slot.Dir(s.Loader.Slots, stagedImage))
			if err != nil {
				t.Fatal(err)
			}
			if err := slot.Write(filepath.Join(s.Paths.StateDir, trialStagedSlot), held); err != nil {
				t.Fatal(err)
			}
			if w := confirmAgain(t, s); len(w) != 0 {
				t.Errorf("warnings of a copy that was written = %q", w)
			}
		})
	}
}

// TestConfirmConfigWarnsOfAHeldBackWriteThatFailed confirms a trial whose staged slot or pending
// config cannot be written. To cause this, the test puts something that is not a config link in
// place of the slot's previous config. The trial ends with a warning, the slot keeps its config and
// the copy is removed.
func TestConfirmConfigWarnsOfAHeldBackWriteThatFailed(t *testing.T) {
	confirm := func(t *testing.T, s *Server) []string {
		t.Helper()
		m, err := s.ConfirmConfig(context.Background(), &nodev1.ConfirmConfigRequest{Version: hashOf(t, nextConfig)})
		if err != nil {
			t.Fatal(err)
		}
		if trialOpenOn(t, s) || trialCopy(t, s) != "" {
			t.Errorf("the trial is open %v with the copy %q, want both gone", trialOpenOn(t, s), trialCopy(t, s))
		}
		return m.Warnings
	}
	t.Run("staged slot", func(t *testing.T) {
		s := stagedTrial(t)
		write(t, slot.Previous(slot.Dir(s.Loader.Slots, stagedImage)), "")
		want := "config " + hashOf(t, nextConfig) + " is confirmed, but writing the config slot of the image 333333333333 staged in the inactive slot failed, so it keeps its earlier config: "
		if w := confirm(t, s); len(w) != 1 || !strings.HasPrefix(w[0], want) || !strings.HasSuffix(w[0], "; deliver the config again to write it") {
			t.Errorf("warnings = %q, want %q", w, want)
		}
		if v := slotVersion(t, s, stagedImage); v != hashOf(t, baseConfig) {
			t.Errorf("staged version = %q, want it kept", v)
		}
	})
	t.Run("pending config", func(t *testing.T) {
		s := trialServer(t)
		p := sendPending(t, s, baseConfig)
		if _, err := sendTrial(s, nextConfig, time.Hour); err != nil {
			t.Fatal(err)
		}
		write(t, slot.Previous(slot.Pending(s.Loader.Slots)), "")
		want := "config " + hashOf(t, nextConfig) + " is confirmed, but replacing the pending config with it failed, so the pending config stays: "
		if w := confirm(t, s); len(w) != 1 || !strings.HasPrefix(w[0], want) {
			t.Errorf("warnings = %q, want %q", w, want)
		}
		if v := pendingVersion(t, s); v != p.Version {
			t.Errorf("pending version = %q, want it kept", v)
		}
	})
}

// TestConfirmConfigDropsTheCopyOfAnImageNoLongerStaged checks that the trial's copy is only written
// to an image that is still staged, not running and not known-good. In each other case the
// confirmation warns, removes the copy and writes no slot:
//
//   - The node booted the staged image and the rollback of the trial failed, so the record refers
//     to the running image.
//   - The staged image's slot was retired.
//   - After a fallback, the staged image is the known-good image, which keeps the config it last
//     ran.
func TestConfirmConfigDropsTheCopyOfAnImageNoLongerStaged(t *testing.T) {
	version := hashOf(t, nextConfig)
	for name, tc := range map[string]struct {
		change func(*Server) error
		// kept says that STATE still has the staged image's slot. It then has the config from
		// before the trial.
		kept bool
		want string
	}{
		"booted": {func(s *Server) error {
			writeESP(t, s.Paths.ESP, s.Paths.EFIVars, s.Paths.Cmdline, "chalkos_3.efi")
			return nil
		}, true, "config " + version + " is confirmed, but the image 333333333333, staged in the inactive slot when the trial began, is the running image now, and its config slot never got the config; deliver the config again to write it"},
		"retired": {func(s *Server) error { return slot.Retire(s.Loader.Slots, [][]byte{runningImage}) }, false,
			"config " + version + " is confirmed, but the image 333333333333 is no longer staged in the inactive slot, so the config it checked for its slot is dropped"},
		"known-good": {func(s *Server) error {
			for _, f := range []string{"chalkos_2.efi", "chalkos_3+3.efi"} {
				if err := os.Remove(filepath.Join(s.Paths.ESP, "EFI", "Linux", f)); err != nil {
					return err
				}
			}
			writeESP(t, s.Paths.ESP, s.Paths.EFIVars, s.Paths.Cmdline, "chalkos_2.efi", "chalkos_2+1-2.efi", "chalkos_3.efi")
			return nil
		}, true, "config " + version + " is confirmed, but the image 333333333333 staged in the inactive slot is the one the node falls back to now while the boot it runs is not found healthy, so its config stays as it last ran and the config it checked for its slot is dropped"},
	} {
		t.Run(name, func(t *testing.T) {
			s := stagedTrial(t)
			if err := tc.change(s); err != nil {
				t.Fatal(err)
			}
			m, err := s.ConfirmConfig(context.Background(), &nodev1.ConfirmConfigRequest{Version: version})
			if err != nil {
				t.Fatal(err)
			}
			if w := m.Warnings; len(w) != 1 || w[0] != tc.want {
				t.Errorf("warnings = %q, want %q", w, tc.want)
			}
			held := ""
			if tc.kept {
				held = hashOf(t, baseConfig)
			}
			if v := slotVersion(t, s, stagedImage); v != held {
				t.Errorf("the slot of the image no longer staged holds %q, want %q", v, held)
			}
			if trialOpenOn(t, s) || trialCopy(t, s) != "" {
				t.Errorf("the trial is open %v with the copy %q, want both gone", trialOpenOn(t, s), trialCopy(t, s))
			}
		})
	}
}

// TestEveryEndOfATrialDropsItsCopy checks that every end of a trial other than a confirmation
// removes the copy of the staged slot and does not write the slot. The ends are a rollback on
// request, a boot, and a deadline that finds the slot running the config from before the trial.
func TestEveryEndOfATrialDropsItsCopy(t *testing.T) {
	for name, end := range map[string]func(*Server) error{
		"rollback": func(s *Server) error {
			_, err := sendRollback(s, hashOf(t, baseConfig))
			return err
		},
		"boot": func(s *Server) error { return RestoreTrialAtBoot(s.Paths.StateDir, s.Loader.Slots) },
		"ended at the deadline": func(s *Server) error {
			r, _, err := readTrial(s.Paths.StateDir)
			if err != nil {
				return err
			}
			if err := slot.RestorePrevious(slotOf(t, s)); err != nil {
				return err
			}
			expire(s, r)
			return nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := stagedTrial(t)
			if err := end(s); err != nil {
				t.Fatal(err)
			}
			if trialOpenOn(t, s) || trialCopy(t, s) != "" {
				t.Errorf("the trial is open %v with the copy %q, want both gone", trialOpenOn(t, s), trialCopy(t, s))
			}
			if v := slotVersion(t, s, stagedImage); v != hashOf(t, baseConfig) {
				t.Errorf("staged version = %q, want it kept", v)
			}
		})
	}
}

// TestTrialDeadlineStartsAfterTheStagedCheck checks that a trial's time starts when its record is
// written. The staged image's check runs before that and can be slow.
func TestTrialDeadlineStartsAfterTheStagedCheck(t *testing.T) {
	testwait.Bubble(t, func(t *testing.T) {
		s, _ := stagedServer(t, fixtureSchemas(t))
		stopTrials(t, s)
		slots := fakeImageSlots(t, s)
		read := slots.read
		var checked time.Time
		slots.read = func(ctx context.Context, rootHash []byte, f func(imageStore, string) error) error {
			err := read(ctx, rootHash, f)
			time.Sleep(10 * time.Millisecond)
			checked = time.Now()
			return err
		}
		if _, err := sendTrial(s, nextConfig, time.Hour); err != nil {
			t.Fatal(err)
		}
		r, open, err := readTrial(s.Paths.StateDir)
		if err != nil || !open {
			t.Fatalf("no trial recorded: %v", err)
		}
		if r.Deadline.Before(checked.Add(time.Hour)) {
			t.Errorf("the deadline %v comes before an hour after the staged check ended, %v", r.Deadline, checked)
		}
	})
}

// TestCheckSecondTrial checks that a trial is refused if the staged image adds storage beyond what
// the running image adds. This can happen because each image translates the config itself. A
// rollback cannot undo such a change.
func TestCheckSecondTrial(t *testing.T) {
	if err := checkSecondTrial(secondWrite{image: stagedImage}); err != nil {
		t.Errorf("a staged slot without storage changes = %v", err)
	}
	w := secondWrite{image: stagedImage, slot: slotWrite{machine: machineChange{changes: []storage.Change{{Volume: "extra", Reason: "new volume"}}}}}
	if err := checkSecondTrial(w); codeOf(err) != connect.CodeFailedPrecondition || !strings.Contains(err.Error(), "for the image 333333333333 staged in the inactive slot, volume extra: new volume, which a rollback cannot undo") {
		t.Errorf("err = %v", err)
	}
}

// slotVersionAt returns the version in the slot dir, or "" if there is none.
func slotVersionAt(t *testing.T, dir string) string {
	t.Helper()
	v, err := slot.Version(dir)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// stopTrials stops the trial deadlines of s when the test ends.
func stopTrials(t *testing.T, s *Server) {
	t.Cleanup(func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.trial.timer != nil {
			s.trial.timer.Stop()
		}
	})
}

// TestApplyConfigWaitsForAnUpgrade checks that config is refused while an upgrade runs, because the
// upgrade also writes config slots.
func TestApplyConfigWaitsForAnUpgrade(t *testing.T) {
	s, _ := configServer(t)
	s.upgrading.Lock()
	defer s.upgrading.Unlock()
	if _, err := sendConfig(s, baseConfig); codeOf(err) != connect.CodeAborted || !strings.Contains(err.Error(), "an upgrade, an image rollback or the rollback at a trial's deadline is running; apply the config once it ended") {
		t.Errorf("err = %v, want aborted", err)
	}
}

// TestGetConfigStaged checks that GetConfig returns the staged slot's documents on request.
func TestGetConfigStaged(t *testing.T) {
	s, _ := stagedServer(t, fixtureSchemas(t))
	next := strings.Replace(baseConfig, "name: first", "name: second", 1)
	if err := sendStaged(s, next); err != nil {
		t.Fatal(err)
	}
	resp, err := s.GetConfig(context.Background(), &nodev1.GetConfigRequest{Staged: true})
	if err != nil || resp.Version != hashOf(t, next) || !strings.Contains(resp.Documents, `"name":"second"`) {
		t.Errorf("staged config = %+v, %v", resp, err)
	}
}

// TestUpgradeOfAStagedImageNamesApplyConfigStaged checks when a failed upgrade suggests config
// apply --staged. It does so if the upgrade sent config for an image that was already staged and
// the recheck refused it. That retires the image, which config apply --staged would have kept.
//
// No other failure suggests it. A failure before the recheck, such as a wrong architecture, retires
// nothing. A recheck that could not mount the store retires the image, but did not refuse its
// config.
func TestUpgradeOfAStagedImageNamesApplyConfigStaged(t *testing.T) {
	c := newCreds(t)
	s, _ := stagedServer(t, fixtureSchemas(t))
	refusal := errors.New("the config does not suit the image")
	installErr := error(refusal)
	fakeImageSlots(t, s).install = func(_ context.Context, _ upgrade.Header, _, _ string, _ bool, r io.Reader) (upgrade.Result, imageConfig, error) {
		io.Copy(io.Discard, r)
		return upgrade.Result{}, imageConfig{}, installErr
	}
	conn := dial(t, serve(t, s, c, c.pool), c.clients[pki.RoleAdmin])
	send := func(rootHash []byte) error {
		stream := openUpgrade(t, conn)
		header := &nodev1.UpgradeHeader{Image: &nodev1.ImageHeader{ImageId: "chalkos", RootHash: rootHash}, Config: baseConfig}
		_, err := sendAll(t, stream, &nodev1.UpgradeRequest{Message: &nodev1.UpgradeRequest_Header{Header: header}})
		return err
	}
	if err := send(bytes.Repeat([]byte{'9'}, 32)); err == nil || strings.Contains(err.Error(), "--staged") {
		t.Errorf("upgrade to another image = %v, want no --staged named", err)
	}
	installErr = errors.New("the image is built for arm64, this machine for x86-64")
	if err := send(stagedImage); err == nil || strings.Contains(err.Error(), "--staged") {
		t.Errorf("upgrade of the staged image that fails before the recheck = %v, want no --staged named", err)
	}
	installErr = &upgrade.StagedRetiredError{Err: &upgrade.CheckError{Err: refusal}}
	if err := send(stagedImage); err == nil || !strings.Contains(err.Error(), "the staged image was retired with it: chalkctl config apply --staged") {
		t.Errorf("upgrade of the staged image = %v, want config apply --staged named", err)
	}
	// A recheck that could not mount the store retires the image, but does not refuse its config.
	installErr = &upgrade.StagedRetiredError{Err: errors.New("mount the written store: wrong fs type")}
	if err := send(stagedImage); err == nil || !strings.Contains(err.Error(), "the staged image was retired with it") || strings.Contains(err.Error(), "--staged") {
		t.Errorf("upgrade of the staged image whose store did not mount = %v, want it retired and no --staged named", err)
	}
}

// knownGoodServer returns a stagedServer after a rollback from a boot that was not found healthy.
// The running image booted from chalkos_2+1-2.efi, which counts tries. The staged image boots next
// from chalkos_3.efi, which does not, and is the one the node falls back to.
func knownGoodServer(t *testing.T) (*Server, *tooltest.Runner) {
	t.Helper()
	s, r := stagedServer(t, fixtureSchemas(t))
	for _, f := range []string{"chalkos_2.efi", "chalkos_3+3.efi"} {
		if err := os.Remove(filepath.Join(s.Paths.ESP, "EFI", "Linux", f)); err != nil {
			t.Fatal(err)
		}
	}
	writeESP(t, s.Paths.ESP, s.Paths.EFIVars, s.Paths.Cmdline, "chalkos_2.efi", "chalkos_2+1-2.efi", "chalkos_3.efi")
	return s, r
}

// TestKnownGoodImageKeepsItsConfig checks that new config for the known-good image is refused, both
// from config apply --staged and from an upgrade, because that image boots with the config it last
// ran. Sending the same config, or an upgrade without config, changes nothing and keeps the
// rollback's record.
func TestKnownGoodImageKeepsItsConfig(t *testing.T) {
	next := strings.Replace(baseConfig, "name: first", "name: second", 1)
	t.Run("config apply --staged", func(t *testing.T) {
		s, r := knownGoodServer(t)
		if err := sendStaged(s, next); codeOf(err) != connect.CodeFailedPrecondition || !strings.Contains(err.Error(), "is the one the node falls back to while the boot of chalkos_2+1-2.efi is not found healthy; its config stays as it last ran") {
			t.Errorf("other config = %v", err)
		}
		if err := sendStaged(s, baseConfig); err != nil {
			t.Errorf("the same config = %v", err)
		}
		if v := slotVersion(t, s, stagedImage); v != hashOf(t, baseConfig) {
			t.Errorf("staged version = %q, want it unchanged", v)
		}
		if len(r.Calls) != 0 {
			t.Errorf("ran %v", r.Calls)
		}
	})
	t.Run("upgrade", func(t *testing.T) {
		c := newCreds(t)
		s, _ := knownGoodServer(t)
		record := filepath.Join(s.Paths.StateDir, "chalkd", "rollback")
		if err := os.MkdirAll(filepath.Dir(record), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(record, []byte(hex.EncodeToString(stagedImage)+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		fakeImageSlots(t, s).installs(upgrade.Result{AlreadyStaged: true, Entry: "chalkos_3.efi"}, nil)
		conn := dial(t, serve(t, s, c, c.pool), c.clients[pki.RoleAdmin])
		send := func(config string) error {
			stream := openUpgrade(t, conn)
			header := &nodev1.UpgradeHeader{Image: &nodev1.ImageHeader{ImageId: "chalkos", RootHash: stagedImage}, Config: config}
			_, err := sendAll(t, stream, &nodev1.UpgradeRequest{Message: &nodev1.UpgradeRequest_Header{Header: header}})
			return err
		}
		if err := send(next); connect.CodeOf(err) != connect.CodeFailedPrecondition || !strings.Contains(err.Error(), "its config stays as it last ran until that boot is found healthy") {
			t.Errorf("an upgrade with other config = %v", err)
		}
		for _, config := range []string{"", baseConfig} {
			if err := send(config); err != nil {
				t.Errorf("an upgrade with the config %q = %v", config, err)
			}
		}
		if data, err := os.ReadFile(record); err != nil || string(data) != hex.EncodeToString(stagedImage)+"\n" {
			t.Errorf("the record of the rollback = %q, %v; want it kept", data, err)
		}
	})
}

// TestStagedSlotFollowsARunningSlotWrittenWithAFailedCleanup checks a write of the running slot
// that replaced the config but failed to clean up. The running image has the new config, so the
// staged image's slot is written too. The error mentions the cleanup.
func TestStagedSlotFollowsARunningSlotWrittenWithAFailedCleanup(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root removes what it cannot write")
	}
	s, _ := stagedServer(t, fixtureSchemas(t))
	running := slot.Dir(s.Loader.Slots, runningImage)
	stuck := filepath.Join(filepath.Dir(running), "."+filepath.Base(running)+"-stale", "sub")
	if err := os.MkdirAll(stuck, 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(stuck, "f"), "")
	if err := os.Chmod(stuck, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(stuck, 0o755) })
	if _, err := sendConfig(s, nextConfig); err == nil || !strings.Contains(err.Error(), "store the config: ") {
		t.Fatalf("err = %v, want the failed cleanup", err)
	}
	for name, image := range map[string][]byte{"running": runningImage, "staged": stagedImage} {
		if v := slotVersion(t, s, image); v != hashOf(t, nextConfig) {
			t.Errorf("%s version = %q, want the delivered config's", name, v)
		}
	}
}
