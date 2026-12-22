package sdk

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/chalkos-dev/chalkos/pkg/check"
	"github.com/chalkos-dev/chalkos/pkg/config"
	"github.com/chalkos-dev/chalkos/pkg/rules"
)

// CheckReport describes offline validation only. It never certifies node readiness. SchemaDigest
// identifies the schema files, including change rules, and not the full image.
type CheckReport struct {
	Image        string        `json:"image,omitempty"`
	Platform     string        `json:"platform,omitempty"`
	SchemaDigest string        `json:"schemaDigest,omitempty"`
	Checks       []CheckResult `json:"checks"`
	StagedBoot   []string      `json:"stagedBoot"`
}

// CheckResult is the result of one stage, or a rule that needs live inputs. It never contains
// document values, expressions or diagnostic messages.
type CheckResult struct {
	Check  string `json:"check"`
	Status string `json:"status"`
	Reason string `json:"reason,omitempty"`
	Kind   string `json:"kind,omitempty"`
	Path   string `json:"path,omitempty"`
}

// CheckWithReport runs Check once and also reports the stages it reached, even on failure. A stage
// that is missing from the report was never reached.
func CheckWithReport(ctx context.Context, c Contract, node string, docs []config.Document) (Delivery, CheckReport, error) {
	r := CheckReport{Image: c.Name, Platform: c.Platform, StagedBoot: []string{"outputs", "effects", "readiness"}}
	if c.Image.Schemas != nil {
		// JSON output is deterministic here: encoding/json sorts string keys and encodes file bytes
		// losslessly.
		b, _ := json.Marshal(c.Image.Schemas.Files())
		r.SchemaDigest = fmt.Sprintf("sha256:%x", sha256.Sum256(b))
	}
	d, err := checkConfig(ctx, c, node, docs, &r)
	r.Checks = append(r.Checks,
		CheckResult{Check: "extensionValidators", Status: "unavailable", Reason: "IMAGE_PROGRAMS"},
		CheckResult{Check: "outputs", Status: "unavailable", Reason: "IMAGE_PROGRAMS"},
		CheckResult{Check: "effects", Status: "unavailable", Reason: "NODE_STATE"},
	)
	return d, r, err
}

func (r *CheckReport) record(stage string, err error) {
	if r == nil {
		return
	}
	result := CheckResult{Check: stage, Status: "passed"}
	var refusal *check.Refusal
	switch {
	case err == nil:
	case !errors.As(err, &refusal):
		result.Status, result.Reason = "failed", "CHECK_FAILED"
	case !refusal.Lasting():
		result.Status, result.Reason = "unavailable", "EVALUATION_ERROR"
	default:
		result.Status, result.Reason = "failed", "CONFIG_REFUSED"
		start := len(r.Checks)
		for _, f := range refusal.Failures {
			result.Kind, result.Path = f.Kind, f.Path
			r.Checks = append(r.Checks, result)
		}
		for _, f := range refusal.Failed {
			for _, v := range f.Refusals {
				result.Kind, result.Path = v.Kind, v.Path
				r.Checks = append(r.Checks, result)
			}
		}
		if len(r.Checks) > start {
			return
		}
	}
	r.Checks = append(r.Checks, result)
}

func (r *CheckReport) validators(img check.Image, err error) {
	if linked, ok := img.Validators.(check.Linked); ok && len(linked) == 0 {
		r.Checks = append(r.Checks, CheckResult{Check: "linkedValidators", Status: "inapplicable", Reason: "NONE_LINKED"})
		return
	}
	r.record("linkedValidators", err)
}

func (r *CheckReport) rules(set *rules.Set, docs config.Redacted, err error) {
	next := docs.Documents()
	local := false
	for _, p := range set.Programs {
		if !p.Applies(next) {
			continue
		}
		result := CheckResult{Check: "rule", Kind: p.Kind.Kind, Path: strings.Join(p.Path, "."), Status: "unavailable"}
		if p.ReadsHistory {
			result.Reason = "PREVIOUS_CONFIG"
			r.Checks = append(r.Checks, result)
		}
		if len(p.Facts) > 0 {
			result.Reason = "RUNTIME_FACTS"
			r.Checks = append(r.Checks, result)
		} else if !p.Transition {
			local = true
		}
	}
	if !local && err == nil {
		r.Checks = append(r.Checks, CheckResult{Check: "offlineRules", Status: "inapplicable", Reason: "NO_LOCAL_RULES"})
		return
	}
	r.record("offlineRules", err)
}
