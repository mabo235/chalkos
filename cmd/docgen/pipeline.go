package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"

	nodecheck "github.com/chalkos-dev/chalkos/pkg/check"
	"github.com/chalkos-dev/chalkos/pkg/config"
	"github.com/chalkos-dev/chalkos/pkg/contract"
	"github.com/chalkos-dev/chalkos/pkg/effects"
	"github.com/chalkos-dev/chalkos/pkg/outputs"
	"github.com/chalkos-dev/chalkos/pkg/rules"
	"github.com/chalkos-dev/chalkos/pkg/tool"
)

// The delivery simulator of the course's chapter on the config pipeline. Its reader chooses what a
// chalkctl config apply to one node carries, and sees the stage that stops the delivery and what
// the node keeps. docgen writes the states as JSON, and the page's script only walks them.
//
// The image is the one of examples/extensions and the node is its server1. Every delivery passes
// Run of pkg/check, the stages a node runs, with the image's own schemas, rules, renderers and
// checks, so the refusals, the config versions and the plans are a node's. The effects of a
// delivery that passed run through effects.Schedule.Apply.
//
// Three things are stand-ins, because only a node has them: the fact of the rack survey, a
// renderer that fails, and systemctl, which restarts the units.

const (
	pipelineNodeName = "server1"
	// pipelineSurvey is where the rack survey found the node, as the node's file says.
	pipelineSurvey = "rack-a/u12"
	// pipelineUnit is the unit the figure shows.
	pipelineUnit  = "hardware-info.service"
	pipelineAgain = "Deliver the same files again"
	// What a refusal says after its own text. %[1]s is the version of the config the node runs.
	pipelineKept = " The node keeps config %[1]s, its rendered files and its running units."
	// What a delivery of the same files says after one whose effects failed. chalkctl sends nothing
	// to a node that runs the config already, unless the config's activation did not finish.
	pipelineRetried = "chalkctl finds that the node runs this config and that its activation did not finish, so it delivers the set again. The slot already holds the config, and the rendered files are the same. The effects compare with the baseline, the state from before the delivery that failed, so the effect is due again. This time the restart succeeds, and chalkd removes the baseline."
)

// pipelineCase is one delivery the reader can choose. old is replaced by new, once, in the node's
// file. failOutput is an output whose renderer fails, and failUnit a unit that does not restart.
// stage is the stage that must refuse the delivery, or empty. says describes what happened, with
// %[1]s for the version of the config the node ran and %[2]s for the delivered one.
type pipelineCase struct {
	id, label, title     string
	old, new             string
	failOutput, failUnit string
	stage                nodecheck.Stage
	says                 string
}

var pipelineCases = []pipelineCase{
	{id: "applied", label: "Change the asset tag", title: "Applied", old: "assetTag: HL-0001", new: "assetTag: HL-0042",
		says: "Every check passed. chalkd wrote config %[2]s to the slot in one rename, published the documents and swapped in the rendered files. The files of the output hardware changed, so its effect restarted the unit that reads them."},
	{id: "misspelled", label: "Misspell a field", title: "Refused by the schemas", old: "model: SYS-E300-9D", new: "modle: SYS-E300-9D", stage: nodecheck.StageConfig,
		says: "The image's schemas know no field of that name. chalkctl checks the documents against the schemas of the node's image before it sends anything, so this delivery never leaves the workstation. chalkd makes the same check when a set arrives." + pipelineKept},
	{id: "moved", label: "Move the rack", title: "Refused by a change rule", old: "location: " + pipelineSurvey, new: "location: rack-b/u03", stage: nodecheck.StageRules,
		says: "The rule of the Rack's location reads the fact rackSurvey, which only the node has. chalkctl cannot evaluate it and sends the delivery. chalkd evaluates every rule before it changes anything, and this one refuses." + pipelineKept},
	{id: "renderer", label: "A renderer fails", title: "Refused by an output", old: "assetTag: HL-0001", new: "assetTag: HL-0042", failOutput: "hardware", stage: nodecheck.StageOutputs,
		says: "The documents passed the schemas, the rules and the validators. chalkd rendered every output into the staging directory, and the renderer of the output hardware failed. chalkd discards the staged files of every output." + pipelineKept},
	{id: "restart", label: "A restart fails", title: "Applied, and an effect failed", old: "assetTag: HL-0001", new: "assetTag: HL-0042", failUnit: pipelineUnit,
		says: "Every check passed, so chalkd wrote config %[2]s to the slot, published the documents and the rendered files and took the effects. The restart failed. The delivery is applied all the same: a reboot boots the new config, and the error names what is left to do. chalkd keeps the baseline, the state from before this delivery."},
}

// pipelineFacts are the node's facts: the rack survey's result, and null for the others, which a
// rule reads as unknown.
type pipelineFacts struct{}

func (pipelineFacts) Fact(name string) (any, error) {
	if name == "rackSurvey" {
		return map[string]any{"location": pipelineSurvey}, nil
	}
	return nil, nil
}

// pipelinePrograms runs the image's renderers and checks, except the renderer of the output fail,
// which exits with status 1. A program's $OUT is a directory named after its output.
type pipelinePrograms struct {
	run  outputs.Runner
	fail string
}

func (p pipelinePrograms) Run(ctx context.Context, prog outputs.Program) ([]byte, error) {
	if p.fail != "" && prog.Write && strings.HasPrefix(filepath.Base(prog.Out), p.fail+".") {
		return nil, &outputs.ProgramError{Status: "exit 1"}
	}
	return p.run.Run(ctx, prog)
}

// pipelineSystemctl stands in for systemctl: every unit is active, and every command succeeds but
// the restart of the unit fail.
type pipelineSystemctl struct{ fail string }

func (s pipelineSystemctl) Exec(_ context.Context, c tool.Cmd) ([]byte, error) {
	switch {
	case c.Name == "systemctl" && len(c.Args) > 0 && c.Args[0] == "show":
		return []byte("active\n"), nil
	case s.fail != "" && c.Name == "systemctl" && strings.HasSuffix(c.Args[0], "restart") && c.Args[len(c.Args)-1] == s.fail:
		return nil, &tool.Error{Command: c.String(), Code: 1, Stderr: "Job for " + s.fail + " failed because the control process exited with error code."}
	}
	return nil, nil
}

// pipelineNode is the node between two deliveries: the files of the config it runs, the config with
// its defaults and its version, what the figure says of its unit, and what the effects of the next
// delivery compare with. That is the node's own state, or its state from before a delivery that
// failed part way. baseline is the version of the config the node ran then, and empty while chalkd
// keeps no baseline.
type pipelineNode struct {
	text, version, unit string
	docs                config.Redacted
	compare             []nodecheck.Comparison
	baseline            string
}

// pipelineRun is what one delivery did. stage is the stage that refused it, or empty. A delivery
// that passed has the plan of its effects, the units they restarted and the error of those that
// failed.
type pipelineRun struct {
	stage     nodecheck.Stage
	message   string
	version   string
	plan      nodecheck.Plan
	restarted []string
	failed    error
}

// pipelineImage is the image of the contract in dir, as chalkd builds it, with run running its
// programs below root.
func pipelineImage(dir, root string, run outputs.Runner) (nodecheck.Image, error) {
	c, err := contract.Load(dir)
	if err != nil {
		return nodecheck.Image{}, err
	}
	set, err := c.Rules()
	if err != nil {
		return nodecheck.Image{}, err
	}
	when, err := c.EffectRules()
	if err != nil {
		return nodecheck.Image{}, err
	}
	render := outputs.Renderer{Root: root, Run: run, KeepOwner: true}
	return nodecheck.Image{
		Schemas: c.Schemas, Target: config.Target{Platform: "metal"}, ChangeRules: set,
		Effects:    nodecheck.Effects{Defs: c.Effects, Rules: when},
		Validators: nodecheck.Programs{Defs: c.Validators, Render: render},
		Outputs:    c.Outputs, Renderer: render,
	}, nil
}

// deliver delivers text to the node n and returns the node after it. A refused delivery leaves the
// node as it was. A delivery whose effects fail leaves what the effects compared with, as chalkd
// keeps the baseline.
func (n pipelineNode) deliver(img nodecheck.Image, text string, fail pipelineCase) (pipelineNode, pipelineRun, error) {
	ctx := context.Background()
	docs, err := config.Parse(strings.NewReader(text))
	if err != nil {
		return n, pipelineRun{}, err
	}
	run := pipelineRun{}
	if run.version, err = config.Hash(docs); err != nil {
		return n, run, err
	}
	img.Renderer.Run = pipelinePrograms{run: img.Renderer.Run, fail: fail.failOutput}
	facts := pipelineFacts{}
	res, err := nodecheck.Run(ctx, img, nodecheck.Input{
		Node: pipelineNodeName, Delivered: config.Redact(docs), Old: n.docs, Compare: n.compare,
		Facts: func(config.Redacted, config.Redacted) rules.Facts { return facts },
	})
	if r, ok := errors.AsType[*nodecheck.Refusal](err); ok {
		run.stage, run.message = r.Stage, r.Message
		return n, run, nil
	}
	if err != nil {
		return n, run, err
	}
	defer res.Staged.Discard()
	run.plan = res.Plan
	due := make([]string, len(res.Plan.Effects))
	for i, e := range res.Plan.Effects {
		due[i] = e.Name
	}
	schedule, err := effects.PlanSchedule(img.Effects.Defs, due)
	if err != nil {
		return n, run, err
	}
	run.restarted, run.failed = schedule.Apply(ctx, pipelineSystemctl{fail: fail.failUnit}, img.Effects.Defs, nil, nil)
	kinds, err := config.KindHashes(res.Documents, img.Schemas)
	if err != nil {
		return n, run, err
	}
	next := pipelineNode{text: text, docs: res.Documents, version: run.version, unit: cmp.Or(n.unit, "started with config "+short(run.version))}
	if run.failed != nil {
		run.message = run.failed.Error()
		next.unit, next.compare, next.baseline = "failed to restart", n.compare, cmp.Or(n.baseline, n.version)
		return next, run, nil
	}
	if slices.Contains(run.restarted, pipelineUnit) {
		next.unit = "restarted with config " + short(run.version)
	}
	next.compare = []nodecheck.Comparison{{Documents: res.Documents, Facts: facts, OldFacts: facts, Outputs: res.Staged.States(), Kinds: kinds}}
	return next, run, nil
}

// short is the start of a config's version, as long as chalkos prints the start of a root hash.
func short(version string) string { return version[:12] }

// view is the node n in the figure of the pipeline,
// docs/how-it-works/course/figures/delivery-pipeline.svg, between two deliveries.
func (n pipelineNode) view() simState {
	s := simState{Lit: []string{}, Set: map[string]string{}, Actions: []simAction{}, Text: map[string]string{
		"slot-note": "config " + short(n.version),
		"live-note": "the files of config " + short(n.version),
		"unit-note": n.unit,
	}}
	if n.baseline != "" {
		s.Set["baseline"] = "written"
		s.Text["baseline-note"] = "the state of config " + short(n.baseline)
	}
	return s
}

// view is the figure after the delivery run, which left the node after.
func (run pipelineRun) view(after pipelineNode) simState {
	s := after.view()
	s.Status = run.message
	parts := []string{"schemas", "rules", "validators", "render"}
	for i, stage := range []nodecheck.Stage{nodecheck.StageConfig, nodecheck.StageRules, nodecheck.StageValidators, nodecheck.StageOutputs} {
		if stage == run.stage {
			s.Set[parts[i]] = "refused"
			s.Lit = append(s.Lit, parts[i])
			break
		}
		s.Set[parts[i]] = "trusted"
	}
	if run.stage != "" {
		// What else the refusal is about: the files chalkctl checks first, the facts the rules read,
		// the staged files that chalkd discards.
		also := map[nodecheck.Stage][]string{nodecheck.StageConfig: {"chalkctl", "documents"}, nodecheck.StageRules: {"facts"}, nodecheck.StageOutputs: {"staging"}}
		s.Lit = append(s.Lit, also[run.stage]...)
		if run.stage == nodecheck.StageOutputs {
			s.Text["staging-note"] = "discarded"
		}
		return s
	}
	s.Set["slot"], s.Set["live"] = "active", "active"
	s.Text["slot-note"] += ", written"
	s.Text["staging-note"], s.Text["effects-note"] = "swapped in", "none due"
	s.Lit = append(s.Lit, "slot", "live")
	if len(run.plan.Effects) > 0 {
		var due []string
		for _, e := range run.plan.Effects {
			due = append(due, fmt.Sprintf("%s (%s)", e.Name, strings.Join(e.FiredBy, ", ")))
		}
		s.Text["effects-note"] = strings.Join(due, ", ")
		s.Set["effects"], s.Set["unit"] = "trusted", "active"
		s.Lit = append(s.Lit, "effects", "unit")
	}
	if run.failed != nil {
		s.Set["effects"], s.Set["unit"] = "refused", "bad"
		s.Lit = append(s.Lit, "baseline")
		return s
	}
	// chalkctl prints a line for each unit the effects restarted.
	var lines []string
	for _, unit := range run.restarted {
		lines = append(lines, "restarted "+unit)
	}
	s.Status = strings.Join(lines, "\n")
	return s
}

// pipelineGraph returns the simulator's states for the image whose contract is in the directory
// image and the node whose config file is nodeFile. run runs the image's programs.
func pipelineGraph(image, nodeFile string, run outputs.Runner) (simGraph, error) {
	// The packages log what a node's journal gets, such as the renderer that fails here on purpose.
	defer log.SetOutput(log.Writer())
	log.SetOutput(io.Discard)
	root, err := os.MkdirTemp("", "docgen-pipeline")
	if err != nil {
		return simGraph{}, err
	}
	defer os.RemoveAll(root)
	img, err := pipelineImage(image, root, run)
	if err != nil {
		return simGraph{}, err
	}
	file, err := os.ReadFile(nodeFile)
	if err != nil {
		return simGraph{}, err
	}
	// The node runs the file's config: an install delivers it without a config to compare with.
	start, first, err := pipelineNode{}.deliver(img, string(file), pipelineCase{})
	if err != nil {
		return simGraph{}, err
	}
	if first.stage != "" || first.failed != nil {
		return simGraph{}, fmt.Errorf("%s: the image refuses the node's config: %s", nodeFile, first.message)
	}
	g := simGraph{Start: "running", States: map[string]simState{}}
	running := start.view()
	running.Title = "The node runs its config"
	running.Says = fmt.Sprintf("%s runs config %s, the documents of its file. The rack survey found the node at %s. Choose what the next chalkctl config apply carries.", pipelineNodeName, short(start.version), pipelineSurvey)
	for _, c := range pipelineCases {
		if !strings.Contains(start.text, c.old) {
			return simGraph{}, fmt.Errorf("%s has no %q for the delivery %q to change", nodeFile, c.old, c.label)
		}
		text := strings.Replace(start.text, c.old, c.new, 1)
		after, did, err := start.deliver(img, text, c)
		if err != nil {
			return simGraph{}, fmt.Errorf("the delivery %q: %w", c.label, err)
		}
		// What the case says holds only for the outcome it was written for.
		if did.stage != c.stage || (did.failed != nil) != (c.failUnit != "") {
			return simGraph{}, fmt.Errorf("the delivery %q ended at the stage %q with %q, and not as its text says", c.label, did.stage, did.message)
		}
		s := did.view(after)
		s.Title = c.title
		running.Actions = append(running.Actions, simAction{Label: c.label, To: c.id, Says: fmt.Sprintf(c.says, short(start.version), short(did.version))})
		if did.failed != nil {
			again, redid, err := after.deliver(img, text, pipelineCase{})
			if err != nil {
				return simGraph{}, fmt.Errorf("the delivery %q, sent again: %w", c.label, err)
			}
			if redid.stage != "" || redid.failed != nil || len(redid.restarted) == 0 {
				return simGraph{}, fmt.Errorf("the delivery %q, sent again, restarted %v: %s", c.label, redid.restarted, redid.message)
			}
			r := redid.view(again)
			r.Title = "Delivered again"
			g.States[c.id+"-again"] = r
			s.Actions = append(s.Actions, simAction{Label: pipelineAgain, To: c.id + "-again", Says: pipelineRetried})
		}
		g.States[c.id] = s
	}
	g.States[g.Start] = running
	return g, nil
}

// writePipeline writes the delivery simulator's states to out as JSON.
func writePipeline(out, image, nodeFile string) error {
	g, err := pipelineGraph(image, nodeFile, outputs.Direct{})
	if err != nil {
		return err
	}
	return writeSim(out, g)
}
