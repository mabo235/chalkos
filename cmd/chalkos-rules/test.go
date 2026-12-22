package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/chalkos-dev/chalkos/pkg/check"
	"github.com/chalkos-dev/chalkos/pkg/config"
	"github.com/chalkos-dev/chalkos/pkg/contract"
	"github.com/chalkos-dev/chalkos/pkg/facts"
	"github.com/chalkos-dev/chalkos/pkg/jsonfile"
	"github.com/chalkos-dev/chalkos/pkg/outputs"
	"github.com/chalkos-dev/chalkos/pkg/refusals"
	"github.com/chalkos-dev/chalkos/pkg/rules"
)

// testFile is tests.json: the image's tests by name.
type testFile struct {
	Tests map[string]testCase `json:"tests"`
}

// testCase is a test as chalkos.tests declares it. Before and OldFacts are the config and the facts
// before a change. Outputs are the directories of the expected files, by output. Refusals are
// always checked: null expects the config to be accepted. Effects are the names of the effects due,
// and are not checked when null.
type testCase struct {
	Config   string             `json:"config"`
	Before   string             `json:"before"`
	Node     string             `json:"node"`
	Facts    map[string]any     `json:"facts"`
	OldFacts map[string]any     `json:"oldFacts"`
	Outputs  map[string]string  `json:"outputs"`
	Refusals []refusals.Refusal `json:"refusals"`
	Effects  *[]string          `json:"effects"`
}

// givenFacts are a test's facts, which a rule reads as facts.<name>. A fact the test does not set
// is null.
type givenFacts map[string]any

func (f givenFacts) Fact(name string) (any, error) { return f[name], nil }

// factsOf returns a function that gives the facts f to every rule of a check.
func factsOf(f map[string]any) func(_, _ config.Redacted) rules.Facts {
	return func(_, _ config.Redacted) rules.Facts { return givenFacts(f) }
}

// storeHash matches the hash of a store path. Golden files have eeee… in its place, so they stay
// the same when a dependency changes.
var storeHash = regexp.MustCompile(`/nix/store/[0-9a-df-np-sv-z]{32}-`)

const normalisedStore = "/nix/store/eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee-"

// reservedNames are files the runner itself writes to OUT, so no test may have one of these names.
var reservedNames = []string{"summary.txt", "failures", "goldens.tsv"}

// runTests runs the tests of the file testsPath against image and writes the results below out, as
// usage describes. A failing test is not an error. It returns an error only if it cannot read the
// image or the tests, or cannot write the results.
func runTests(image, testsPath, out string) error {
	c, err := contract.Load(image)
	if err != nil {
		return err
	}
	set, err := c.Rules()
	if err != nil {
		return err
	}
	effectRules, err := c.EffectRules()
	if err != nil {
		return err
	}
	data, err := os.ReadFile(testsPath)
	if err != nil {
		return err
	}
	var tf testFile
	if err := jsonfile.DecodeStrict(data, &tf); err != nil {
		return fmt.Errorf("%s: %w", testsPath, err)
	}
	for name := range tf.Tests {
		if name == "" || name == "." || name == ".." || strings.ContainsRune(name, '/') || slices.Contains(reservedNames, name) || strings.ContainsFunc(name, unicode.IsControl) {
			return fmt.Errorf("%s: the test %q is no name of a directory of its own", testsPath, name)
		}
	}
	platform, err := os.ReadFile(filepath.Join(image, "platform"))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	root, err := os.MkdirTemp("", "chalkos-tests-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(root)
	// The build runs the programs without a sandbox and does not change the files' owner.
	render := outputs.Renderer{Root: root, Run: outputs.Direct{}, KeepOwner: true}
	r := tester{
		img: check.Image{
			Schemas: c.Schemas, ChangeRules: set,
			Effects:    check.Effects{Defs: c.Effects, Rules: effectRules},
			Validators: check.Programs{Defs: c.Validators, Render: render},
			Outputs:    c.Outputs, Renderer: render,
			Target: config.Target{Platform: string(platform)},
		},
		facts: c.Facts,
	}
	if err := os.MkdirAll(out, 0o755); err != nil {
		return err
	}
	var summary, failures, goldens strings.Builder
	for _, name := range slices.Sorted(maps.Keys(tf.Tests)) {
		got, err := r.run(context.Background(), filepath.Join(out, name), tf.Tests[name])
		if err != nil {
			return fmt.Errorf("test %s: %w", name, err)
		}
		if len(got.problems) == 0 {
			fmt.Fprintf(&summary, "PASS %s\n", name)
		}
		for _, p := range got.problems {
			line := fmt.Sprintf("FAIL %s: %s\n", name, p)
			summary.WriteString(line)
			failures.WriteString(line)
		}
		for _, w := range got.warnings {
			fmt.Fprintf(&summary, "WARN %s: %s\n", name, w)
		}
		for _, o := range got.goldens {
			fmt.Fprintf(&goldens, "%s\t%s\t%s\t%s\n", name, o, tf.Tests[name].Outputs[o], filepath.Join(name, "outputs", o))
		}
	}
	for file, text := range map[string]string{"summary.txt": summary.String(), "failures": failures.String(), "goldens.tsv": goldens.String()} {
		if err := os.WriteFile(filepath.Join(out, file), []byte(text), 0o644); err != nil {
			return err
		}
	}
	return nil
}

// tester runs tests against the image img. facts are the facts the image declares; a test may only
// set these.
type tester struct {
	img   check.Image
	facts map[string]facts.Definition
}

// testResult is the result of a test: its problems in the order the summary lists them, the outputs
// that differ from their golden files, and the warnings of the check.
type testResult struct {
	problems []string
	goldens  []string
	warnings []string
}

// run runs tc and writes the results below dir. It returns an error only if it cannot process the
// result files.
func (t tester) run(ctx context.Context, dir string, tc testCase) (testResult, error) {
	var r testResult
	for _, given := range []struct {
		field string
		facts map[string]any
	}{{"facts", tc.Facts}, {"oldFacts", tc.OldFacts}} {
		for _, name := range slices.Sorted(maps.Keys(given.facts)) {
			if _, ok := t.facts[name]; !ok {
				r.problems = append(r.problems, fmt.Sprintf("%s names %s, which the image does not declare; it declares %s", given.field, name, declared(t.facts)))
			}
		}
	}
	docs, err := readConfig(tc.Config)
	if err != nil {
		r.problems = append(r.problems, "the check failed: "+err.Error())
		return r, nil
	}
	in := check.Input{Node: tc.Node, Delivered: docs, Facts: factsOf(tc.Facts)}
	if tc.Before != "" {
		cmp, before, problem := t.before(ctx, tc)
		if problem != "" {
			r.problems = append(r.problems, problem)
			return r, nil
		}
		in.Old, in.Compare = before, []check.Comparison{cmp}
	}
	res, runErr := t.check(ctx, in)
	got, err := refusalsOf(runErr)
	if err != nil {
		r.problems = append(r.problems, "the check failed: "+err.Error())
		return r, nil
	}
	rendered := map[string]bool{}
	if res.Staged != nil {
		defer res.Staged.Discard()
		for name, staged := range res.Staged.Dirs() {
			if err := copyNormalised(staged, filepath.Join(dir, "outputs", name)); err != nil {
				return r, fmt.Errorf("output %s: %w", name, err)
			}
			rendered[name] = true
		}
	}
	effects := []string{}
	for _, e := range res.Plan.Effects {
		effects = append(effects, e.Name)
	}
	slices.Sort(effects)
	// The summary and the warnings file have one line per warning.
	for _, w := range res.Warnings {
		r.warnings = append(r.warnings, strings.ReplaceAll(w, "\n", " "))
	}
	if err := writeJSON(filepath.Join(dir, "refusals.json"), got); err != nil {
		return r, err
	}
	if err := writeJSON(filepath.Join(dir, "effects.json"), effects); err != nil {
		return r, err
	}
	if len(r.warnings) > 0 {
		if err := os.WriteFile(filepath.Join(dir, "warnings"), []byte(strings.Join(r.warnings, "\n")+"\n"), 0o644); err != nil {
			return r, err
		}
	}
	for _, o := range slices.Sorted(maps.Keys(tc.Outputs)) {
		switch {
		case !rendered[o] && len(got) > 0:
			r.problems = append(r.problems, fmt.Sprintf("output %s rendered nothing; the config was refused", o))
		case !rendered[o]:
			r.problems = append(r.problems, fmt.Sprintf("output %s rendered nothing; the image declares no output %s", o, o))
		default:
			same, irregular, err := sameFiles(tc.Outputs[o], filepath.Join(dir, "outputs", o))
			if err != nil {
				return r, fmt.Errorf("output %s: %w", o, err)
			}
			switch {
			case irregular != "":
				// Copying the rendered files over the golden ones would not fix this, so
				// goldens.tsv does not list the output.
				r.problems = append(r.problems, fmt.Sprintf("output %s: its golden files hold %s, which is no regular file", o, irregular))
			case !same:
				r.problems = append(r.problems, fmt.Sprintf("output %s differs from its golden files", o))
				r.goldens = append(r.goldens, o)
			}
		}
	}
	want := tc.Refusals
	if want == nil {
		want = []refusals.Refusal{}
	}
	if !slices.Equal(want, got) {
		r.problems = append(r.problems, fmt.Sprintf("refusals differ: expected %s, got %s", compact(want), compact(got)))
	}
	if tc.Effects != nil && !slices.Equal(*tc.Effects, effects) {
		r.problems = append(r.problems, fmt.Sprintf("effects differ: expected %s, got %s", compact(*tc.Effects), compact(effects)))
	}
	return r, nil
}

// before checks the config from before tc's change with the old facts. It returns the comparison
// for the effects and the old documents as delivered. The string is the problem if that config is
// refused or its check failed.
func (t tester) before(ctx context.Context, tc testCase) (check.Comparison, config.Redacted, string) {
	fail := func(problem string) (check.Comparison, config.Redacted, string) {
		return check.Comparison{}, config.Redacted{}, problem
	}
	before, err := readConfig(tc.Before)
	if err != nil {
		return fail("the check of before failed: " + err.Error())
	}
	prev, err := t.check(ctx, check.Input{Node: tc.Node, Delivered: before, Facts: factsOf(tc.OldFacts)})
	if _, refused := errors.AsType[*check.Refusal](err); refused {
		return fail("before is refused: " + err.Error())
	}
	if err != nil {
		return fail("the check of before failed: " + err.Error())
	}
	defer prev.Staged.Discard()
	kinds, err := config.KindHashes(prev.Documents, t.img.Schemas)
	if err != nil {
		return fail("the check of before failed: " + err.Error())
	}
	return check.Comparison{
		Documents: prev.Documents, Facts: givenFacts(tc.Facts), OldFacts: givenFacts(tc.OldFacts),
		Outputs: prev.Staged.States(), Kinds: kinds,
	}, before, ""
}

// check does the same as check.Run but skips the translation into the node's identity, which
// chalkctl validate checks. A test's config therefore only needs the documents the test is about.
func (t tester) check(ctx context.Context, in check.Input) (check.Result, error) {
	docs, err := t.img.CheckRedacted(in.Delivered)
	if err != nil {
		return check.Result{}, err
	}
	return check.RunTranslated(ctx, t.img, in, docs)
}

// readConfig reads the documents of the YAML or JSON file at path and redacts them, as a delivery
// to a node does.
func readConfig(path string) (config.Redacted, error) {
	f, err := os.Open(path)
	if err != nil {
		return config.Redacted{}, err
	}
	defer f.Close()
	docs, err := config.Parse(f)
	if err != nil {
		return config.Redacted{}, fmt.Errorf("%s: %w", path, err)
	}
	return config.Redact(docs), nil
}

// refusalsOf returns the refusals in err, an error of tester.check, without duplicates and in the
// order chalkctl prints them. A failure without refusals becomes a refusal with only its message.
// An error that is not a *check.Refusal is returned as it is.
func refusalsOf(err error) ([]refusals.Refusal, error) {
	got := []refusals.Refusal{}
	if err == nil {
		return got, nil
	}
	r, ok := errors.AsType[*check.Refusal](err)
	if !ok {
		return nil, err
	}
	add := func(rs ...refusals.Refusal) {
		for _, x := range rs {
			if !slices.Contains(got, x) {
				got = append(got, x)
			}
		}
	}
	switch {
	case r.Stage == check.StageRules && len(r.Failures) > 0:
		for _, f := range r.Failures {
			add(f.Refusal)
		}
	case (r.Stage == check.StageValidators || r.Stage == check.StageOutputs) && len(r.Failed) > 0:
		// List the refusals first and then the other failures, in the same order as
		// outputs.Message. The programs' standard error is in the log of the run.
		for _, f := range r.Failed {
			add(f.Refusals...)
		}
		for _, f := range r.Failed {
			if len(f.Refusals) == 0 {
				add(refusals.Refusal{Message: f.OffNode()})
			}
		}
	default:
		add(refusals.Refusal{Message: r.Message})
	}
	return got, nil
}

// copyNormalised copies the files below from to to, with mode 0644 and each store path's hash
// replaced; see storeHash. A renderer wrote the files, so all of them are regular.
func copyNormalised(from, to string) error {
	return filepath.WalkDir(from, func(path string, e fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(from, path)
		target := filepath.Join(to, rel)
		if e.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(target, storeHash.ReplaceAll(data, []byte(normalisedStore)), 0o644)
	})
}

// sameFiles reports whether golden and got have the same files, by relative path, with the same
// content. A missing directory counts as empty. If either contains anything but directories and
// regular files, such as a link, they differ. irregular is the relative path of the first such file
// in golden.
func sameFiles(golden, got string) (same bool, irregular string, err error) {
	fa, irregular, err := filesOf(golden)
	if err != nil || irregular != "" {
		return false, irregular, err
	}
	fb, other, err := filesOf(got)
	if err != nil {
		return false, "", err
	}
	return other == "" && maps.EqualFunc(fa, fb, bytes.Equal), "", nil
}

// filesOf returns the contents of the regular files below dir by relative path. The string is the
// first file in lexical order that is neither a directory nor a regular file, or empty.
func filesOf(dir string) (map[string][]byte, string, error) {
	files := map[string][]byte{}
	irregular := ""
	err := filepath.WalkDir(dir, func(path string, e fs.DirEntry, err error) error {
		if errors.Is(err, fs.ErrNotExist) && path == dir {
			return filepath.SkipDir
		}
		if err != nil || e.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(dir, path)
		if !e.Type().IsRegular() {
			if irregular == "" {
				irregular = rel
			}
			return nil
		}
		files[rel], err = os.ReadFile(path)
		return err
	})
	return files, irregular, err
}

// writeJSON writes v to path as compact JSON with a trailing newline.
func writeJSON(path string, v any) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, []byte(compact(v)+"\n"), 0o644)
}

// compact returns v as compact JSON.
func compact(v any) string {
	data, err := json.Marshal(v)
	if err != nil {
		// Refusals and effect names only contain strings, so this cannot fail.
		panic(err)
	}
	return string(data)
}
