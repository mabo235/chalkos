package chalkd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/types/known/durationpb"

	nodev1 "github.com/chalkos-dev/chalkos/pkg/api/node/v1"
	"github.com/chalkos-dev/chalkos/pkg/config"
	"github.com/chalkos-dev/chalkos/pkg/config/slot"
	"github.com/chalkos-dev/chalkos/pkg/pki"
	"github.com/chalkos-dev/chalkos/pkg/upgrade"
)

// sendPending sends text as staged config to s, which has no staged image. It returns the pending
// config from the response.
func sendPending(t *testing.T, s *Server, text string) *nodev1.PendingConfig {
	t.Helper()
	resp, err := s.ApplyConfig(context.Background(), &nodev1.ApplyConfigRequest{Config: text, Staged: true})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Pending == nil {
		t.Fatal("the answer names no pending config")
	}
	return resp.Pending
}

// parseConfig returns the documents in text.
func parseConfig(t *testing.T, text string) []config.Document {
	t.Helper()
	docs, err := config.Parse(strings.NewReader(text))
	if err != nil {
		t.Fatal(err)
	}
	return docs
}

// pendingVersion returns the version of s's pending config, or "" if there is none.
func pendingVersion(t *testing.T, s *Server) string {
	t.Helper()
	v, err := slot.Version(slot.Pending(s.Loader.Slots))
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// TestApplyConfigStagedHoldsPending delivers staged config to a node without a staged image. The
// node stores it unchecked as its pending config, and changes and runs nothing else. Status and
// GetConfig with staged return it, and another delivery replaces it.
func TestApplyConfigStagedHoldsPending(t *testing.T) {
	s, r := configServer(t)
	next := strings.Replace(baseConfig, "name: first", "name: second", 1)
	before := time.Now().Add(-time.Second)
	p := sendPending(t, s, next)
	if p.Version != hashOf(t, next) || p.Since.AsTime().Before(before) {
		t.Errorf("pending = %v, want config %s since now", p, hashOf(t, next))
	}
	if v := pendingVersion(t, s); v != hashOf(t, next) {
		t.Errorf("pending version = %q", v)
	}
	if v, _ := slot.Version(slotOf(t, s)); v != hashOf(t, baseConfig) {
		t.Errorf("running version = %q, want it unchanged", v)
	}
	if len(r.Calls) != 0 {
		t.Errorf("ran %v", r.Calls)
	}
	if got := status(t, s).PendingConfig; got.GetVersion() != p.Version || !got.Since.AsTime().Equal(p.Since.AsTime()) {
		t.Errorf("status names the pending config %v, want %v", got, p)
	}
	resp, err := s.GetConfig(context.Background(), &nodev1.GetConfigRequest{Staged: true})
	if err != nil || resp.Version != p.Version || !strings.Contains(resp.Documents, `"name":"second"`) || strings.Contains(resp.Documents, "s3cret") {
		t.Errorf("staged config = %+v, %v; want the pending config, its Secret hashed", resp, err)
	}
	// Config that no image accepts is stored too, because only an upgrade checks it.
	unknown := baseConfig + "---\napiVersion: nope.example.org/v1\nkind: Nope\nmetadata: {name: x}\n"
	if p := sendPending(t, s, unknown); p.Version != hashOf(t, unknown) || pendingVersion(t, s) != p.Version {
		t.Errorf("replaced pending = %v, held %q", p, pendingVersion(t, s))
	}
}

// TestApplyConfigStagedPendingRefuses checks that a fallback secret and config that does not parse
// are refused and not stored. A dry run returns the config it would store, but does not store it.
func TestApplyConfigStagedPendingRefuses(t *testing.T) {
	for name, tc := range map[string]struct {
		req  *nodev1.ApplyConfigRequest
		want string
	}{
		"a fallback secret":                {&nodev1.ApplyConfigRequest{Config: baseConfig, Staged: true, FallbackSecret: secret}, "stored without the fallback secret; the upgrade that adds an encrypted volume carries it"},
		"unparsable config":                {&nodev1.ApplyConfigRequest{Config: "kind: [", Staged: true}, "parse the config"},
		"a Secret value that is no string": {&nodev1.ApplyConfigRequest{Config: strings.Replace(baseConfig, "token: s3cret", "token: 7", 1), Staged: true}, `Secret "demo": spec.data.token: a Secret's value is a string`},
	} {
		t.Run(name, func(t *testing.T) {
			s, _ := configServer(t)
			_, err := s.ApplyConfig(context.Background(), tc.req)
			if codeOf(err) != connect.CodeInvalidArgument || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v, want one naming %q", err, tc.want)
			}
			if v := pendingVersion(t, s); v != "" {
				t.Errorf("holds pending config %s", v)
			}
		})
	}
	s, _ := configServer(t)
	resp, err := s.ApplyConfig(context.Background(), &nodev1.ApplyConfigRequest{Config: baseConfig, Staged: true, DryRun: true})
	if err != nil || resp.Pending.GetVersion() != hashOf(t, baseConfig) || resp.Pending.GetSince() != nil || resp.Plan != nil {
		t.Errorf("dry run = %v, %v; want the config it would hold, unstored", resp, err)
	}
	if v := pendingVersion(t, s); v != "" {
		t.Errorf("the dry run holds pending config %s", v)
	}
}

// TestApplyConfigDiscardsPending checks that a discard removes the pending config and returns it,
// or returns nothing if there is none. The request may have only staged set besides
// discard_pending.
func TestApplyConfigDiscardsPending(t *testing.T) {
	s, _ := configServer(t)
	p := sendPending(t, s, baseConfig)
	discard := func(req *nodev1.ApplyConfigRequest) (*nodev1.PendingConfig, error) {
		resp, err := s.ApplyConfig(context.Background(), req)
		if err != nil {
			return nil, err
		}
		return resp.Pending, nil
	}
	if _, err := discard(&nodev1.ApplyConfigRequest{Staged: true, DiscardPending: true, Config: baseConfig}); codeOf(err) != connect.CodeInvalidArgument || !strings.Contains(err.Error(), "discard_pending goes with staged alone") {
		t.Errorf("discard with config = %v", err)
	}
	if _, err := discard(&nodev1.ApplyConfigRequest{DiscardPending: true}); codeOf(err) != connect.CodeInvalidArgument {
		t.Errorf("discard without staged = %v", err)
	}
	if got, err := discard(&nodev1.ApplyConfigRequest{Staged: true, DiscardPending: true}); err != nil || got.GetVersion() != p.Version {
		t.Errorf("discard = %v, %v; want %s named", got, err, p.Version)
	}
	if v := pendingVersion(t, s); v != "" || status(t, s).PendingConfig != nil {
		t.Errorf("holds pending config %q after the discard", v)
	}
	if got, err := discard(&nodev1.ApplyConfigRequest{Staged: true, DiscardPending: true}); err != nil || got != nil {
		t.Errorf("a second discard = %v, %v; want none named", got, err)
	}
}

// TestPendingWaitsForAnUpgrade checks that pending config can be neither stored nor removed during
// an upgrade, because the upgrade reads and removes it. The existing pending config stays.
func TestPendingWaitsForAnUpgrade(t *testing.T) {
	s, _ := configServer(t)
	p := sendPending(t, s, baseConfig)
	s.upgrading.Lock()
	defer s.upgrading.Unlock()
	for _, req := range []*nodev1.ApplyConfigRequest{{Config: strings.Replace(baseConfig, "name: first", "name: second", 1), Staged: true}, {Staged: true, DiscardPending: true}} {
		if _, err := s.ApplyConfig(context.Background(), req); codeOf(err) != connect.CodeAborted {
			t.Errorf("%v = %v, want aborted", req, err)
		}
	}
	if v := pendingVersion(t, s); v != p.Version {
		t.Errorf("pending version = %q, want %s kept", v, p.Version)
	}
}

// TestApplyConfigReplacesPending checks that config applied to the running image also replaces the
// pending config, so the next upgrade boots the latest config. A dry run shows which pending config
// would be replaced, but keeps it. A node without a pending config has none afterwards either. The
// fallback secret is not stored with it.
func TestApplyConfigReplacesPending(t *testing.T) {
	s, _ := configServer(t)
	next := strings.Replace(baseConfig, "name: first", "name: second", 1)
	if resp, err := sendConfig(s, next); err != nil || resp.Pending != nil || pendingVersion(t, s) != "" {
		t.Fatalf("a delivery to a node without a pending config = %v, %v; pending %q", resp, err, pendingVersion(t, s))
	}
	p := sendPending(t, s, baseConfig)
	resp, err := dryRun(s, next)
	if err != nil {
		t.Fatal(err)
	}
	if resp.Pending.GetVersion() != hashOf(t, next) || resp.Pending.GetSince() != nil || pendingVersion(t, s) != p.Version {
		t.Errorf("a dry run planned %v and left %q pending", resp.Pending, pendingVersion(t, s))
	}
	third := strings.Replace(baseConfig, "name: first", "name: third", 1)
	m, err := s.ApplyConfig(context.Background(), &nodev1.ApplyConfigRequest{Config: third, FallbackSecret: secret})
	if err != nil {
		t.Fatal(err)
	}
	if v, _ := slot.Version(slotOf(t, s)); v != hashOf(t, third) {
		t.Errorf("running version = %q, want the delivered config's", v)
	}
	if got := m.Pending; got.GetVersion() != hashOf(t, third) || got.GetSince() == nil || pendingVersion(t, s) != hashOf(t, third) {
		t.Errorf("the answer names the pending config %v; the node holds %q", got, pendingVersion(t, s))
	}
	held, _, err := slot.Read(slot.Pending(s.Loader.Slots))
	if err != nil || len(held.Documents) != 0 || len(held.Identity) != 0 || len(held.Delivered) != len(parseConfig(t, third)) {
		t.Errorf("pending slot = %+v, %v; want the documents as delivered alone", held, err)
	}
}

// TestTrialReplacesPendingOnceConfirmed checks that config on trial replaces the pending config
// only when the trial is confirmed. A trial that is rolled back does not change it.
func TestTrialReplacesPendingOnceConfirmed(t *testing.T) {
	for _, confirm := range []bool{true, false} {
		t.Run(fmt.Sprintf("confirmed %v", confirm), func(t *testing.T) {
			s := trialServer(t)
			p := sendPending(t, s, baseConfig)
			resp, err := sendTrial(s, nextConfig, time.Hour)
			if err != nil {
				t.Fatal(err)
			}
			if resp.Pending.GetVersion() != hashOf(t, nextConfig) || pendingVersion(t, s) != p.Version {
				t.Errorf("a trial named the pending config %v and left %q pending", resp.Pending, pendingVersion(t, s))
			}
			want := p.Version
			if confirm {
				if err := sendConfirm(s, hashOf(t, nextConfig)); err != nil {
					t.Fatal(err)
				}
				want = hashOf(t, nextConfig)
			} else if _, err := s.RollbackConfig(context.Background(), &nodev1.RollbackConfigRequest{Version: hashOf(t, baseConfig)}); err != nil {
				t.Fatal(err)
			}
			if v := pendingVersion(t, s); v != want {
				t.Errorf("pending version = %q, want %q", v, want)
			}
		})
	}
}

// TestApplyConfigStagedKeepsPendingForAStagedImage delivers config to an image that was staged
// after the pending config was stored, as a rollback does. The pending config stays.
func TestApplyConfigStagedKeepsPendingForAStagedImage(t *testing.T) {
	s, _ := stagedServer(t, fixtureSchemas(t))
	if err := slot.Write(slot.Pending(s.Loader.Slots), slot.Stored{Delivered: parseConfig(t, baseConfig), Version: "p1"}); err != nil {
		t.Fatal(err)
	}
	next := strings.Replace(baseConfig, "name: first", "name: second", 1)
	if err := sendStaged(s, next); err != nil {
		t.Fatal(err)
	}
	if v := slotVersion(t, s, stagedImage); v != hashOf(t, next) {
		t.Errorf("staged version = %q, want the delivered config's", v)
	}
	if v := pendingVersion(t, s); v != "p1" {
		t.Errorf("pending version = %q, want it kept", v)
	}
}

// TestStageConfigTakesThePendingConfig checks an upgrade that sends no config. The new image's slot
// gets the pending config, not the running one. The pending config is kept until the image is
// staged, and the result says that the image took it.
func TestStageConfigTakesThePendingConfig(t *testing.T) {
	s, _ := configServer(t)
	next := strings.Replace(baseConfig, "name: first", "name: second", 1)
	p := sendPending(t, s, next)
	c, err := s.stageConfig(context.Background(), imageWith(t, s, fixtureSchemas(t), ""), "/nix/store/x", "metal", newImage, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := staged(t, s); got.Version != hashOf(t, next) {
		t.Errorf("staged version = %q, want the pending config's", got.Version)
	}
	if v := pendingVersion(t, s); v != p.Version {
		t.Errorf("pending version = %q before the image is staged, want %s kept", v, p.Version)
	}
	if c.from != fromPending || c.pending != p.Version {
		t.Errorf("staged config from %v, pending %q; want the pending config %s taken", c.from, c.pending, p.Version)
	}
}

// TestStageConfigOverridesThePendingConfig checks an upgrade that sends its own config, which goes
// to the new image's slot. The pending config is kept until the image is staged, and the result
// says that the upgrade replaced it.
func TestStageConfigOverridesThePendingConfig(t *testing.T) {
	s, _ := configServer(t)
	p := sendPending(t, s, strings.Replace(baseConfig, "name: first", "name: second", 1))
	next := strings.Replace(baseConfig, "name: first", "name: third", 1)
	c, err := s.stageConfig(context.Background(), imageWith(t, s, fixtureSchemas(t), ""), "/nix/store/x", "metal", newImage, next, "")
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := staged(t, s); got.Version != hashOf(t, next) {
		t.Errorf("staged version = %q, want the delivered config's", got.Version)
	}
	if v := pendingVersion(t, s); v != p.Version {
		t.Errorf("pending version = %q before the image is staged, want %s kept", v, p.Version)
	}
	if c.from != fromUpgrade || c.pending != p.Version {
		t.Errorf("staged config from %v, pending %q; want the pending config %s replaced", c.from, c.pending, p.Version)
	}
}

// TestStageConfigKeepsARefusedPendingConfig checks that the upgrade fails if its image refuses the
// pending config. The config is kept, and the error has its version and the commands to replace or
// drop it. If the config adds an encrypted volume, the error says that an upgrade with config must
// carry the fallback secret.
func TestStageConfigKeepsARefusedPendingConfig(t *testing.T) {
	withoutDemo := fixtureSchemas(t)
	delete(withoutDemo, "demo.example.org_v1alpha1_Demo.json")
	for name, tc := range map[string]struct {
		schemas map[string][]byte
		config  string
		want    []string
	}{
		"an unknown kind":        {withoutDemo, baseConfig, []string{`does not accept kind "Demo"`, "chalkctl config apply --staged n1 replaces it, and chalkctl config discard n1 drops it"}},
		"a new encrypted volume": {fixtureSchemas(t), extraConfig("ext4"), []string{"no fallback secret was sent", "a pending config is kept without the fallback secret, so upgrade with the config from cluster files, which carries the secret and needs the admin role"}},
	} {
		t.Run(name, func(t *testing.T) {
			s, r := configServer(t)
			r.Rules = volumeRules(s)
			p := sendPending(t, s, tc.config)
			c, err := s.stageConfig(context.Background(), imageWith(t, s, tc.schemas, ""), "/nix/store/x", "metal", newImage, "", "")
			if err == nil || !strings.Contains(err.Error(), "the pending config "+p.Version+" does not suit the image: ") {
				t.Fatalf("err = %v, want the pending config named", err)
			}
			for _, w := range tc.want {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("err = %v, want it to say %q", err, w)
				}
			}
			if _, found := staged(t, s); found {
				t.Error("wrote the new image's slot")
			}
			if v := pendingVersion(t, s); v != p.Version {
				t.Errorf("pending version = %q, want it kept", v)
			}
			if c.pending != "" {
				t.Errorf("the refused upgrade notes the pending config %s as staged", c.pending)
			}
		})
	}
}

// upgradePending runs an upgrade of s to newImage as role, with the config cfg. The installation
// writes the image's slot and then returns fail. Afterwards it calls after, which may change what
// the node has. It returns the version written to the image's slot, the response's outcome for the
// pending config, and the upgrade's error.
func upgradePending(t *testing.T, s *Server, role pki.Role, cfg string, fail error, after func()) (string, *nodev1.PendingOutcome, error) {
	t.Helper()
	c := newCreds(t)
	// The upgrade removes the slots of images the ESP does not boot, including newImage's. The
	// version must therefore be read during the installation.
	var version string
	fakeImageSlots(t, s).install = func(ctx context.Context, _ upgrade.Header, config, secret string, _ bool, r io.Reader) (upgrade.Result, imageConfig, error) {
		io.Copy(io.Discard, r)
		wrote, err := s.stageConfig(ctx, imageWith(t, s, fixtureSchemas(t), ""), "/nix/store/x", "metal", newImage, config, secret)
		if err != nil {
			return upgrade.Result{}, imageConfig{}, err
		}
		got, _ := staged(t, s)
		version = got.Version
		if after != nil {
			after()
		}
		return upgrade.Result{Entry: "chalkos_2+3.efi"}, wrote, fail
	}
	conn := dial(t, serve(t, s, c, c.pool), c.clients[role])
	stream := openUpgrade(t, conn)
	header := &nodev1.UpgradeHeader{Image: &nodev1.ImageHeader{ImageId: "chalkos", RootHash: newImage}, Config: cfg}
	res, err := sendAll(t, stream, &nodev1.UpgradeRequest{Message: &nodev1.UpgradeRequest_Header{Header: header}})
	if err != nil {
		return version, nil, err
	}
	return version, res.Pending, nil
}

// TestUpgradeDropsThePendingConfig checks two upgrades. An operator's, without config, boots the
// image with the pending config an admin stored. An admin's, with config, replaces the pending
// config. Both remove it once the image is staged, and the response says which case it was.
func TestUpgradeDropsThePendingConfig(t *testing.T) {
	pending := strings.Replace(baseConfig, "name: first", "name: second", 1)
	carried := strings.Replace(baseConfig, "name: first", "name: third", 1)
	for _, tc := range []struct {
		name   string
		role   pki.Role
		config string
		want   string
		fate   nodev1.PendingFate
	}{
		{"an operator's", pki.RoleOperator, "", pending, nodev1.PendingFate_PENDING_FATE_TAKEN},
		{"an admin's with config", pki.RoleAdmin, carried, carried, nodev1.PendingFate_PENDING_FATE_REPLACED},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := configServer(t)
			p := sendPending(t, s, pending)
			version, outcome, err := upgradePending(t, s, tc.role, tc.config, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			if outcome.GetVersion() != p.Version || outcome.GetFate() != tc.fate {
				t.Errorf("pending outcome = %v, want %s %v", outcome, p.Version, tc.fate)
			}
			if version != hashOf(t, tc.want) {
				t.Errorf("staged version = %q, want %q", version, hashOf(t, tc.want))
			}
			if v := pendingVersion(t, s); v != "" {
				t.Errorf("pending config %s is kept", v)
			}
		})
	}
}

// TestUpgradeKeepsThePendingConfigWhenStagingFails checks that the pending config is kept if the
// image took it but was not staged, for example because writing its UKI failed.
func TestUpgradeKeepsThePendingConfigWhenStagingFails(t *testing.T) {
	s, _ := configServer(t)
	p := sendPending(t, s, strings.Replace(baseConfig, "name: first", "name: second", 1))
	if _, _, err := upgradePending(t, s, pki.RoleOperator, "", errors.New("write the UKI to the ESP: no space left on device"), nil); err == nil || !strings.Contains(err.Error(), "no space left on device") {
		t.Fatalf("upgrade = %v, want the staging's failure", err)
	}
	if v := pendingVersion(t, s); v != p.Version {
		t.Errorf("pending version = %q, want %s kept", v, p.Version)
	}
	if got := status(t, s).PendingConfig; got.GetVersion() != p.Version {
		t.Errorf("status names the pending config %v, want %s", got, p.Version)
	}
}

// TestUpgradeSettlesThePendingConfigWhenActivationFails checks that the pending config is removed
// once the image is staged, even if the activation then fails. The image stays staged with that
// config, and a later upgrade must not give it to another image.
func TestUpgradeSettlesThePendingConfigWhenActivationFails(t *testing.T) {
	s, _ := configServer(t)
	sendPending(t, s, strings.Replace(baseConfig, "name: first", "name: second", 1))
	unactivated := &upgrade.StagedError{Result: upgrade.Result{Entry: ".staged-chalkos_2.efi", Wrote: true}, Err: errors.New("rename the UKI: input/output error")}
	_, _, err := upgradePending(t, s, pki.RoleOperator, "", unactivated, nil)
	if connect.CodeOf(err) != connect.CodeInternal || !strings.Contains(err.Error(), "the image is staged as .staged-chalkos_2.efi, but its activation failed: rename the UKI: input/output error") {
		t.Fatalf("upgrade = %v, want the activation's failure, internal", err)
	}
	if v := pendingVersion(t, s); v != "" {
		t.Errorf("pending config %s is kept", v)
	}
	if got := status(t, s).PendingConfig; got != nil {
		t.Errorf("status names the pending config %v", got)
	}
}

// TestUpgradeSucceedsWhenThePendingConfigStays checks that an upgrade succeeds if its image is
// staged but the pending config cannot be removed. Status still shows the pending config.
func TestUpgradeSucceedsWhenThePendingConfigStays(t *testing.T) {
	s, _ := configServer(t)
	sendPending(t, s, strings.Replace(baseConfig, "name: first", "name: second", 1))
	// A directory in place of the pending config's link makes the removal fail.
	dir := slot.Pending(s.Loader.Slots)
	block := func() {
		if err := os.Remove(dir); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "version"), []byte("p9"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	_, outcome, err := upgradePending(t, s, pki.RoleOperator, "", nil, block)
	if err != nil {
		t.Fatalf("upgrade = %v, want it staged", err)
	}
	if outcome.GetFate() != nodev1.PendingFate_PENDING_FATE_KEPT {
		t.Errorf("pending outcome = %v, want it kept", outcome)
	}
	if got := status(t, s).PendingConfig; got.GetVersion() != "p9" {
		t.Errorf("status names the pending config %v, want p9", got)
	}
}

// TestApplyConfigDiscardPendingTakesStagedAlone checks that discard_pending is refused together
// with any delivery field other than staged, and that the pending config is then kept.
func TestApplyConfigDiscardPendingTakesStagedAlone(t *testing.T) {
	s, _ := configServer(t)
	p := sendPending(t, s, baseConfig)
	for name, req := range map[string]*nodev1.ApplyConfigRequest{
		"config":         {Config: baseConfig},
		"a dry run":      {DryRun: true},
		"a secret":       {FallbackSecret: secret},
		"materials":      {Materials: &nodev1.Materials{}},
		"a certificate":  {NodeCertificate: []byte("c")},
		"a key":          {NodeKey: []byte("k")},
		"trust":          {Trust: &nodev1.TrustBundle{}},
		"a trial":        {Try: durationpb.New(time.Minute)},
		"ignored units":  {IgnoreUnits: []string{"x.service"}},
		"without staged": {},
	} {
		t.Run(name, func(t *testing.T) {
			req.DiscardPending, req.Staged = true, name != "without staged"
			_, err := s.ApplyConfig(context.Background(), req)
			if codeOf(err) != connect.CodeInvalidArgument {
				t.Errorf("err = %v, want invalid argument", err)
			}
			if v := pendingVersion(t, s); v != p.Version {
				t.Errorf("pending version = %q, want %s kept", v, p.Version)
			}
		})
	}
}

// TestUpgradeAnswersAPendingConfigKept checks an upgrade that writes no config slot, because the
// node already runs the image. The response says that the pending config was kept.
func TestUpgradeAnswersAPendingConfigKept(t *testing.T) {
	s, _ := configServer(t)
	p := sendPending(t, s, baseConfig)
	fakeImageSlots(t, s).installs(upgrade.Result{AlreadyInstalled: true}, nil)
	c := newCreds(t)
	stream := openUpgrade(t, dial(t, serve(t, s, c, c.pool), c.clients[pki.RoleOperator]))
	header := &nodev1.UpgradeHeader{Image: &nodev1.ImageHeader{ImageId: "chalkos", RootHash: newImage}}
	res, err := sendAll(t, stream, &nodev1.UpgradeRequest{Message: &nodev1.UpgradeRequest_Header{Header: header}})
	if err != nil {
		t.Fatal(err)
	}
	if got := res.Pending; got.GetVersion() != p.Version || got.GetFate() != nodev1.PendingFate_PENDING_FATE_KEPT {
		t.Errorf("pending outcome = %v, want %s kept", got, p.Version)
	}
	if v := pendingVersion(t, s); v != p.Version {
		t.Errorf("pending version = %q, want %s kept", v, p.Version)
	}
}
