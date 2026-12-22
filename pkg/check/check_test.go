package check

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/chalkos-dev/chalkos/pkg/config"
	"github.com/chalkos-dev/chalkos/pkg/effects"
	"github.com/chalkos-dev/chalkos/pkg/outputs"
	"github.com/chalkos-dev/chalkos/pkg/rules"
)

// script writes an executable shell script of the commands and returns its path.
func script(t *testing.T, commands string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "script")
	if err := os.WriteFile(path, []byte("#!/bin/sh\nset -e\n"+commands+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

// testImage returns an image with testSchemas. Its output demo is rendered from the Demo documents
// by the script render. The effect demo follows that output, and the effect names follows the Demo
// kind.
func testImage(t *testing.T, render string) Image {
	t.Helper()
	s := testSchemas(t)
	set, err := rules.Compile(s)
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	return Image{
		Schemas:     s,
		Target:      config.Target{Platform: "metal"},
		ChangeRules: set,
		Effects: Effects{Defs: map[string]effects.Definition{
			"demo":  {Outputs: []string{"demo"}, Restart: []string{"demo.service"}},
			"names": {Kinds: []string{"Demo"}, Reload: []string{"names.service"}},
		}},
		Outputs: map[string]outputs.Definition{"demo": {
			Inputs: []string{"Demo"}, Render: []string{script(t, render)}, Dir: filepath.Join(root, "demo"),
			User: strconv.Itoa(os.Getuid()), Group: strconv.Itoa(os.Getgid()), Mode: "0644",
		}},
		Renderer: outputs.Renderer{Root: root, Run: outputs.Direct{}},
	}
}

// running returns the input for a node that runs base: its documents, with hashed Secrets, and the
// state to compare with, taken from a Run of base on img.
func running(t *testing.T, img Image, f rules.Facts) Input {
	t.Helper()
	res, err := Run(context.Background(), img, Input{Node: "n1", Delivered: config.Redact(parse(t, base)), Facts: fixed(f)})
	if err != nil {
		t.Fatal(err)
	}
	res.Staged.Discard()
	kinds, err := config.KindHashes(res.Documents, img.Schemas)
	if err != nil {
		t.Fatal(err)
	}
	return Input{Node: "n1", Old: res.Documents, Facts: fixed(f), Compare: []Comparison{{
		Documents: res.Documents, Facts: f, OldFacts: f, Outputs: res.Staged.States(), Kinds: kinds,
	}}}
}

// Run plans the outputs that a config changes and the effects that it fires, with the cause of
// each. The config that the node already runs changes nothing.
func TestRunPlansTheEffects(t *testing.T) {
	img := testImage(t, `cat > "$OUT/demo.json"`)
	in := running(t, img, &facts{})
	in.Delivered = config.Redact(parse(t, strings.Replace(base, "name: first", "name: second", 1)))
	res, err := Run(context.Background(), img, in)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Staged.Discard()
	want := Plan{Units: []PlannedUnit{
		{Name: "demo.service", ActiveAction: "restart", Effects: []string{"demo"}},
		{Name: "names.service", ActiveAction: "reload", Effects: []string{"names"}},
	}, Outputs: []string{"demo"}, Effects: []PlannedEffect{
		{Batch: 1, Name: "demo", FiredBy: []string{"output demo"}, Actions: []string{"restart demo.service"}},
		{Batch: 1, Name: "names", FiredBy: []string{"kind Demo"}, Actions: []string{"reload names.service"}},
	}}
	if !reflect.DeepEqual(res.Plan, want) {
		t.Errorf("plan = %+v, want %+v", res.Plan, want)
	}
	in.Delivered = config.Redact(parse(t, base))
	if res, err := Run(context.Background(), img, in); err != nil || len(res.Plan.Outputs) != 0 || len(res.Plan.Effects) != 0 {
		t.Errorf("the running config plans %+v: %v", res.Plan, err)
	}
}

// If an effect's rule cannot be evaluated, the effect is planned anyway and Run returns a warning,
// like a delivery.
func TestRunWarnsOfARuleItCannotEvaluate(t *testing.T) {
	img := testImage(t, `cat > "$OUT/demo.json"`)
	when, err := rules.CompileEffect("broken", `config["demo.example.org/v1alpha1"].Demo.missing.spec.name == "x"`)
	if err != nil {
		t.Fatal(err)
	}
	img.Effects.Defs["broken"] = effects.Definition{When: when.When, Restart: []string{"broken.service"}}
	img.Effects.Rules = []*rules.EffectRule{when}
	in := running(t, img, &facts{})
	in.Delivered = config.Redact(parse(t, base))
	res, err := Run(context.Background(), img, in)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Staged.Discard()
	want := Plan{Units: []PlannedUnit{{Name: "broken.service", ActiveAction: "restart", Effects: []string{"broken"}}}, Effects: []PlannedEffect{{Batch: 1, Name: "broken", FiredBy: []string{"rule"}, Actions: []string{"restart broken.service"}}}}
	if !reflect.DeepEqual(res.Plan, want) {
		t.Errorf("plan = %+v, want %+v", res.Plan, want)
	}
	if len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], "broken") || !strings.HasSuffix(res.Warnings[0], "taking the effect all the same") {
		t.Errorf("warnings = %q", res.Warnings)
	}
}

// A rotated Secret changes the state of the output whose documents reference it, though the
// output's files stay the same. Run only sees hashes of the values, and they must give the same
// state that the node computes from the values.
func TestRunPlansARotatedSecret(t *testing.T) {
	img := testImage(t, `cat > "$OUT/demo.json"`)
	in := running(t, img, &facts{})
	rotated := strings.Replace(base, "token: s3cret", "token: n3w", 1)
	in.Delivered = config.Redact(parse(t, rotated))
	res, err := Run(context.Background(), img, in)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Staged.Discard()
	if !slices.Equal(res.Plan.Outputs, []string{"demo"}) || len(res.Plan.Effects) != 2 {
		t.Errorf("plan = %+v", res.Plan)
	}
	live, err := outputs.Live(outputs.Definition{Inputs: []string{"Demo"}, Dir: t.TempDir()}, outputs.Input{Documents: config.Redact(parse(t, rotated)), Schemas: img.Schemas})
	if err != nil || live.Secrets != res.Staged.States()["demo"].Secrets {
		t.Errorf("the hashed input's Secrets state %q differs from the values' %q: %v", res.Staged.States()["demo"].Secrets, live.Secrets, err)
	}
}

// The renderers never see a Secret's value, and the documents that Run returns have its hash
// instead.
func TestRunReadsNoSecretValue(t *testing.T) {
	img := testImage(t, `cat > "$OUT/demo.json"`)
	res, err := Run(context.Background(), img, Input{Node: "n1", Delivered: config.Redact(parse(t, base)), Facts: fixed(&facts{})})
	if err != nil {
		t.Fatal(err)
	}
	defer res.Staged.Discard()
	sum := sha256.Sum256([]byte("s3cret"))
	docs := res.Documents.Documents()
	i := slices.IndexFunc(docs, func(d config.Document) bool { return d.IsSecret() })
	if i < 0 || docs[i].Object["spec"].(map[string]any)["data"].(map[string]any)["token"] != hex.EncodeToString(sum[:]) {
		t.Errorf("documents = %v", res.Documents)
	}
	if err := res.Staged.Swap(); err != nil {
		t.Fatal(err)
	}
	rendered, err := os.ReadFile(filepath.Join(img.Outputs["demo"].Dir, "demo.json"))
	if err != nil || strings.Contains(string(rendered), "s3cret") || !strings.Contains(string(rendered), `"name":"first"`) {
		t.Errorf("the renderer read %s: %v", rendered, err)
	}
}

// Run refuses a config at the right stage, with the same message as a delivery. If a rule reads a
// fact that cannot be loaded, the rules stage refuses the config.
func TestRunRefuses(t *testing.T) {
	for name, tc := range map[string]struct {
		render, next   string
		frozen, broken bool
		stage          Stage
		want           string
	}{
		"the set":      {`cat > "$OUT/demo.json"`, base + "---\napiVersion: demo.example.org/v1alpha1\nkind: Demo\nmetadata: {name: one}\nspec: {name: twice}\n", false, false, StageConfig, `two Demo documents named "one"`},
		"a rule":       {`cat > "$OUT/demo.json"`, strings.Replace(base, "name: first", "name: second", 1), true, false, StageRules, `the config is refused: Demo/one: spec.name: the name stays while the demo is frozen`},
		"a renderer":   {`exit 3`, base, false, false, StageOutputs, "output demo: its renderer failed (exit 3); see the node's journal"},
		"an unchanged": {`cat > "$OUT/demo.json"`, base, true, false, "", ""},
		"a fact":       {`cat > "$OUT/demo.json"`, strings.Replace(base, "name: first", "name: second", 1), false, true, StageRules, "cannot check: fact frozen: share.json is not JSON"},
	} {
		t.Run(name, func(t *testing.T) {
			img := testImage(t, `cat > "$OUT/demo.json"`)
			f := &facts{values: map[string]any{"frozen": tc.frozen}}
			in := running(t, img, f)
			if tc.broken {
				in.Facts = fixed(&facts{err: errors.New("share.json is not JSON")})
			}
			demo := img.Outputs["demo"]
			demo.Render = []string{script(t, tc.render)}
			img.Outputs["demo"] = demo
			in.Delivered = config.Redact(parse(t, tc.next))
			res, err := Run(context.Background(), img, in)
			var r *Refusal
			switch {
			case tc.stage == "" && err != nil:
				t.Fatalf("refused: %v", err)
			case tc.stage == "":
				res.Staged.Discard()
			case !errors.As(err, &r) || r.Stage != tc.stage || r.Message != tc.want:
				t.Errorf("err = %#v, want %s: %s", err, tc.stage, tc.want)
			}
		})
	}
}

// The validators run after the rules and before the renderers. The renderer here always fails, so a
// refusal by the validators stage shows that a refusing or failing validator stopped the check
// first. If the validator passes, the renderer's failure is reported.
func TestRunValidators(t *testing.T) {
	refuse := `echo '{"refusals": [{"kind": "Demo", "name": "one", "path": "spec.name", "message": "is taken"}]}'`
	for name, tc := range map[string]struct {
		validate string
		stage    Stage
		want     string
	}{
		"refuses": {refuse, StageValidators, "the config is refused: Demo/one: spec.name: is taken"},
		"fails":   {`exit 4`, StageValidators, "validator demo: its program failed (exit 4); see the node's journal"},
		"passes":  {`cat >/dev/null`, StageOutputs, "output demo: its renderer failed (exit 3); see the node's journal"},
	} {
		t.Run(name, func(t *testing.T) {
			img := testImage(t, `exit 3`)
			img.Validators = Programs{Defs: map[string]outputs.Validator{"demo": {Inputs: []string{"Demo"}, Program: []string{script(t, tc.validate)}}}, Render: img.Renderer}
			in := running(t, testImage(t, `cat > "$OUT/demo.json"`), &facts{})
			in.Delivered = config.Redact(parse(t, base))
			_, err := Run(context.Background(), img, in)
			if r, ok := errors.AsType[*Refusal](err); !ok || r.Stage != tc.stage || r.Message != tc.want {
				t.Errorf("err = %#v, want %s: %s", err, tc.stage, tc.want)
			}
		})
	}
}

// A fact is loaded only when a rule reads it. The rule on a Demo's name reads the fact frozen and
// only runs if the config still has the Demo.
func TestRunAsksForTheFactsRulesRead(t *testing.T) {
	img := testImage(t, `cat > "$OUT/demo.json"`)
	f := &facts{}
	in := running(t, img, f)
	for _, tc := range []struct {
		next  string
		asked bool
	}{{base, true}, {strings.SplitN(base, "---", 2)[0], false}} {
		f.asked = nil
		in.Delivered = config.Redact(parse(t, tc.next))
		res, err := Run(context.Background(), img, in)
		if err != nil {
			t.Fatal(err)
		}
		res.Staged.Discard()
		if slices.Contains(f.asked, "frozen") != tc.asked {
			t.Errorf("a config of %d documents asked for %v", in.Delivered.Len(), f.asked)
		}
	}
}

// A config refused by its rules or outputs still returns its translation, because callers mention
// its storage in the refusal. A config refused by the translation returns none.
func TestRunGivesTheTranslationWithARefusal(t *testing.T) {
	img := testImage(t, `exit 3`)
	in := running(t, testImage(t, `cat > "$OUT/demo.json"`), &facts{})
	in.Delivered = config.Redact(parse(t, base))
	res, err := Run(context.Background(), img, in)
	if r, ok := errors.AsType[*Refusal](err); !ok || r.Stage != StageOutputs || len(res.Identity) == 0 {
		t.Errorf("Run = %+v, %v; want an outputs refusal with the identity", res, err)
	}
	in.Delivered = config.Redact(parse(t, base+"---\napiVersion: demo.example.org/v1alpha1\nkind: Demo\nmetadata: {name: one}\nspec: {name: twice}\n"))
	if res, err := Run(context.Background(), img, in); err == nil || res.Identity != nil {
		t.Errorf("Run = %+v, %v; want a refusal without the identity", res, err)
	}
}

// fixed returns the same facts for every config.
func fixed(f rules.Facts) func(next, old config.Redacted) rules.Facts {
	return func(config.Redacted, config.Redacted) rules.Facts { return f }
}

// The rule of a storage kind compares the system disk's var volume with the one recorded in STATE,
// which it reads from the fact recorded.
func TestRunChecksStorageRules(t *testing.T) {
	img := testImage(t, `cat > "$OUT/demo.json"`)
	in := running(t, img, &facts{})
	recorded := map[string]any{"volumes": map[string]any{"var": map[string]any{"format": "xfs", "encryption": "none"}}}
	in.Facts = fixed(&facts{values: map[string]any{"recorded": recorded}})
	in.Delivered = config.Redact(parse(t, base))
	res, err := Run(context.Background(), img, in)
	if r, ok := errors.AsType[*Refusal](err); !ok || r.Stage != StageRules || !strings.Contains(r.Message, "format ext4 instead of xfs") || len(res.Identity) == 0 {
		t.Errorf("Run = %+v, %v; want a refusal of the system disk by its rules", res, err)
	}
}

// Run fills in the image's defaults in the old config before it compares. The old Demo leaves out
// its mode, so its mode is the default, and a rule that forbids changes refuses another one. The
// facts also get the old config with the defaults. Documents of a kind that the image does not
// accept are dropped from the old config, as in chalkctl's check.
func TestRunFillsInTheImagesDefaultsOfTheOldConfig(t *testing.T) {
	img := testImage(t, `cat > "$OUT/demo.json"`)
	img.Schemas = schemasWith(t, `"mode": { "enum": ["fast", "safe"], "default": "safe" }`, `"mode": { "enum": ["fast", "safe"], "default": "safe", "x-chalkos-rules": [{"rule": "self == oldSelf", "message": "the mode stays"}] }`)
	set, err := rules.Compile(img.Schemas)
	if err != nil {
		t.Fatal(err)
	}
	img.ChangeRules = set
	old := config.Redact(parse(t, base+"---\napiVersion: gone.example.org/v1\nkind: Gone\nmetadata: {name: x}\nspec: {}\n"))
	var seen config.Redacted
	in := Input{Node: "n1", Old: old, Facts: func(_, old config.Redacted) rules.Facts { seen = old; return &facts{} }}
	in.Delivered = config.Redact(parse(t, strings.Replace(base, "name: first,", "name: first, mode: fast,", 1)))
	if _, err := Run(context.Background(), img, in); err == nil || !strings.Contains(err.Error(), "the mode stays") {
		t.Errorf("a Demo that leaves its default mode = %v, want the rule's refusal", err)
	}
	if seen.Len() != 3 {
		t.Fatalf("the facts saw %d old documents, want the 3 the image accepts", seen.Len())
	}
	for _, d := range seen.Documents() {
		if d.Kind == "Demo" && d.Object["spec"].(map[string]any)["mode"] != "safe" {
			t.Errorf("the facts saw the old Demo %v, want its default mode", d.Object)
		}
	}
	in.Delivered = config.Redact(parse(t, strings.Replace(base, "name: first,", "name: first, mode: safe,", 1)))
	res, err := Run(context.Background(), img, in)
	if err != nil {
		t.Fatalf("a Demo that names its default mode = %v", err)
	}
	res.Staged.Discard()
}

// Run refuses an input without facts, because its rules may need them.
func TestRunRequiresFacts(t *testing.T) {
	if _, err := Run(context.Background(), testImage(t, `true`), Input{Node: "n1", Delivered: config.Redact(parse(t, base))}); err == nil {
		t.Error("Run without facts passed")
	}
}

// RunTranslated runs the later stages on documents that Image.CheckRedacted has checked, and
// returns no identity. The set here has no SystemDisk, so it could not be translated for a node.
// CheckRedacted refuses a bad set at the same stage as the translation.
func TestRunTranslated(t *testing.T) {
	img := testImage(t, `cat > "$OUT/demo.json"`)
	docs, err := img.CheckRedacted(config.Redact(parse(t, demo)))
	if err != nil {
		t.Fatal(err)
	}
	res, err := RunTranslated(context.Background(), img, Input{Node: "n1", Facts: fixed(&facts{})}, docs)
	if err != nil {
		t.Fatalf("RunTranslated = %v", err)
	}
	defer res.Staged.Discard()
	if res.Identity != nil || res.Documents.Len() != 2 || len(res.Staged.States()) != 1 {
		t.Errorf("RunTranslated = %+v, want the two documents, the output demo and no identity", res)
	}
	if _, err := RunTranslated(context.Background(), img, Input{Node: "n1"}, docs); err == nil {
		t.Error("RunTranslated without facts passed")
	}
	if _, err := img.CheckRedacted(config.Redact(parse(t, strings.Replace(demo, "kind: Demo", "kind: Demon", 1)))); !isStage(err, StageConfig) {
		t.Errorf("CheckRedacted of an unknown kind = %v, want a refusal of the config", err)
	}
}

// isStage reports whether err is a refusal by the stage.
func isStage(err error, stage Stage) bool {
	r, ok := errors.AsType[*Refusal](err)
	return ok && r.Stage == stage
}
