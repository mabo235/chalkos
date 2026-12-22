package chalkd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"connectrpc.com/connect/v2"

	checkv1 "github.com/chalkos-dev/chalkos/pkg/api/check/v1"
	nodev1 "github.com/chalkos-dev/chalkos/pkg/api/node/v1"
	"github.com/chalkos-dev/chalkos/pkg/check"
	"github.com/chalkos-dev/chalkos/pkg/imagecheck"
	"github.com/chalkos-dev/chalkos/pkg/outputs"
	"github.com/chalkos-dev/chalkos/pkg/storage"
	"github.com/chalkos-dev/chalkos/pkg/upgrade"
)

// recording runs the checker with run and records the input of each run.
type recording struct {
	run    imagecheck.Runner
	inputs []*checkv1.Input
	// answer can change the result if set.
	answer func(*checkv1.Result)
}

func (r *recording) Run(ctx context.Context, img imagecheck.Image, in *checkv1.Input, f imagecheck.Facts) (*checkv1.Result, error) {
	r.inputs = append(r.inputs, in)
	res, err := r.run.Run(ctx, img, in, f)
	if err == nil && r.answer != nil {
		r.answer(res)
	}
	return res, err
}

// withOutputs declares the outputs defs in the outputs.json of the image of st.
func withOutputs(t *testing.T, st dirStore, defs map[string]outputs.Definition) {
	t.Helper()
	data, err := json.Marshal(defs)
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(string(st), "nix/store/x/etc/chalkos/outputs.json"), string(data))
}

// An upgrade's config is checked with the new image's renderers, which the running image does not
// have. If a renderer fails on a Demo, the config is refused and the slot is not written.
func TestStageConfigRunsTheImagesRenderers(t *testing.T) {
	s, _ := configServer(t)
	st := imageWith(t, s, fixtureSchemas(t), "")
	demo := demoOutput(t, s, `grep -q second && exit 5; cat > "$OUT/demo.json"`, "")
	demo.Dir = "/run/chalkos/outputs/demo"
	withOutputs(t, st, map[string]outputs.Definition{"demo": demo})
	next := strings.Replace(baseConfig, "name: first", "name: second", 1)
	_, err := s.stageConfig(context.Background(), st, "/nix/store/x", "metal", newImage, next, "")
	if err == nil || err.Error() != "output demo: its renderer failed (exit 5); see the node's journal" {
		t.Errorf("err = %v, want the image's renderer's refusal", err)
	}
	if _, found := staged(t, s); found {
		t.Error("wrote the image's slot")
	}
	if _, err := s.stageConfig(context.Background(), st, "/nix/store/x", "metal", newImage, baseConfig, ""); err != nil {
		t.Errorf("a Demo the renderer takes: %v", err)
	}
}

// The checker gets both the delivered and the running config with hashed secret values. The slot
// keeps the delivered values.
func TestImageCheckGetsNoSecretValue(t *testing.T) {
	s, _ := configServer(t)
	rec := &recording{run: s.CheckImage}
	s.CheckImage = rec
	if _, err := s.stageConfig(context.Background(), imageWith(t, s, fixtureSchemas(t), ""), "/nix/store/x", "metal", newImage, strings.Replace(baseConfig, "s3cret", "n3w", 1), ""); err != nil {
		t.Fatal(err)
	}
	if len(rec.inputs) != 1 || len(rec.inputs[0].GetDelivered()) != 3 || len(rec.inputs[0].GetOld()) != 3 {
		t.Fatalf("inputs = %v", rec.inputs)
	}
	for _, d := range append(rec.inputs[0].GetDelivered(), rec.inputs[0].GetOld()...) {
		if strings.Contains(d, "s3cret") || strings.Contains(d, "n3w") {
			t.Errorf("the checker got a secret value: %s", d)
		}
	}
	got, _ := staged(t, s)
	for _, d := range got.Documents {
		if d.IsSecret() && d.Object["spec"].(map[string]any)["data"].(map[string]any)["token"] != "n3w" {
			t.Errorf("the slot keeps %v, want the delivered value", d.Object)
		}
	}
}

// The checker gets the running slot's documents as they were delivered, without the running image's
// defaults, such as the Demo's mode. The checking image fills in its own.
func TestImageCheckComparesWithTheRunningConfigAsDelivered(t *testing.T) {
	s, _ := configServer(t)
	rec := &recording{run: s.CheckImage}
	s.CheckImage = rec
	if _, err := s.stageConfig(context.Background(), imageWith(t, s, fixtureSchemas(t), ""), "/nix/store/x", "metal", newImage, "", ""); err != nil {
		t.Fatal(err)
	}
	_, running, _, _ := s.runningSlot()
	for _, d := range running.Documents {
		if d.Kind == "Demo" && d.Object["spec"].(map[string]any)["mode"] != "safe" {
			t.Fatalf("the running slot's Demo %v lacks the default mode", d.Object)
		}
	}
	if len(rec.inputs) != 1 || len(rec.inputs[0].GetOld()) != 3 {
		t.Fatalf("inputs = %v", rec.inputs)
	}
	for _, d := range rec.inputs[0].GetOld() {
		if strings.Contains(d, `"mode"`) {
			t.Errorf("the checker got the old document %s, with the running image's default mode", d)
		}
	}
}

// A result is refused if its documents have other secret values than the delivered ones.
func TestImageCheckRefuses(t *testing.T) {
	s, _ := configServer(t)
	s.CheckImage = &recording{run: s.CheckImage, answer: func(res *checkv1.Result) {
		for i, d := range res.Documents {
			res.Documents[i] = strings.Replace(d, `"token":"`, `"token":"0`, 1)
		}
	}}
	_, err := s.stageConfig(context.Background(), imageWith(t, s, fixtureSchemas(t), ""), "/nix/store/x", "metal", newImage, baseConfig, "")
	if err == nil || !strings.Contains(err.Error(), `the image's checker gave back other documents than it got: Secret "demo" holds other secret values than were delivered`) {
		t.Errorf("other secret values: %v", err)
	}
	if _, found := staged(t, s); found {
		t.Error("wrote the image's slot")
	}
}

// The checker gets the facts the image declares, loaded by chalkd. An override replaces the node's
// value.
func TestStagedFacts(t *testing.T) {
	s, _ := configServer(t)
	st := imageWith(t, s, nil, "")
	probe := filepath.Join(t.TempDir(), "probe.json")
	write(t, probe, `"image"`)
	write(t, filepath.Join(string(st), "nix/store/x/etc/chalkos/facts.json"), `{"probe": {"file": "`+probe+`"}, "recorded": {"file": "/nonexistent"}}`)
	section := storage.Section{Fallback: "recovery-key"}
	f, err := s.stagedFacts(context.Background(), st, "/nix/store/x", imageCheck{recorded: &section})
	if err != nil {
		t.Fatal(err)
	}
	if v, err := f.Fact("probe", nil); err != nil || v != "image" {
		t.Errorf("probe = %v, %v", v, err)
	}
	if v, err := f.Fact("recorded", nil); err != nil || v.(map[string]any)["fallback"] != "recovery-key" {
		t.Errorf("recorded = %v, %v; want the override", v, err)
	}
	if v, err := f.Fact("materials", nil); err != nil || v != nil {
		t.Errorf("share = %v, %v; want null, as the image declares none", v, err)
	}
}

// A dry run for the staged image has that image check the config. It plans the versions and storage
// changes, but changes neither the machine nor the staged slot.
func TestApplyConfigStagedDryRun(t *testing.T) {
	s, r := stagedServer(t, fixtureSchemas(t))
	r.Rules = volumeRules(s)
	resp, err := s.ApplyConfig(context.Background(), &nodev1.ApplyConfigRequest{Config: extraConfig("ext4"), Staged: true, DryRun: true, FallbackSecret: secret})
	if err != nil {
		t.Fatal(err)
	}
	if p := resp.GetPlan(); p.GetVersion() != hashOf(t, extraConfig("ext4")) || p.GetReplaces() != hashOf(t, baseConfig) || len(p.GetOutputs()) != 0 || len(p.GetEffects()) != 0 {
		t.Errorf("plan = %v", p)
	}
	if c := resp.GetChanges(); len(c) != 1 || c[0].GetVolume() != "extra" {
		t.Errorf("changes = %v, want the new volume", c)
	}
	if v := slotVersion(t, s, stagedImage); v != hashOf(t, baseConfig) {
		t.Errorf("staged version = %q, want it unchanged", v)
	}
	if changed := withoutChecks(r.Calls); len(changed) != 0 {
		t.Errorf("a dry run ran %v", changed)
	}
	// The dry run is refused in the same way as a delivery.
	_, err = s.ApplyConfig(context.Background(), &nodev1.ApplyConfigRequest{Config: strings.Replace(baseConfig, "{disk: {path: /dev/vda}}", "{disk: {path: /dev/vda}, var: {size: 1G}}", 1), Staged: true, DryRun: true})
	if codeOf(err) != connect.CodeFailedPrecondition || !strings.Contains(err.Error(), "only a reinstall of") {
		t.Errorf("err = %v", err)
	}
}

// The warnings of the staged image's check are in the response to config apply --staged, including
// a dry run.
func TestApplyConfigStagedWarns(t *testing.T) {
	s, _ := stagedServer(t, fixtureSchemas(t))
	s.CheckImage = &recording{run: s.CheckImage, answer: func(res *checkv1.Result) { res.Warnings = []string{"effect demo: cannot evaluate"} }}
	for _, dryRun := range []bool{true, false} {
		resp, err := s.ApplyConfig(context.Background(), &nodev1.ApplyConfigRequest{Config: baseConfig, Staged: true, DryRun: dryRun})
		if err != nil || !slices.Equal(resp.GetWarnings(), []string{"effect demo: cannot evaluate"}) {
			t.Errorf("dry run %v: warnings = %v, %v", dryRun, resp.GetWarnings(), err)
		}
	}
}

// unfinished is an image checker that does not finish, as when the client disconnects.
type unfinished struct{}

func (unfinished) Run(ctx context.Context, _ imagecheck.Image, _ *checkv1.Input, _ imagecheck.Facts) (*checkv1.Result, error) {
	return nil, fmt.Errorf("the image's checker did not finish: %w", context.Canceled)
}

// If the image refuses the config or the config does not parse, an upgrade's check returns an
// upgrade.CheckError. That retires an image that is already staged. If the checker could not check
// or did not finish, the error is a different one and the image is kept.
func TestOnlyARefusalIsACheckError(t *testing.T) {
	s, _ := configServer(t)
	st := imageWith(t, s, fixtureSchemas(t), "")
	stage := func(text string) error {
		_, err := s.stageConfig(context.Background(), st, "/nix/store/x", "metal", newImage, text, "")
		return checkError(err)
	}
	if _, ok := errors.AsType[*upgrade.CheckError](stage("kind: [")); !ok {
		t.Errorf("config that does not parse: %v, want a CheckError", stage("kind: ["))
	}
	run := s.CheckImage
	s.CheckImage = &recording{run: run, answer: func(res *checkv1.Result) {
		res.Refusal = &checkv1.Refusal{Stage: string(check.StageRules), Message: "the rules refuse it"}
	}}
	if err := stage(baseConfig); err == nil {
		t.Error("the image's refusal: no error")
	} else if _, ok := errors.AsType[*upgrade.CheckError](err); !ok {
		t.Errorf("the image's refusal: %v, want a CheckError", err)
	}
	// This checker could not check, for example because it cannot build its system.
	s.CheckImage = &recording{run: run, answer: func(res *checkv1.Result) {
		res.Reset()
		res.Error = "build the image's system: no such file"
	}}
	if err := stage(baseConfig); err == nil || !strings.Contains(err.Error(), "the image cannot check config") {
		t.Errorf("a checker that could not check: %v, want its error", err)
	} else if _, ok := errors.AsType[*upgrade.CheckError](err); ok {
		t.Errorf("a checker that could not check: %v, a CheckError", err)
	}
	s.CheckImage = unfinished{}
	err := stage(baseConfig)
	if _, ok := errors.AsType[*upgrade.CheckError](err); ok || !errors.Is(err, context.Canceled) {
		t.Errorf("a checker that did not finish: %v, want its failure without a CheckError", err)
	}
	if _, found := staged(t, s); found {
		t.Error("wrote the image's slot")
	}
}
