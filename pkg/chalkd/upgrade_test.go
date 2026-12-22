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
	"reflect"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	nodev1 "github.com/chalkos-dev/chalkos/pkg/api/node/v1"
	"github.com/chalkos-dev/chalkos/pkg/config/slot"
	"github.com/chalkos-dev/chalkos/pkg/contract"
	"github.com/chalkos-dev/chalkos/pkg/identity"
	"github.com/chalkos-dev/chalkos/pkg/imagepart"
	"github.com/chalkos-dev/chalkos/pkg/pki"
	"github.com/chalkos-dev/chalkos/pkg/storage"
	"github.com/chalkos-dev/chalkos/pkg/storeslot"
	"github.com/chalkos-dev/chalkos/pkg/tool"
	"github.com/chalkos-dev/chalkos/pkg/tool/tooltest"
	"github.com/chalkos-dev/chalkos/pkg/uki"
	"github.com/chalkos-dev/chalkos/pkg/upgrade"
)

// TestUpgrade streams an image to the node and checks that the installation gets the header and the
// chunks. The installation may report that the image already runs or already boots next. If asked
// to, the node reboots, but not for an image it already runs. The node records the image's
// provenance.
func TestUpgrade(t *testing.T) {
	c := newCreds(t)
	image := bytes.Repeat([]byte("store hash uki "), 200000)
	header := &nodev1.UpgradeHeader{Image: &nodev1.ImageHeader{
		ImageId: "chalkos", Platform: "metal", Architecture: "x86-64", RootHash: []byte{1, 2}, Revision: "a1b2c3d4e5f6", Tag: "v1.5.0",
		Store: &nodev1.ImagePart{Size: 1, Sha256: []byte{4}}, HashTree: &nodev1.ImagePart{Size: 2, Sha256: []byte{5}}, Uki: &nodev1.ImagePart{Size: 3, Sha256: []byte{6}},
	}}
	for _, tc := range []struct {
		name       string
		reboot     bool
		result     upgrade.Result
		err        error
		wantReboot bool
		wantCode   connect.Code
	}{
		{"installed", false, upgrade.Result{Entry: "chalkos_2+3.efi"}, nil, false, 0},
		{"installed and rebooting", true, upgrade.Result{Entry: "chalkos_2+3.efi"}, nil, true, 0},
		{"already installed", true, upgrade.Result{AlreadyInstalled: true}, nil, false, 0},
		{"already staged and rebooting", true, upgrade.Result{AlreadyStaged: true, Entry: "chalkos_2+3.efi"}, nil, true, 0},
		{"refused", true, upgrade.Result{}, &upgrade.RefusalError{Err: errors.New("the image's platform is kvm, the node's metal")}, false, connect.CodeFailedPrecondition},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := newTestServer(t, normal, vda)
			record := filepath.Join(s.Paths.StateDir, "chalkd", "rollback")
			write(t, record, strings.Repeat("31", 32)+"\n")
			rebooted := make(chan struct{})
			s.RebootNode = func() error { close(rebooted); return nil }
			var got []byte
			fakeImageSlots(t, s).install = func(_ context.Context, h upgrade.Header, _, _ string, _ bool, r io.Reader) (upgrade.Result, imageConfig, error) {
				want := upgrade.Header{ImageID: "chalkos", Platform: "metal", Architecture: "x86-64",
					Image: storeslot.Image{RootHash: []byte{1, 2}, Store: imagepart.Part{Size: 1, SHA256: []byte{4}}, Verity: imagepart.Part{Size: 2, SHA256: []byte{5}}},
					UKI:   imagepart.Part{Size: 3, SHA256: []byte{6}}, Provenance: upgrade.Provenance{Revision: "a1b2c3d4e5f6", Tag: "v1.5.0"}}
				if !reflect.DeepEqual(h, want) {
					t.Errorf("header %+v", h)
				}
				var err error
				got, err = io.ReadAll(r)
				if err != nil {
					t.Error(err)
				}
				return tc.result, imageConfig{}, tc.err
			}
			addr := serve(t, s, c, c.pool)
			conn := dial(t, addr, c.clients[pki.RoleOperator])
			h := proto.Clone(header).(*nodev1.UpgradeHeader)
			h.Reboot = tc.reboot
			msgs := []*nodev1.UpgradeRequest{{Message: &nodev1.UpgradeRequest_Header{Header: h}}}
			for chunk := range slices.Chunk(image, 1<<20) {
				msgs = append(msgs, &nodev1.UpgradeRequest{Message: &nodev1.UpgradeRequest_Chunk{Chunk: &nodev1.ImageChunk{Data: chunk}}})
			}
			resp, err := sendAll(t, openUpgrade(t, conn), msgs...)
			if connect.CodeOf(err) != tc.wantCode && !(err == nil && tc.wantCode == 0) {
				t.Fatalf("upgrade = %v, want code %v", err, tc.wantCode)
			}
			if err != nil {
				if !strings.Contains(err.Error(), "the image's platform is kvm") {
					t.Errorf("error %v does not say why", err)
				}
			} else if resp.Entry != tc.result.Entry || resp.AlreadyInstalled != tc.result.AlreadyInstalled || resp.AlreadyStaged != tc.result.AlreadyStaged || resp.Rebooting != tc.wantReboot {
				t.Errorf("response %+v", resp)
			}
			if p := upgrade.ReadImages(filepath.Join(s.Paths.StateDir, upgrade.ImagesRecord)).Of([]byte{1, 2}); (p == upgrade.Provenance{Revision: "a1b2c3d4e5f6", Tag: "v1.5.0"}) != (tc.err == nil) {
				t.Errorf("the record of installed images names %+v", p)
			}
			if !bytes.Equal(got, image) {
				t.Errorf("the installation received %d bytes, want %d", len(got), len(image))
			}
			// Installing or staging an image replaces the rollback's record.
			if _, err := os.Stat(record); errors.Is(err, fs.ErrNotExist) != (tc.err == nil && !tc.result.AlreadyInstalled) {
				t.Errorf("the record of the last rollback: %v", err)
			}
			select {
			case <-rebooted:
				if !tc.wantReboot {
					t.Error("the node rebooted")
				}
			default:
				if tc.wantReboot {
					t.Error("the node did not reboot")
				}
			}
		})
	}
}

// TestUpgradeStageOnly checks that with stage_only the installation stops after staging, and the
// response has the staged UKI and says that the image is not active. Without it, the image is
// activated too, and the response says so.
func TestUpgradeStageOnly(t *testing.T) {
	c := newCreds(t)
	s, _ := newTestServer(t, normal, vda)
	fakeImageSlots(t, s).install = func(_ context.Context, _ upgrade.Header, _, _ string, stageOnly bool, r io.Reader) (upgrade.Result, imageConfig, error) {
		if _, err := io.Copy(io.Discard, r); err != nil {
			t.Error(err)
		}
		if stageOnly {
			return upgrade.Result{Entry: ".staged-chalkos_2.efi"}, imageConfig{}, nil
		}
		return upgrade.Result{Entry: "chalkos_2+3.efi", Active: true}, imageConfig{}, nil
	}
	addr := serve(t, s, c, c.pool)
	conn := dial(t, addr, c.clients[pki.RoleOperator])
	for _, tc := range []struct {
		stageOnly bool
		entry     string
	}{{true, ".staged-chalkos_2.efi"}, {false, "chalkos_2+3.efi"}} {
		h := &nodev1.UpgradeHeader{StageOnly: tc.stageOnly, Image: &nodev1.ImageHeader{
			ImageId: "chalkos", Platform: "metal", Architecture: "x86-64", RootHash: []byte{1, 2},
			Store: &nodev1.ImagePart{Size: 1, Sha256: []byte{4}}, HashTree: &nodev1.ImagePart{Size: 1, Sha256: []byte{5}}, Uki: &nodev1.ImagePart{Size: 1, Sha256: []byte{6}},
		}}
		resp, err := sendAll(t, openUpgrade(t, conn),
			&nodev1.UpgradeRequest{Message: &nodev1.UpgradeRequest_Header{Header: h}},
			&nodev1.UpgradeRequest{Message: &nodev1.UpgradeRequest_Chunk{Chunk: &nodev1.ImageChunk{Data: []byte("suh")}}})
		if err != nil || resp.Entry != tc.entry || resp.Active == tc.stageOnly || resp.Rebooting {
			t.Errorf("stage only %v: %v, %v", tc.stageOnly, resp, err)
		}
	}
}

// TestUpgradeWhoseActivationFails checks an upgrade that staged the image but failed to activate
// it. The response is the activation's error. The image's provenance is recorded, and the record of
// the rollback that the staging replaced is removed.
func TestUpgradeWhoseActivationFails(t *testing.T) {
	c := newCreds(t)
	s, _ := newTestServer(t, normal, vda)
	record := filepath.Join(s.Paths.StateDir, "chalkd", "rollback")
	write(t, record, strings.Repeat("31", 32)+"\n")
	fakeImageSlots(t, s).installs(upgrade.Result{}, &upgrade.StagedError{Result: upgrade.Result{Entry: ".staged-chalkos_2.efi", Wrote: true}, Err: &upgrade.RefusalError{Err: errors.New("Secure Boot would refuse the UKI")}})
	conn := dial(t, serve(t, s, c, c.pool), c.clients[pki.RoleOperator])
	stream := openUpgrade(t, conn)
	h := &nodev1.UpgradeHeader{Reboot: true, Image: &nodev1.ImageHeader{ImageId: "chalkos", RootHash: []byte{1, 2}, Revision: "a1b2c3d4e5f6", Tag: "v1.5.0"}}
	_, err := sendAll(t, stream, &nodev1.UpgradeRequest{Message: &nodev1.UpgradeRequest_Header{Header: h}})
	if connect.CodeOf(err) != connect.CodeFailedPrecondition || !strings.Contains(err.Error(), "upgrade: the image is staged as .staged-chalkos_2.efi, but its activation failed: Secure Boot would refuse the UKI") {
		t.Errorf("upgrade = %v", err)
	}
	if p := upgrade.ReadImages(filepath.Join(s.Paths.StateDir, upgrade.ImagesRecord)).Of([]byte{1, 2}); p != (upgrade.Provenance{Revision: "a1b2c3d4e5f6", Tag: "v1.5.0"}) {
		t.Errorf("the record of installed images names %+v for the staged image", p)
	}
	if _, err := os.Stat(record); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the record of the last rollback: %v", err)
	}
}

// activateOn asks s to activate the image with the root hash.
func activateOn(s *Server, root []byte) (*nodev1.ActivateImageResponse, error) {
	resp, err := s.ActivateImage(context.Background(), &nodev1.ActivateImageRequest{RootHash: root})
	if err != nil {
		return nil, err
	}
	return resp, nil
}

// TestActivateImage checks that the staged image is activated through the boot disk. The response
// has the entry that boots it next, or says that the image already boots next or already runs. A
// request without an image is refused. A refused activation is a failed precondition, and any other
// failure is internal.
func TestActivateImage(t *testing.T) {
	s, _ := stagedServerOf(t, fixtureSchemas(t), "chalkos_2.efi", ".staged-chalkos_3.efi")
	var asked [][]byte
	result, refusal := upgrade.Result{Entry: "chalkos_3+3.efi", Active: true}, error(nil)
	fakeImageSlots(t, s).activate = func(_ context.Context, rootHash []byte) (upgrade.Result, error) {
		asked = append(asked, rootHash)
		return result, refusal
	}
	if _, err := activateOn(s, nil); codeOf(err) != connect.CodeInvalidArgument {
		t.Errorf("activate no image = %v, want invalid", err)
	}
	if len(asked) != 0 {
		t.Fatalf("activated %x", asked)
	}
	if resp, err := activateOn(s, stagedImage); err != nil || resp.Entry != "chalkos_3+3.efi" || resp.AlreadyActive || resp.AlreadyInstalled {
		t.Errorf("activate = %v, %v", resp, err)
	}
	result = upgrade.Result{AlreadyStaged: true, Entry: "chalkos_3+3.efi", Active: true}
	if resp, err := activateOn(s, stagedImage); err != nil || !resp.AlreadyActive {
		t.Errorf("activate again = %v, %v", resp, err)
	}
	result = upgrade.Result{AlreadyInstalled: true}
	if resp, err := activateOn(s, runningImage); err != nil || !resp.AlreadyInstalled {
		t.Errorf("activate the running image = %v, %v", resp, err)
	}
	refusal = &upgrade.RefusalError{Err: errors.New("the image staged in the inactive slot is 33, not 34")}
	if _, err := activateOn(s, stagedImage); codeOf(err) != connect.CodeFailedPrecondition || !strings.Contains(err.Error(), "activate: the image staged") {
		t.Errorf("a refused activation = %v", err)
	}
	refusal = errors.New("rename the UKI: input/output error")
	if _, err := activateOn(s, stagedImage); codeOf(err) != connect.CodeInternal || !strings.Contains(err.Error(), "activate: rename the UKI") {
		t.Errorf("a failed activation = %v, want it internal", err)
	}
	if len(asked) != 5 || !bytes.Equal(asked[2], runningImage) {
		t.Errorf("activated %x", asked)
	}
}

// TestDeactivateImage checks that an activation is undone through the boot disk, and that the
// response says whether the image was already inactive. A request without an image is refused. A
// refused deactivation is a failed precondition, and any other failure is internal.
func TestDeactivateImage(t *testing.T) {
	s, _ := stagedServerOf(t, fixtureSchemas(t), "chalkos_2.efi", ".staged-chalkos_3.efi")
	var asked [][]byte
	inactive, refusal := false, error(nil)
	fakeImageSlots(t, s).deactivate = func(_ context.Context, rootHash []byte) (bool, error) {
		asked = append(asked, rootHash)
		return inactive, refusal
	}
	deactivate := func(root []byte) (*nodev1.DeactivateImageResponse, error) {
		return s.DeactivateImage(context.Background(), &nodev1.DeactivateImageRequest{RootHash: root})
	}
	if _, err := deactivate(nil); codeOf(err) != connect.CodeInvalidArgument || len(asked) != 0 {
		t.Errorf("deactivate no image = %v, want invalid", err)
	}
	if resp, err := deactivate(stagedImage); err != nil || resp.AlreadyInactive {
		t.Errorf("deactivate = %v, %v", resp, err)
	}
	inactive = true
	if resp, err := deactivate(stagedImage); err != nil || !resp.AlreadyInactive {
		t.Errorf("deactivate again = %v, %v", resp, err)
	}
	refusal = &upgrade.RefusalError{Err: errors.New("the image staged in the inactive slot is 33, not 34")}
	if _, err := deactivate(stagedImage); codeOf(err) != connect.CodeFailedPrecondition || !strings.Contains(err.Error(), "deactivate: the image staged") {
		t.Errorf("a refused deactivation = %v", err)
	}
	refusal = errors.New("rename the UKI: input/output error")
	if _, err := deactivate(stagedImage); codeOf(err) != connect.CodeInternal {
		t.Errorf("a failed deactivation = %v, want it internal", err)
	}
	if len(asked) != 4 || !bytes.Equal(asked[0], stagedImage) {
		t.Errorf("deactivated %x", asked)
	}
}

// TestActivateImageRefusals checks that the staged image is checked before its config slot. If no
// image or another image is staged, the error says so. A missing config slot in STATE is only
// reported for the image that is staged. Each refusal is a failed precondition and happens before
// anything changes.
func TestActivateImageRefusals(t *testing.T) {
	other := bytes.Repeat([]byte{'4'}, 32)
	for _, tc := range []struct {
		name string
		root []byte
		// prepare changes the node, whose image is staged as .staged-chalkos_3.efi.
		prepare func(t *testing.T, s *Server)
		want    string
	}{
		{"nothing staged", stagedImage, func(t *testing.T, s *Server) {
			if err := os.Remove(filepath.Join(s.Paths.ESP, "EFI", "Linux", ".staged-chalkos_3.efi")); err != nil {
				t.Fatal(err)
			}
			// Retiring the image removed its staged UKI and its config slot.
			if err := slot.Retire(s.Loader.Slots, [][]byte{runningImage}); err != nil {
				t.Fatal(err)
			}
		}, "activate: no image is staged in the inactive slot"},
		// STATE has no config slot for the other image either.
		{"another image staged", other, nil, "activate: the image staged in the inactive slot is " + hex.EncodeToString(stagedImage) + ", not " + hex.EncodeToString(other)},
		{"the staged image without a config slot", stagedImage, func(t *testing.T, s *Server) {
			if err := slot.Retire(s.Loader.Slots, [][]byte{runningImage}); err != nil {
				t.Fatal(err)
			}
		}, "activate: STATE holds no config for the image " + hex.EncodeToString(stagedImage)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, r := stagedServerOf(t, fixtureSchemas(t), "chalkos_2.efi", ".staged-chalkos_3.efi")
			if tc.prepare != nil {
				tc.prepare(t, s)
			}
			r.Calls = nil
			if _, err := activateOn(s, tc.root); codeOf(err) != connect.CodeFailedPrecondition || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("activate = %v, want %q", err, tc.want)
			}
			if len(r.Calls) != 0 {
				t.Errorf("the refusal ran %v", r.Calls)
			}
		})
	}
}

// TestActivateImageWaitsForATrial checks that activation is refused while a config is on trial. The
// error says how to end the trial, and the image stays staged.
func TestActivateImageWaitsForATrial(t *testing.T) {
	s, r := stagedServerOf(t, fixtureSchemas(t), "chalkos_2.efi", ".staged-chalkos_3.efi")
	rec := recordTrial(t, s, nextConfig)
	r.Calls = nil
	want := "config " + rec.Version + " is on trial until " + rec.Deadline.Format(time.RFC3339) + ": confirm it with chalkctl config confirm n1, or roll it back with chalkctl config rollback n1, before an image's activation"
	if _, err := activateOn(s, stagedImage); codeOf(err) != connect.CodeFailedPrecondition || !strings.Contains(err.Error(), want) {
		t.Errorf("activate = %v, want %q", err, want)
	}
	if _, err := os.Stat(filepath.Join(s.Paths.ESP, "EFI", "Linux", ".staged-chalkos_3.efi")); err != nil {
		t.Errorf("the staged UKI: %v", err)
	}
	if len(r.Calls) != 0 {
		t.Errorf("the refusal ran %v", r.Calls)
	}
}

// TestUpgradeRefusesMalformedHeaders checks that a header is refused as invalid before anything
// else happens if it has no image, has a boot loader, or asks for both stage_only and a reboot.
func TestUpgradeRefusesMalformedHeaders(t *testing.T) {
	c := newCreds(t)
	s, _ := newTestServer(t, normal, vda)
	fakeImageSlots(t, s).forbidChanges()
	addr := serve(t, s, c, c.pool)
	conn := dial(t, addr, c.clients[pki.RoleOperator])
	for _, tc := range []struct {
		header *nodev1.UpgradeHeader
		want   string
	}{
		{&nodev1.UpgradeHeader{Reboot: true}, "the header names no image"},
		{&nodev1.UpgradeHeader{Image: &nodev1.ImageHeader{ImageId: "chalkos", BootLoader: &nodev1.ImagePart{Size: 1, Sha256: []byte{1}}}}, "an upgrade carries no boot loader"},
		{&nodev1.UpgradeHeader{Image: &nodev1.ImageHeader{ImageId: "chalkos"}, Source: &nodev1.ImageSource{}}, "the header's source names no image in a registry"},
		{&nodev1.UpgradeHeader{Image: &nodev1.ImageHeader{ImageId: "chalkos"}, StageOnly: true, Reboot: true}, "an upgrade that stops once the image is staged does not reboot"},
	} {
		stream, err := conn.Upgrade(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		stream.Send(&nodev1.UpgradeRequest{Message: &nodev1.UpgradeRequest_Header{Header: tc.header}})
		_, err = stream.CloseAndReceive()
		if connect.CodeOf(err) != connect.CodeInvalidArgument || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%v: %v, want %q", tc.header, err, tc.want)
		}
	}
}

// TestUpgradeDeliversConfigOnlyForAdmins checks that an operator's upgrade with config or a
// fallback secret is refused before anything is installed, and that the error mentions the admin
// role. Without them, an operator's upgrade gives the image the running config. An admin's upgrade
// gives it the config in the request.
func TestUpgradeDeliversConfigOnlyForAdmins(t *testing.T) {
	c := newCreds(t)
	next := strings.Replace(baseConfig, "name: first", "name: second", 1)
	for _, tc := range []struct {
		name           string
		role           pki.Role
		config, secret string
		// want is the config in the image's slot afterwards. It is empty for a refused upgrade.
		want string
	}{
		{"an operator with config", pki.RoleOperator, next, "", ""},
		{"an operator with a fallback secret", pki.RoleOperator, "", secret, ""},
		{"an operator without config", pki.RoleOperator, "", "", baseConfig},
		{"an admin with config", pki.RoleAdmin, next, "", next},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := configServer(t)
			installed, version := false, ""
			fakeImageSlots(t, s).install = func(ctx context.Context, _ upgrade.Header, config, secret string, _ bool, r io.Reader) (upgrade.Result, imageConfig, error) {
				installed = true
				io.Copy(io.Discard, r)
				wrote, err := s.stageConfig(ctx, imageWith(t, s, fixtureSchemas(t), ""), "/nix/store/x", "metal", newImage, config, secret)
				got, _ := staged(t, s)
				version = got.Version
				return upgrade.Result{AlreadyStaged: true, Entry: "chalkos_2+3.efi"}, wrote, err
			}
			conn := dial(t, serve(t, s, c, c.pool), c.clients[tc.role])
			stream := openUpgrade(t, conn)
			header := &nodev1.UpgradeHeader{Image: &nodev1.ImageHeader{ImageId: "chalkos", RootHash: newImage}, Config: tc.config, FallbackSecret: tc.secret}
			_, err := sendAll(t, stream, &nodev1.UpgradeRequest{Message: &nodev1.UpgradeRequest_Header{Header: header}})
			if tc.want == "" {
				if connect.CodeOf(err) != connect.CodePermissionDenied || !strings.Contains(err.Error(), "needs the admin role") {
					t.Errorf("upgrade = %v, want it refused for the admin role", err)
				}
				if installed {
					t.Error("installed the image")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if version != hashOf(t, tc.want) {
				t.Errorf("the image's slot keeps the version %q, want %q", version, hashOf(t, tc.want))
			}
		})
	}
}

// dirStore is an image's store in a directory, with the same paths as in the image.
type dirStore string

func (d dirStore) ReadFile(name string) ([]byte, error) {
	return os.ReadFile(filepath.Join(string(d), name))
}

func (d dirStore) Resolve(name string) (string, error) {
	p := filepath.Join(string(d), name)
	_, err := os.Stat(p)
	return p, err
}

func (d dirStore) Dir() string { return filepath.Join(string(d), "nix", "store") }

// imageWith returns the store of an image whose system is /nix/store/x. It has a checker, the
// schemas in files and the facts that s declares. If facts is not empty, it also has the chalktest
// flavor's facts. The checker is s.CheckImage, an imagecheck.Local that runs s.Check in the test's
// process.
func imageWith(t *testing.T, s *Server, files map[string][]byte, facts string) dirStore {
	t.Helper()
	root := t.TempDir()
	system := filepath.Join(root, "nix/store/x")
	write(t, filepath.Join(system, "sw/bin/chalkd"), "")
	for name, data := range files {
		write(t, filepath.Join(system, "etc/chalkos/schemas", name), string(data))
	}
	declared, err := os.ReadFile(contractFile(s, contract.FactsFile))
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(system, "etc/chalkos/facts.json"), string(declared))
	if facts != "" {
		write(t, filepath.Join(system, chalktestSystemFacts), facts)
	}
	return dirStore(root)
}

// newImage is the root hash of the image that the upgrade tests stage.
var newImage = bytes.Repeat([]byte{0xcd}, 32)

// staged reads the config slot of the image that the upgrade tests stage. found is false if there
// is none.
func staged(t *testing.T, s *Server) (slot.Stored, bool) {
	t.Helper()
	stored, found, err := slot.Read(slot.Dir(s.Loader.Slots, newImage))
	if err != nil {
		t.Fatal(err)
	}
	return stored, found
}

// TestStageConfigCarriesTheRunningConfig checks an upgrade without config, as on a partial cluster.
// The new image's slot gets the running slot's documents as delivered, translated with the new
// image's schemas.
func TestStageConfigCarriesTheRunningConfig(t *testing.T) {
	s, _ := configServer(t)
	if _, err := s.stageConfig(context.Background(), imageWith(t, s, fixtureSchemas(t), ""), "/nix/store/x", "metal", newImage, "", ""); err != nil {
		t.Fatal(err)
	}
	got, found := staged(t, s)
	_, running, _, _ := s.runningSlot()
	if !found || got.Version != hashOf(t, baseConfig) || !reflect.DeepEqual(got.Delivered, running.Delivered) {
		t.Errorf("staged slot = %+v, found %v; want the running slot's documents", got, found)
	}
	var id identity.Identity
	if err := json.Unmarshal(got.Identity, &id); err != nil || id.Hostname != "n1" {
		t.Errorf("staged identity = %s, %v", got.Identity, err)
	}
}

// TestStageConfigWritesTheDeliveredConfig checks that the config in an upgrade is written to the
// new image's slot, and that the running slot does not change.
func TestStageConfigWritesTheDeliveredConfig(t *testing.T) {
	s, _ := configServer(t)
	next := strings.Replace(baseConfig, "name: first", "name: second", 1)
	if _, err := s.stageConfig(context.Background(), imageWith(t, s, fixtureSchemas(t), ""), "/nix/store/x", "metal", newImage, next, ""); err != nil {
		t.Fatal(err)
	}
	if got, _ := staged(t, s); got.Version != hashOf(t, next) {
		t.Errorf("staged version = %q, want the delivered config's", got.Version)
	}
	if v, _ := slot.Version(slotOf(t, s)); v != hashOf(t, baseConfig) {
		t.Errorf("running version = %q, want it unchanged", v)
	}
}

// TestStageConfigRefuses checks that config is refused if the image does not accept it or if it
// changes the machine's storage destructively. For storage, the error says how to make the change.
// No slot is written.
func TestStageConfigRefuses(t *testing.T) {
	withoutDemo := fixtureSchemas(t)
	delete(withoutDemo, "demo.example.org_v1alpha1_Demo.json")
	for name, tc := range map[string]struct {
		schemas map[string][]byte
		facts   string
		config  string
		want    string
	}{
		"an unknown kind":           {withoutDemo, "", "", `does not accept kind "Demo"`},
		"an unknown delivered kind": {withoutDemo, "", baseConfig, `does not accept kind "Demo"`},
		"broken flavor facts":       {fixtureSchemas(t), `{"version": `, "", "not a JSON object"},
		"no schemas":                {nil, "", "", "the image's schemas"},
		"a VAR of another size":     {fixtureSchemas(t), "", strings.Replace(baseConfig, "{disk: {path: /dev/vda}}", "{disk: {path: /dev/vda}, var: {size: 1G}}", 1), "VAR: size 1G instead of filling its disk; only a reinstall of n1 carries it out"},
		"unparsable config":         {fixtureSchemas(t), "", "kind: [", "parse the config"},
	} {
		t.Run(name, func(t *testing.T) {
			s, _ := configServer(t)
			_, err := s.stageConfig(context.Background(), imageWith(t, s, tc.schemas, tc.facts), "/nix/store/x", "metal", newImage, tc.config, "")
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v, want one naming %q", err, tc.want)
			}
			// Here the running config is carried over. That is also what an operator gets, who
			// cannot deliver config.
			if tc.config == "" && (err == nil || !strings.Contains(err.Error(), "upgrade with config the image accepts, from cluster files, which needs the admin role")) {
				t.Errorf("err = %v, want the admin role named", err)
			}
			if _, found := staged(t, s); found {
				t.Error("wrote the new image's slot")
			}
		})
	}
}

// volumeRules returns the responses to the commands that create extraConfig's volume on vdb. The
// volume is encrypted and enrolled with the fallback secret, which is checked against STATE's
// keyslot.
func volumeRules(s *Server) []tooltest.Rule {
	dir := filepath.Join(s.Paths.StateDir, "storage")
	return []tooltest.Rule{
		{Prefix: "blkid -p -o export /dev/vdb", Err: &tool.Error{Command: "blkid", Code: 2}},
		{Prefix: "systemd-repart --dry-run=no --json=short --definitions=" + filepath.Join(dir, "disks", "extra"), Out: `[{"file":"` + filepath.Join(dir, "disks", "extra", "10-extra.conf") + `","uuid":"` + newUUID + `"}]`},
		{Prefix: "systemd-repart --dry-run=no --json=short --definitions=" + filepath.Join(dir, "disks", "system"), Out: `[{"file":"` + filepath.Join(dir, "disks", "system", "50-var.conf") + `","uuid":"` + varUUID + `"}]`},
		{Prefix: "blkid -p -o value -s TYPE", Out: "crypto_LUKS\n"},
		{Prefix: "cryptsetup luksDump --dump-json-metadata", Out: luksDump},
	}
}

// TestStageConfigAddsAVolume checks that a volume added by an upgrade's config is created at once,
// while the running image runs. The volume is enrolled with the fallback secret and recorded in
// storage.json. The new image's slot has the volume, the running slot does not. Without the
// fallback secret the volume cannot be enrolled, and nothing changes.
func TestStageConfigAddsAVolume(t *testing.T) {
	s, r := configServer(t)
	r.Rules = volumeRules(s)
	_, err := s.stageConfig(context.Background(), imageWith(t, s, fixtureSchemas(t), ""), "/nix/store/x", "metal", newImage, extraConfig("ext4"), "")
	if err == nil || !strings.Contains(err.Error(), "no fallback secret was sent") {
		t.Fatalf("err = %v, want the missing secret", err)
	}
	if _, found := staged(t, s); found || len(r.Calls) != 0 {
		t.Fatalf("wrote the slot or ran %v", r.Calls)
	}
	if _, err := s.stageConfig(context.Background(), imageWith(t, s, fixtureSchemas(t), ""), "/nix/store/x", "metal", newImage, extraConfig("ext4"), secret); err != nil {
		t.Fatal(err)
	}
	if !contains(r.Calls, "systemctl start systemd-cryptsetup@extra.service srv-extra.mount") {
		t.Errorf("the volume was not created: %v", r.Calls)
	}
	recorded, err := storage.ReadSection(filepath.Join(s.Paths.StateDir, "storage", "storage.json"))
	if err != nil || recorded.Volumes["extra"].MountPoint != "/srv/extra" {
		t.Errorf("recorded section = %+v, %v", recorded, err)
	}
	if got, _ := staged(t, s); got.Version != hashOf(t, extraConfig("ext4")) {
		t.Errorf("staged version = %q, want the delivered config's", got.Version)
	}
	if v, _ := slot.Version(slotOf(t, s)); v != hashOf(t, baseConfig) {
		t.Errorf("running version = %q, want it unchanged", v)
	}
}

// TestStageConfigRetriedAfterTheVolume checks an upgrade that is repeated after its volume was
// created, for example because writing the slot or the activation failed. The slot is written
// again. storage.json already records the volume, so it is not created again and no fallback secret
// is needed.
func TestStageConfigRetriedAfterTheVolume(t *testing.T) {
	s, r := configServer(t)
	r.Rules = volumeRules(s)
	stage := func(secret string) error {
		_, err := s.stageConfig(context.Background(), imageWith(t, s, fixtureSchemas(t), ""), "/nix/store/x", "metal", newImage, extraConfig("ext4"), secret)
		return err
	}
	if err := stage(secret); err != nil {
		t.Fatal(err)
	}
	running, err := uki.RunningHash(s.Paths.Cmdline)
	if err != nil {
		t.Fatal(err)
	}
	// Remove the slot from the first attempt, as a failed activation would.
	if err := slot.Retire(s.Loader.Slots, [][]byte{running}); err != nil {
		t.Fatal(err)
	}
	r.Calls = nil
	if err := stage(""); err != nil {
		t.Fatalf("the retry: %v", err)
	}
	if len(r.Calls) != 0 {
		t.Errorf("the retry ran %v", r.Calls)
	}
	if got, found := staged(t, s); !found || got.Version != hashOf(t, extraConfig("ext4")) {
		t.Errorf("staged slot = %+v, found %v; want the delivered config's", got, found)
	}
}

// TestApplyConfigNamesAVolumeAnotherImageAdded checks config for the running image that lacks a
// volume added by another image's config, for example after a fallback from that image. The config
// is refused. The running image's config never had the volume, so the error says to add it, and
// that only a reinstall removes it. If the other image's slot still has the volume, the error says
// that too.
func TestApplyConfigNamesAVolumeAnotherImageAdded(t *testing.T) {
	s, r := configServer(t)
	r.Rules = volumeRules(s)
	if _, err := s.stageConfig(context.Background(), imageWith(t, s, fixtureSchemas(t), ""), "/nix/store/x", "metal", newImage, extraConfig("ext4"), secret); err != nil {
		t.Fatal(err)
	}
	next := strings.Replace(baseConfig, "name: first", "name: second", 1)
	_, err := sendConfig(s, next)
	if err == nil || !strings.Contains(err.Error(), "Volume extra: an earlier config of this image or another added it, with an upgrade or chalkctl config apply --staged, and it stays on the node; name it in this config too") ||
		!strings.Contains(err.Error(), "; the config of the image cdcdcdcdcdcd names volume extra") {
		t.Errorf("err = %v, want the volume named", err)
	}
	// The error may say that a reinstall removes the volume, but not that a reinstall carries out
	// this config. The fix is to add the volume to the config.
	if err != nil && (strings.Contains(err.Error(), "carries it out") || !strings.Contains(err.Error(), "; only a reinstall of n1 removes it")) {
		t.Errorf("err = %v, want the volume named, and a reinstall only as what removes it", err)
	}
	running, err := uki.RunningHash(s.Paths.Cmdline)
	if err != nil {
		t.Fatal(err)
	}
	if err := slot.Retire(s.Loader.Slots, [][]byte{running}); err != nil {
		t.Fatal(err)
	}
	if _, err := sendConfig(s, next); err == nil || !strings.Contains(err.Error(), "name it in this config too") || strings.Contains(err.Error(), "cdcdcdcdcdcd") {
		t.Errorf("err = %v, want the volume named without another image's slot", err)
	}
}

// TestStageConfigNeedsConfig checks that an upgrade without config is refused if the running slot
// has no documents to carry over.
func TestStageConfigNeedsConfig(t *testing.T) {
	s, _ := installedServer(t, section("", ""), false)
	_, err := s.stageConfig(context.Background(), imageWith(t, s, fixtureSchemas(t), ""), "/nix/store/x", "metal", newImage, "", "")
	if err == nil || !strings.Contains(err.Error(), "no config to carry over") || !strings.Contains(err.Error(), "which needs the admin role") {
		t.Errorf("err = %v", err)
	}
}

// TestUpgradeRetiresConfigSlots checks that an upgrade keeps the config slots of the running image
// and of images that a UKI on the ESP boots. The other slots and their provenance are removed. This
// also happens after a refused upgrade, which retires the refused image.
func TestUpgradeRetiresConfigSlots(t *testing.T) {
	c := newCreds(t)
	s, _ := newTestServer(t, normal, vda)
	writeESP(t, s.Paths.ESP, s.Paths.EFIVars, s.Paths.Cmdline, "chalkos_2.efi", "chalkos_2.efi", "chalkos_3+3.efi")
	booted, kept, stale := bytes.Repeat([]byte{'2'}, 32), bytes.Repeat([]byte{'3'}, 32), bytes.Repeat([]byte{'4'}, 32)
	for _, h := range [][]byte{booted, kept, stale} {
		if err := slot.Write(slot.Dir(s.Loader.Slots, h), slot.Stored{Version: "v1", Identity: []byte("{}")}); err != nil {
			t.Fatal(err)
		}
	}
	record := upgrade.Images{}
	for _, h := range [][]byte{booted, kept, stale} {
		record = record.Record(h, upgrade.Provenance{Tag: "v1"}, [][]byte{booted, kept, stale})
	}
	data, err := record.Encode()
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(s.Paths.StateDir, upgrade.ImagesRecord), string(data))
	fakeImageSlots(t, s).install = func(_ context.Context, h upgrade.Header, _, _ string, _ bool, r io.Reader) (upgrade.Result, imageConfig, error) {
		io.Copy(io.Discard, r)
		// The refusal retires the image that chalkos_3 boots.
		if err := os.Remove(filepath.Join(s.Paths.ESP, "EFI", "Linux", "chalkos_3+3.efi")); err != nil {
			t.Error(err)
		}
		return upgrade.Result{}, imageConfig{}, &upgrade.RefusalError{Err: errors.New("the node's config does not suit the image")}
	}
	conn := dial(t, serve(t, s, c, c.pool), c.clients[pki.RoleOperator])
	stream := openUpgrade(t, conn)
	header := &nodev1.UpgradeHeader{Image: &nodev1.ImageHeader{ImageId: "chalkos", RootHash: kept}}
	if _, err := sendAll(t, stream, &nodev1.UpgradeRequest{Message: &nodev1.UpgradeRequest_Header{Header: header}}); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("upgrade = %v, want its refusal", err)
	}
	slots, err := slot.List(s.Loader.Slots)
	if err != nil || len(slots) != 1 || !bytes.Equal(slots[0], booted) {
		t.Errorf("slots = %q, %v; want the booted image's alone", slots, err)
	}
	if images := upgrade.ReadImages(filepath.Join(s.Paths.StateDir, upgrade.ImagesRecord)); len(images) != 1 || images.Of(booted).Tag != "v1" {
		t.Errorf("the record of installed images = %v, want the booted image's alone", images)
	}
}

// TestOneUpgradeAtATime checks that a second upgrade is refused while one is running.
func TestOneUpgradeAtATime(t *testing.T) {
	c := newCreds(t)
	s, _ := newTestServer(t, normal, vda)
	started, release := make(chan struct{}), make(chan struct{})
	fakeImageSlots(t, s).install = func(context.Context, upgrade.Header, string, string, bool, io.Reader) (upgrade.Result, imageConfig, error) {
		close(started)
		<-release
		return upgrade.Result{}, imageConfig{}, nil
	}
	addr := serve(t, s, c, c.pool)
	conn := dial(t, addr, c.clients[pki.RoleOperator])
	send := func() error {
		stream, err := conn.Upgrade(context.Background())
		if err != nil {
			return err
		}
		stream.Send(&nodev1.UpgradeRequest{Message: &nodev1.UpgradeRequest_Header{Header: &nodev1.UpgradeHeader{Image: &nodev1.ImageHeader{ImageId: "chalkos"}}}})
		_, err = stream.CloseAndReceive()
		return err
	}
	first := make(chan error, 1)
	go func() { first <- send() }()
	<-started
	if err := send(); connect.CodeOf(err) != connect.CodeAborted {
		t.Errorf("a second upgrade: %v, want aborted", err)
	}
	close(release)
	if err := <-first; err != nil {
		t.Error(err)
	}
}

// lockWatcher runs commands with the fake runner, and calls check before each sfdisk call.
type lockWatcher struct {
	*tooltest.Runner
	check func(args []string)
}

func (w lockWatcher) Exec(ctx context.Context, c tool.Cmd) ([]byte, error) {
	if c.Name == "sfdisk" {
		w.check(c.Args)
	}
	return w.Runner.Exec(ctx, c)
}

// TestUpgradeSharesTheStorageLock checks that an upgrade reads the boot disk's partition table only
// while it holds the lock that ApplyConfig and ResetVolume use to change the node's storage.
func TestUpgradeSharesTheStorageLock(t *testing.T) {
	s, r := newTestServer(t, normal, vda)
	write(t, s.Paths.OSRelease, "IMAGE_ID=chalkos\nIMAGE_VERSION=\"\"\nCHALKOS_IMAGE=worker-metal\nCHALKOS_PLATFORM=metal\n")
	write(t, s.Paths.Cmdline, "usrhash="+strings.Repeat("ab", 32)+"\n")
	calls := 0
	s.Run = lockWatcher{r, func(args []string) {
		calls++
		if s.mu.TryLock() {
			s.mu.Unlock()
			t.Errorf("sfdisk %v ran without the storage lock", args)
		}
	}}
	part := imagepart.Part{Size: 1, SHA256: bytes.Repeat([]byte{1}, 32)}
	h := upgrade.Header{ImageID: "chalkos", Platform: "metal", Architecture: "x86-64",
		Image: storeslot.Image{RootHash: bytes.Repeat([]byte{2}, 32), Store: part, Verity: part}, UKI: part}
	// The fake sfdisk prints no table, so the upgrade ends here.
	if _, _, err := s.imageSlots().Install(context.Background(), h, "", "", false, bytes.NewReader(nil)); err == nil {
		t.Fatal("the upgrade went on without a partition table")
	}
	if calls == 0 {
		t.Error("the upgrade did not read the partition table")
	}
	if !s.mu.TryLock() {
		t.Fatal("the upgrade kept the storage lock")
	}
	s.mu.Unlock()
}

// TestStageConfigNamesNoOtherImageForItsOwnVolume checks config for the staged image that lacks a
// volume added by that image's own earlier config. It is refused, but the error must not blame
// another image, because the slot being written is the one that added the volume.
func TestStageConfigNamesNoOtherImageForItsOwnVolume(t *testing.T) {
	s, r := configServer(t)
	r.Rules = volumeRules(s)
	stage := func(config, secret string) error {
		_, err := s.stageConfig(context.Background(), imageWith(t, s, fixtureSchemas(t), ""), "/nix/store/x", "metal", newImage, config, secret)
		return err
	}
	if err := stage(extraConfig("ext4"), secret); err != nil {
		t.Fatal(err)
	}
	err := stage(baseConfig, "")
	want := "Volume extra: an earlier config of this image or another added it, with an upgrade or chalkctl config apply --staged, and it stays on the node; name it in this config too; only a reinstall of n1 removes it"
	if err == nil || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), "cdcdcdcdcdcd") {
		t.Errorf("err = %v, want the volume named without the staged image as another", err)
	}
	if got, _ := staged(t, s); got.Version != hashOf(t, extraConfig("ext4")) {
		t.Errorf("staged version = %q, want the earlier config's", got.Version)
	}
}

// TestUpgradeCodes checks the code of a failed upgrade. An image the node refuses is a failed
// precondition, and a full disk is the node's own failure.
func TestUpgradeCodes(t *testing.T) {
	c := newCreds(t)
	for name, tc := range map[string]struct {
		err  error
		code connect.Code
	}{
		"a refused header": {&upgrade.RefusalError{Err: errors.New("the image is built for arm64, this machine for x86-64")}, connect.CodeFailedPrecondition},
		"a full ESP":       {fmt.Errorf("write the UKI to the ESP: %w", syscall.ENOSPC), connect.CodeInternal},
	} {
		s, _ := newTestServer(t, normal, vda)
		fakeImageSlots(t, s).installs(upgrade.Result{}, tc.err)
		conn := dial(t, serve(t, s, c, c.pool), c.clients[pki.RoleOperator])
		h := &nodev1.UpgradeHeader{Image: &nodev1.ImageHeader{ImageId: "chalkos", RootHash: []byte{1, 2}}}
		_, err := sendAll(t, openUpgrade(t, conn), &nodev1.UpgradeRequest{Message: &nodev1.UpgradeRequest_Header{Header: h}})
		if connect.CodeOf(err) != tc.code || !strings.Contains(err.Error(), "upgrade: "+tc.err.Error()) {
			t.Errorf("%s: upgrade = %v, want %v", name, err, tc.code)
		}
	}
}
