package chalkd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"connectrpc.com/connect/v2"

	nodev1 "github.com/chalkos-dev/chalkos/pkg/api/node/v1"
	"github.com/chalkos-dev/chalkos/pkg/check"
	"github.com/chalkos-dev/chalkos/pkg/config"
	"github.com/chalkos-dev/chalkos/pkg/config/slot"
	"github.com/chalkos-dev/chalkos/pkg/contract"
	"github.com/chalkos-dev/chalkos/pkg/install"
	"github.com/chalkos-dev/chalkos/pkg/outputs"
	"github.com/chalkos-dev/chalkos/pkg/reason"
	"github.com/chalkos-dev/chalkos/pkg/rules"
)

// vetoes is a validator program that refuses a Demo named second. It writes the documents it read
// to standard error, which only goes to the journal.
const vetoes = `docs=$(cat)
echo "read $docs" >&2
case $docs in
*'"name":"second"'*) echo '{"refusals": [{"kind": "Demo", "name": "one", "path": "spec.name", "message": "the name is vetoed"}]}' ;;
esac`

// writeValidators declares the image's validators at the test server's path. Each one reads the
// Demo documents and runs the given shell commands.
func writeValidators(t *testing.T, s *Server, programs map[string]string) {
	t.Helper()
	defs := map[string]outputs.Validator{}
	for name, commands := range programs {
		defs[name] = outputs.Validator{Inputs: []string{"Demo"}, Program: []string{shellScript(t, commands)}}
	}
	data, err := json.Marshal(defs)
	if err != nil {
		t.Fatal(err)
	}
	writeContract(t, s, contract.ValidatorsFile, string(data))
}

// Validators run after the rules and before the renderers. If one refuses the config or fails, the
// delivery is refused before it changes anything, and so is a dry run. The error has the same form
// as a renderer's. The program's standard error only goes to the journal. A refusal has the reason
// CONFIG_REFUSED, and a program that fails gives no reason.
func TestApplyConfigRefusesByAValidator(t *testing.T) {
	for name, tc := range map[string]struct {
		program, want string
		reason        reason.Reason
	}{
		"a refusal": {vetoes, "the config is refused: Demo/one: spec.name: the name is vetoed", reason.ConfigRefused},
		"a failure": {`echo "read $(cat)" >&2; exit 2`, "validator veto: its program failed (exit 2); see the node's journal", reason.Reason{}},
	} {
		t.Run(name, func(t *testing.T) {
			s, r := configServer(t)
			writeValidators(t, s, map[string]string{"veto": tc.program})
			// The renderer would fail too, but the validator refuses first.
			writeOutputs(t, s, map[string]outputs.Definition{"demo": demoOutput(t, s, `exit 3`, "")})
			var logged bytes.Buffer
			log.SetOutput(&logged)
			t.Cleanup(func() { log.SetOutput(os.Stderr) })
			next := strings.Replace(baseConfig, "name: first", "name: second", 1)
			_, dryErr := dryRun(s, next)
			_, err := sendConfig(s, next)
			for _, err := range []error{dryErr, err} {
				if codeOf(err) != connect.CodeFailedPrecondition || reasonOf(err) != tc.reason || !strings.HasSuffix(err.Error(), tc.want) || strings.Contains(err.Error(), "read ") {
					t.Errorf("err = %v, want %q", err, tc.want)
				}
			}
			if tc.program != vetoes && !strings.Contains(logged.String(), "validator veto: its program") {
				t.Errorf("the journal lacks the failure: %s", logged.String())
			}
			if v, _ := slot.Version(slotOf(t, s)); v != hashOf(t, baseConfig) || len(r.Calls) != 0 {
				t.Errorf("stored %s, ran %v", v, r.Calls)
			}
			if st, err := outputs.ReadStatus(s.Loader.Render.Root); err != nil || st["demo"].Error != "" {
				t.Errorf("the renderers ran: status = %+v, %v", st, err)
			}
			if _, err := os.Stat(filepath.Join(s.Loader.Render.Root, ".validating")); !os.IsNotExist(err) {
				t.Errorf("the validators' directory stays: %v", err)
			}
		})
	}
}

// If the validator passes, the renderers and effects run as usual. A delivery without config does
// not run the validators, because the node keeps its documents. The test uses a validator that
// would fail.
func TestApplyConfigPassesAValidator(t *testing.T) {
	s, _ := configServer(t)
	writeValidators(t, s, map[string]string{"veto": vetoes})
	resp, err := sendConfig(s, strings.Replace(baseConfig, "name: first", "name: third", 1))
	if err != nil || len(resp.RestartedUnits) != 1 {
		t.Fatalf("the delivery: %v, %v", resp, err)
	}
	writeValidators(t, s, map[string]string{"veto": `exit 2`})
	if _, err := s.ApplyConfig(context.Background(), &nodev1.ApplyConfigRequest{Trust: withClusterCAs(s, s.Certificate.ClusterCA())}); err != nil {
		t.Errorf("a delivery without config ran the validators: %v", err)
	}
}

// When a validator refuses a delivery, the error is the same as when the image's checker refuses
// that config on the same image, at the validators' stage.
func TestApplyConfigRefusesByAValidatorAsTheChecker(t *testing.T) {
	s, _ := configServer(t)
	writeValidators(t, s, map[string]string{"veto": vetoes})
	c := s.Loader.Contract
	next := strings.Replace(baseConfig, "name: first", "name: second", 1)
	docs, err := config.Parse(strings.NewReader(next))
	if err != nil {
		t.Fatal(err)
	}
	img := check.Image{Schemas: c.Schemas, Target: config.Target{Platform: "metal"}, ChangeRules: mustRules(t, c), Validators: check.Programs{Defs: c.Validators, Render: s.Loader.Render}, Renderer: s.Loader.Render}
	_, checked := check.Run(context.Background(), img, check.Input{Node: "n1", Delivered: config.Redact(docs), Facts: func(_, _ config.Redacted) rules.Facts { return nil }})
	r, ok := errors.AsType[*check.Refusal](checked)
	if !ok || r.Stage != check.StageValidators {
		t.Fatalf("check.Run: %v", checked)
	}
	_, delivered := sendConfig(s, next)
	if ce, ok := rpcErr(delivered); !ok || ce.Message() != r.Message {
		t.Errorf("the delivery is refused with %v, check.Run with %q", delivered, r.Message)
	}
}

// An install in place runs the running image's validators before it installs anything. If a program
// fails without a refusal, the error has no reason, because it may pass next time.
func TestInstallInPlaceRunsTheValidators(t *testing.T) {
	s, _ := newTestServer(t, maintenance, vda)
	writeSchemas(t, s)
	writeValidators(t, s, map[string]string{"veto": `exit 2`})
	installed := false
	s.InPlace = func(context.Context, install.Request, []byte) error { installed = true; return nil }
	h := header(t, &nodev1.InstallHeader_InPlace{InPlace: &nodev1.InPlace{}})
	h.Config = baseConfig
	err := sendInstall(t, s, h, nil)
	if installed || connect.CodeOf(err) != connect.CodeFailedPrecondition || !reasonOf(err).IsZero() || !strings.Contains(err.Error(), "validator veto: its program failed (exit 2)") {
		t.Errorf("install: %v, installed %v", err, installed)
	}
}
