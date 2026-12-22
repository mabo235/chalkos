package orchestration

import (
	"encoding/json"
	"errors"
	"fmt"

	"cel.dev/cel-go/common/types"
)

// Plan is the answer of a descriptor's plan hook: the stages of a run, in order.
type Plan struct {
	Stages []Stage `json:"stages"`
}

// RestStage is the stage the engine adds after a plan's stages, for nodes that none of them
// changes. A plan must not use this name.
const RestStage = "rest"

// The values of Stage.Image.
const (
	ImageRunning = "running"
	ImageDesired = "desired"
)

// Stage is a stage of a plan. The nodes for which Select is true get Config and Image, once
// Requires is true. They go in the waves of Order, or of the descriptor's order if it is empty. A
// stage is skipped if Done is already true before it starts.
//
// Select is CEL of PlaceStage. Requires and Done are CEL of PlaceStageRule. All three read Versions
// as stage.versions.
type Stage struct {
	Name     string         `json:"name"`
	Select   string         `json:"select"`
	Order    []Wave         `json:"order,omitempty"`
	Config   *StageConfig   `json:"config,omitempty"`
	Image    string         `json:"image"`
	Requires string         `json:"requires,omitempty"`
	Done     string         `json:"done,omitempty"`
	Versions map[string]any `json:"versions,omitempty"`
}

// StageConfig is the config a stage gives its nodes. It is either the desired documents, written
// "desired", or merge patches on each node's running documents, written {"patches": […]}.
type StageConfig struct {
	Desired bool
	Patches []StagePatch
}

// StagePatch is an RFC 7386 merge patch on the running document with this kind and name.
type StagePatch struct {
	Kind  string         `json:"kind"`
	Name  string         `json:"name"`
	Patch map[string]any `json:"patch"`
}

// MarshalJSON writes "desired" or {"patches": […]}.
func (c StageConfig) MarshalJSON() ([]byte, error) {
	if c.Desired {
		return json.Marshal("desired")
	}
	return json.Marshal(map[string][]StagePatch{"patches": c.Patches})
}

// UnmarshalJSON reads "desired" or {"patches": […]}.
func (c *StageConfig) UnmarshalJSON(data []byte) error {
	var s string
	if err := json.Unmarshal(data, &s); err == nil {
		if s != "desired" {
			return fmt.Errorf("config: %q; it is \"desired\" or {\"patches\": […]}", s)
		}
		*c = StageConfig{Desired: true}
		return nil
	}
	var m struct {
		Patches []StagePatch `json:"patches"`
	}
	if err := strict(data, &m); err != nil {
		return fmt.Errorf("config: %w", err)
	}
	if len(m.Patches) == 0 {
		return errors.New(`config: {"patches": […]} gives no patch`)
	}
	*c = StageConfig{Patches: m.Patches}
	return nil
}

// DecodePlan reads the facts of a plan hook. It refuses unknown fields and stages without a name, a
// select or an image. A stage name must be unique and must not be RestStage.
func DecodePlan(data []byte) (*Plan, error) {
	var p Plan
	if err := strict(data, &p); err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	for i, s := range p.Stages {
		switch {
		case s.Name == "":
			return nil, fmt.Errorf("stages[%d] has no name", i)
		case s.Name == RestStage:
			return nil, fmt.Errorf("stage %s: the engine names the stage after a plan's stages so", s.Name)
		case seen[s.Name]:
			return nil, fmt.Errorf("stage %s comes twice", s.Name)
		case s.Select == "":
			return nil, fmt.Errorf("stage %s selects no nodes", s.Name)
		case s.Image != ImageRunning && s.Image != ImageDesired:
			return nil, fmt.Errorf("stage %s: image %q; it is %q or %q", s.Name, s.Image, ImageRunning, ImageDesired)
		}
		if s.Config != nil {
			patched := map[[2]string]bool{}
			for _, p := range s.Config.Patches {
				k := [2]string{p.Kind, p.Name}
				if patched[k] {
					return nil, fmt.Errorf("stage %s patches %s %s twice", s.Name, p.Kind, p.Name)
				}
				patched[k] = true
			}
		}
		seen[s.Name] = true
	}
	return &p, nil
}

// CheckBool compiles the expression of place and refuses it if its type is not bool. An expression
// of dynamic type passes here, and Bool checks its value later.
func (c *Compiled) CheckBool(place Place, expr string) error {
	p, err := c.program(place, "", expr)
	if err != nil {
		return err
	}
	if out := p.out; !out.IsExactType(types.BoolType) && !out.IsExactType(types.DynType) {
		return fmt.Errorf("%s gives %s, not a bool", expr, out)
	}
	return nil
}
