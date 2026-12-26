package chalkd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect/v2"

	nodev1 "github.com/chalkos-dev/chalkos/pkg/api/node/v1"
	"github.com/chalkos-dev/chalkos/pkg/clustersecrets/secretstest"
	"github.com/chalkos-dev/chalkos/pkg/contract"
	"github.com/chalkos-dev/chalkos/pkg/materials"
	"github.com/chalkos-dev/chalkos/pkg/pki"
	"github.com/chalkos-dev/chalkos/pkg/testwait"
	"github.com/chalkos-dev/chalkos/pkg/tool"
	"github.com/chalkos-dev/chalkos/pkg/tool/tooltest"
)

// materialsServer returns configServer with an image that declares the materials of
// secretstest.Declarations. With grant, demo.service is granted the leaf client.
func materialsServer(t *testing.T, grant bool) (*Server, *tooltest.Runner) {
	t.Helper()
	s, r := configServer(t)
	d := secretstest.Declarations()
	if grant {
		d.GrantTo = map[string][]string{"demo.service": {"client"}}
	}
	declared, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	writeContract(t, s, contract.SecretsFile, string(declared))
	r.Calls = nil
	return s, r
}

// materialNamed returns the material in ms with this name.
func materialNamed(t *testing.T, ms *nodev1.Materials, name string) *nodev1.Material {
	t.Helper()
	i := slices.IndexFunc(ms.Materials, func(m *nodev1.Material) bool { return m.Name == name })
	if i < 0 {
		t.Fatalf("no material %s", name)
	}
	return ms.Materials[i]
}

// demoRestarted reports whether demo.service was restarted or try-restarted.
func demoRestarted(r *tooltest.Runner) bool {
	return slices.ContainsFunc(r.Calls, func(c string) bool {
		return strings.HasPrefix(c, "systemctl try-restart") && strings.Contains(c, "demo.service")
	})
}

// Delivered materials are stored on STATE and reported by status.
func TestApplyConfigDeliversMaterials(t *testing.T) {
	s, _ := materialsServer(t, false)
	ms := labMaterials(t, false, "n1")
	if _, err := s.ApplyConfig(context.Background(), &nodev1.ApplyConfigRequest{Materials: ms}); err != nil {
		t.Fatal(err)
	}
	index, err := materials.ReadIndex(materialsDir(s.Paths.StateDir))
	if err != nil || index.Materials["ca"].Digest != materials.Digest(ms.Materials[0]) {
		t.Fatalf("the stored materials are %+v: %v", index, err)
	}
	st, err := s.Status(context.Background(), &nodev1.StatusRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if m := st.GetMaterials(); m.GetCluster() != "lab" || len(m.GetMaterials()) != 3 || m.GetMaterials()[0].GetDigest() != materials.Digest(ms.Materials[0]) {
		t.Errorf("status reports the materials %v", m)
	}
	// Each material has its type. A certificate also has its validity and whether the node has its
	// key. The built-in fact materials reads the same data from the index.
	for _, m := range st.GetMaterials().GetMaterials() {
		e := index.Materials[m.GetName()]
		if m.GetType() != string(e.Type) || m.GetType() == "" {
			t.Errorf("%s is of type %q, the index says %q", m.GetName(), m.GetType(), e.Type)
		}
		if e.Type == materials.X509CA || e.Type == materials.Leaf {
			if m.Key == nil || e.NotAfter == nil || !m.GetNotAfter().AsTime().Equal(*e.NotAfter) {
				t.Errorf("%s: key %v, not after %v, the index says %v", m.GetName(), m.Key, m.GetNotAfter(), e.NotAfter)
			}
		}
	}
}

// A delivery is refused before the node changes if the image declares no materials, if a material
// is not valid for its type, or if a node issuer belongs to another cluster CA. A refused delivery
// runs and stores nothing.
func TestApplyConfigRefusesShare(t *testing.T) {
	plain, _ := configServer(t)
	s, r := materialsServer(t, false)
	other, err := pki.NewClusterCA("lab", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	otherNodeIssuer, err := pki.NewNodeIssuer(other, "lab", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	foreignNodeIssuer := cutMaterials(t, secretstest.Cluster(t, "lab", time.Now()), otherNodeIssuer, true, "n1", time.Now())
	broken := labMaterials(t, false, "n1")
	broken.Materials[0].Current = []byte("not a certificate")
	for name, tc := range map[string]struct {
		s     *Server
		share *nodev1.Materials
	}{
		"no declarations":                     {plain, labMaterials(t, false, "n1")},
		"broken share":                        {s, broken},
		"a node issuer of another cluster CA": {s, foreignNodeIssuer},
	} {
		if _, err := tc.s.ApplyConfig(context.Background(), &nodev1.ApplyConfigRequest{Materials: tc.share}); codeOf(err) != connect.CodeInvalidArgument {
			t.Errorf("%s: %v, want invalid_argument", name, err)
		}
	}
	if len(r.Calls) != 0 {
		t.Errorf("a refused share ran %v", r.Calls)
	}
	if _, err := os.Stat(materialsDir(s.Paths.StateDir)); err == nil {
		t.Error("a refused share was stored")
	}
}

// A delivery is refused if the image does not declare a material, if the materials have an older
// store version than the node's, or if they are from another cluster.
func TestApplyConfigRefusesUndeclaredMaterials(t *testing.T) {
	s, _ := materialsServer(t, false)
	undeclared := labMaterials(t, false, "n1")
	undeclared.Materials = append(undeclared.Materials, &nodev1.Material{Name: "undeclared", Type: "random", Current: []byte("x")})
	_, err := s.ApplyConfig(context.Background(), &nodev1.ApplyConfigRequest{Materials: undeclared})
	if want := "the materials name undeclared, which the image does not declare"; codeOf(err) != connect.CodeInvalidArgument || !strings.Contains(err.Error(), want) {
		t.Errorf("undeclared: %v, want %q", err, want)
	}
	older := labMaterials(t, false, "n1")
	newer := labMaterials(t, false, "n1")
	older.StoreVersion, newer.StoreVersion = 0, 9
	if _, err := s.ApplyConfig(context.Background(), &nodev1.ApplyConfigRequest{Materials: newer}); err != nil {
		t.Fatal(err)
	}
	_, err = s.ApplyConfig(context.Background(), &nodev1.ApplyConfigRequest{Materials: older})
	if want := "the node holds materials of store version 9, newer than the delivered ones' 0"; codeOf(err) != connect.CodeFailedPrecondition || !strings.Contains(err.Error(), want) {
		t.Errorf("older: %v, want %q", err, want)
	}
	edge := labMaterials(t, false, "n1")
	edge.Cluster, edge.StoreVersion = "edge", 9
	_, err = s.ApplyConfig(context.Background(), &nodev1.ApplyConfigRequest{Materials: edge})
	if want := "the node holds the materials of cluster lab; a node moves to another cluster by a reinstall"; codeOf(err) != connect.CodeFailedPrecondition || !strings.Contains(err.Error(), want) {
		t.Errorf("another cluster: %v, want %q", err, want)
	}
}

// A coordinator's materials include its node issuer. No unit is granted it, so storing it restarts
// nothing.
func TestApplyConfigRecordsNodeIssuerWithoutRestarts(t *testing.T) {
	s, r := materialsServer(t, false)
	ms := labMaterials(t, true, "n1")
	resp, err := s.ApplyConfig(context.Background(), &nodev1.ApplyConfigRequest{Materials: ms})
	if err != nil {
		t.Fatal(err)
	}
	held, err := materials.Read(materialsDir(s.Paths.StateDir), materials.NodeIssuer)
	if err != nil || string(held.Cert) != testNodeIssuer(t).Certificate {
		t.Errorf("the node issuer was not stored: %v", err)
	}
	if len(r.Calls) != 0 || len(resp.RestartedUnits) != 0 {
		t.Errorf("a new node issuer ran %v, restarted %v", r.Calls, resp.RestartedUnits)
	}
}

// Delivering the same materials again changes no file that a unit reads, so nothing restarts.
func TestApplyConfigTheSameShareAgainDoesNothing(t *testing.T) {
	s, r := materialsServer(t, true)
	ms := labMaterials(t, false, "n1")
	if _, err := s.ApplyConfig(context.Background(), &nodev1.ApplyConfigRequest{Materials: ms}); err != nil {
		t.Fatal(err)
	}
	r.Calls = nil
	resp, err := s.ApplyConfig(context.Background(), &nodev1.ApplyConfigRequest{Materials: ms})
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.RestartedUnits) != 0 || demoRestarted(r) {
		t.Errorf("restarted %v, ran %v", resp.RestartedUnits, r.Calls)
	}
}

// A delivery that stores new materials but fails before it grants them leaves the units on the old
// generation. The retry has no materials, because chalkctl sends none once the node reports the
// stored generation. It must still grant that generation and restart the units whose files changed.
func TestApplyConfigRetryWithoutMaterialsActivatesTheStoredOnes(t *testing.T) {
	s, r := materialsServer(t, true)
	first := labMaterials(t, false, "n1")
	if _, err := s.ApplyConfig(context.Background(), &nodev1.ApplyConfigRequest{Config: baseConfig, Materials: first}); err != nil {
		t.Fatal(err)
	}
	next := labMaterials(t, false, "n1")
	if materials.Digest(materialNamed(t, first, "client")) == materials.Digest(materialNamed(t, next, "client")) {
		t.Fatal("the two generations hold the same client certificate")
	}
	// A file is in the way of the directory for the granted units' materials.
	granted := filepath.Join(s.Loader.RunDir, "materials")
	if err := os.RemoveAll(granted); err != nil {
		t.Fatal(err)
	}
	write(t, granted, "")
	if _, err := s.ApplyConfig(context.Background(), &nodev1.ApplyConfigRequest{Config: baseConfig, Materials: next}); err == nil || !strings.Contains(err.Error(), "grant the materials") {
		t.Fatalf("err = %v, want the grants' failure", err)
	}
	if err := os.Remove(granted); err != nil {
		t.Fatal(err)
	}
	r.Calls = nil
	if _, err := s.ApplyConfig(context.Background(), &nodev1.ApplyConfigRequest{Config: baseConfig}); err != nil {
		t.Fatal(err)
	}
	if !demoRestarted(r) {
		t.Errorf("ran %v, want demo.service restarted on the files the retry granted", r.Calls)
	}
	want := string(materialNamed(t, next, "client").Leaf)
	if got := readFile(t, filepath.Join(granted, "demo.service", "client.cert.pem")) + readFile(t, filepath.Join(granted, "demo.service", "client.key.pem")); got != want {
		t.Errorf("demo.service is granted %q, want the stored generation's %q", got, want)
	}
}

// The first delivery could not write the config for the granted units. The next one delivers only
// materials. It must write that config before it restarts the units the failed delivery changed,
// and keep the baseline while it cannot. After one complete delivery, a retry of the config
// restarts nothing.
func TestApplyConfigWritesTheGrantedConfigForAShareAfterAFailure(t *testing.T) {
	s, r := materialsServer(t, false)
	// A file is in the way of the directory for demo's credentials.
	credentials := filepath.Join(s.Loader.RunDir, "credentials", "demo")
	if err := os.RemoveAll(credentials); err != nil {
		t.Fatal(err)
	}
	write(t, credentials, "")
	next := strings.Replace(baseConfig, "token: s3cret", "token: n3w", 1)
	if _, err := sendConfig(s, next); err == nil || !strings.Contains(err.Error(), "write the config for the granted units") {
		t.Fatalf("err = %v, want the granted units' config to fail", err)
	}
	share := labMaterials(t, false, "n1")
	send := func() (*nodev1.ApplyConfigResponse, error) {
		return s.ApplyConfig(context.Background(), &nodev1.ApplyConfigRequest{Materials: share})
	}
	r.Calls = nil
	if _, err := send(); err == nil || !strings.Contains(err.Error(), "write the config for the granted units") {
		t.Fatalf("err = %v, want the granted units' config to fail again", err)
	}
	if demoRestarted(r) {
		t.Errorf("ran %v, want demo left alone on the files from before", r.Calls)
	}
	if _, err := os.Stat(s.Paths.EffectsBaseline); err != nil {
		t.Fatalf("baseline after a share that failed: %v", err)
	}
	if err := os.Remove(credentials); err != nil {
		t.Fatal(err)
	}
	var credential string
	r.Before = func(line string) {
		if line == "systemctl try-restart demo.service" {
			b, _ := os.ReadFile(filepath.Join(credentials, "demo.token"))
			credential = string(b)
		}
	}
	resp, err := send()
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(resp.RestartedUnits, []string{"demo.service"}) || credential != "n3w" {
		t.Errorf("restarted %v, demo's credential %q when it restarted; want demo on the new one", resp.RestartedUnits, credential)
	}
	if _, err := os.Stat(s.Paths.EffectsBaseline); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("baseline after a delivery applied whole: %v", err)
	}
	r.Before = nil
	if resp, err = sendConfig(s, next); err != nil || len(resp.RestartedUnits) != 0 {
		t.Errorf("the retry of the config restarted %v: %v", resp.GetRestartedUnits(), err)
	}
}

// When a delivery changes a material granted to a unit, the unit gets a try-restart after the
// effects, because it reads its credentials when it starts. Unchanged materials cause no restart.
func TestDeliveryRestartsGrantedUnits(t *testing.T) {
	s, r := materialsServer(t, true)
	ms := labMaterials(t, false, "n1")
	restarts := func() int {
		n := 0
		for _, c := range r.Calls {
			if strings.HasPrefix(c, "systemctl try-restart") && strings.Contains(c, "demo.service") {
				n++
			}
		}
		return n
	}
	if _, err := s.ApplyConfig(context.Background(), &nodev1.ApplyConfigRequest{Config: baseConfig, Materials: ms}); err != nil {
		t.Fatal(err)
	}
	if restarts() != 1 {
		t.Fatalf("the first delivery ran %v, want demo.service try-restarted once", r.Calls)
	}
	r.Calls = nil
	if _, err := s.ApplyConfig(context.Background(), &nodev1.ApplyConfigRequest{Config: baseConfig, Materials: ms}); err != nil {
		t.Fatal(err)
	}
	if restarts() != 0 {
		t.Errorf("a delivery of the same materials ran %v, want no restart of demo.service", r.Calls)
	}
}

// If the effects of a delivery fail after changed materials were granted, their units are still
// restarted. A retry would find the files up to date and would not restart them.
func TestDeliveryRestartsGrantedUnitsWhenItsEffectsFail(t *testing.T) {
	s, r := materialsServer(t, true)
	writeEffects(t, s, `{"demo": {"outputs": ["demo"], "restart": ["demo.service"]}, "failing": {"when": "true", "run": ["hook"]}}`)
	r.Rules = append([]tooltest.Rule{{Prefix: "hook", Err: errors.New("exit status 1")}}, r.Rules...)
	r.Calls = nil
	if _, err := s.ApplyConfig(context.Background(), &nodev1.ApplyConfigRequest{Materials: labMaterials(t, false, "n1")}); err == nil {
		t.Fatal("the delivery whose effects fail passed")
	}
	if !demoRestarted(r) {
		t.Errorf("ran %v, want demo.service try-restarted", r.Calls)
	}
}

// If the effects run out of time, the granted units are still restarted, on a context that has not
// ended. The error has the reason if that restart fails too.
func TestDeliveryRestartsGrantedUnitsWhenItsEffectsTimeOut(t *testing.T) {
	testwait.Bubble(t, func(t *testing.T) {
		s, r := materialsServer(t, true)
		writeContract(t, s, contract.EffectsFile, `{"waiting": {"when": "true", "restart": ["other.service"],
		  "waitFor": {"description": "the route", "argv": ["/nix/store/demo/bin/check-route"], "timeoutSeconds": 60}}}`)
		r.Rules = append([]tooltest.Rule{
			{Prefix: "/nix/store/demo/bin/check-route", Err: &tool.Error{Code: 75}},
			{Prefix: "systemctl try-restart demo.service", Err: errors.New("exit status 1")},
		}, r.Rules...)
		r.Calls, r.Ended = nil, nil
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		_, err := s.ApplyConfig(ctx, &nodev1.ApplyConfigRequest{Materials: labMaterials(t, false, "n1")})
		if err == nil || !strings.Contains(err.Error(), "effects did not finish within 10s") || !strings.Contains(err.Error(), "restart the units that do not run with their granted materials, demo.service: ") {
			t.Fatalf("err = %v, want the effects' timeout and the failed restart", err)
		}
		if !demoRestarted(r) {
			t.Errorf("ran %v, want demo.service try-restarted", r.Calls)
		}
		if slices.ContainsFunc(r.Ended, func(c string) bool { return strings.HasPrefix(c, "systemctl") }) {
			t.Errorf("ran %v on an ended context", r.Ended)
		}
	})
}

// grantedDemo returns a node whose image grants the client certificate to demo.service. The node
// already has materials, delivered with config. demo.service's granted files last changed at
// changed on the monotonic clock.
func grantedDemo(t *testing.T, changed time.Duration) (*Server, *tooltest.Runner, *nodev1.Materials) {
	t.Helper()
	s, r := materialsServer(t, true)
	ms := labMaterials(t, false, "n1")
	if _, err := s.ApplyConfig(context.Background(), &nodev1.ApplyConfigRequest{Config: baseConfig, Materials: ms}); err != nil {
		t.Fatal(err)
	}
	if err := materials.MarkChanged(s.Loader.RunDir, "demo.service", changed); err != nil {
		t.Fatal(err)
	}
	r.Calls = nil
	return s, r, ms
}

// showDemo returns the rule that makes systemctl show demo.service in state, started at since on
// the monotonic clock.
func showDemo(state string, since time.Duration) tooltest.Rule {
	return tooltest.Rule{
		Prefix: "systemctl show --property=Names,ActiveState,InactiveExitTimestampMonotonic demo.service",
		Out:    fmt.Sprintf("Names=demo.service\nActiveState=%s\nInactiveExitTimestampMonotonic=%d\n", state, since.Microseconds()),
	}
}

// Status reports a granted unit as pending if it failed, or if it runs but started before its files
// last changed. A unit that started later or is inactive is not pending. Status changes nothing.
func TestStatusReportsPendingUnits(t *testing.T) {
	changed := time.Hour
	for _, c := range []struct {
		name  string
		state string
		since time.Duration
		want  []string
	}{
		{"started before", "active", changed - time.Second, []string{"demo.service"}},
		{"starting since before", "activating", changed - time.Second, []string{"demo.service"}},
		{"started since", "active", changed + time.Microsecond, nil},
		{"failed", "failed", changed + time.Second, []string{"demo.service"}},
		{"inactive", "inactive", 0, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, r, _ := grantedDemo(t, changed)
			r.Rules = append([]tooltest.Rule{showDemo(c.state, c.since)}, r.Rules...)
			st, err := s.Status(context.Background(), &nodev1.StatusRequest{})
			if err != nil {
				t.Fatal(err)
			}
			if got := st.GetMaterials().GetPendingUnits(); !slices.Equal(got, c.want) || len(st.GetMaterials().GetMaterials()) == 0 {
				t.Errorf("materials %v, want pending units %v", st.GetMaterials(), c.want)
			}
			for _, call := range r.Calls {
				if strings.HasPrefix(call, "systemd-run") || strings.Contains(call, "start") && !strings.HasPrefix(call, "systemctl show") {
					t.Errorf("Status ran %q", call)
				}
			}
		})
	}
}

// If a grant is interrupted after the new materials were written, demo.service still has its old
// files, even though it started after they last changed. Status reports it as pending until a grant
// gives it the new files and it starts again.
func TestStatusReportsUnitsOfAnInterruptedGrantPending(t *testing.T) {
	s, r, _ := grantedDemo(t, time.Hour)
	if err := materials.Write(materialsDir(s.Paths.StateDir), labMaterials(t, false, "n1")); err != nil {
		t.Fatal(err)
	}
	pending := func(since time.Duration) []string {
		t.Helper()
		r.Rules = append([]tooltest.Rule{showDemo("active", since)}, r.Rules...)
		st, err := s.Status(context.Background(), &nodev1.StatusRequest{})
		if err != nil {
			t.Fatal(err)
		}
		return st.GetMaterials().GetPendingUnits()
	}
	if got := pending(time.Hour + time.Second); !slices.Equal(got, []string{"demo.service"}) {
		t.Errorf("pending units after the interrupted grant = %v, want demo.service", got)
	}
	if _, err := s.Loader.GrantMaterials(); err != nil {
		t.Fatal(err)
	}
	changed, err := materials.Changed(s.Loader.RunDir, "demo.service")
	if err != nil {
		t.Fatal(err)
	}
	if got := pending(changed); !slices.Equal(got, []string{"demo.service"}) {
		t.Errorf("pending units after the grant, before a restart = %v, want demo.service", got)
	}
	if got := pending(changed + time.Microsecond); len(got) != 0 {
		t.Errorf("pending units after the restart = %v, want none", got)
	}
}

// A node that cannot tell which granted units are pending reports no materials. Otherwise a reader
// could assume that the materials are in use.
func TestStatusWithoutUnitStatesReportsNoMaterials(t *testing.T) {
	s, r, _ := grantedDemo(t, time.Hour)
	r.Rules = append([]tooltest.Rule{{Prefix: "systemctl show --property=Names", Err: errors.New("exit status 1")}}, r.Rules...)
	st, err := s.Status(context.Background(), &nodev1.StatusRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if st.Materials != nil || !slices.ContainsFunc(st.Errors, func(e *nodev1.SectionError) bool { return e.Section == "materials" }) {
		t.Errorf("materials %v, errors %v; want none and the section's error", st.Materials, st.Errors)
	}
}

// Even if the granted files are already up to date, a delivery restarts granted units that started
// before the files last changed, as after a failed restart. It does not restart units that started
// later.
func TestDeliveryRestartsPendingUnits(t *testing.T) {
	changed := time.Hour
	s, r, ms := grantedDemo(t, changed)
	r.Rules = append([]tooltest.Rule{showDemo("active", changed-time.Second)}, r.Rules...)
	if _, err := s.ApplyConfig(context.Background(), &nodev1.ApplyConfigRequest{Materials: ms}); err != nil {
		t.Fatal(err)
	}
	if !demoRestarted(r) {
		t.Errorf("the retry ran %v, want demo.service try-restarted", r.Calls)
	}
	s, r, ms = grantedDemo(t, changed)
	r.Rules = append([]tooltest.Rule{showDemo("active", changed+time.Second)}, r.Rules...)
	if _, err := s.ApplyConfig(context.Background(), &nodev1.ApplyConfigRequest{Materials: ms}); err != nil {
		t.Fatal(err)
	}
	if demoRestarted(r) {
		t.Errorf("the retry ran %v, want no restart of demo.service", r.Calls)
	}
}

// A delivery uses systemctl restart for a granted unit that failed, such as one whose earlier
// restart failed. try-restart would not start it.
func TestDeliveryRevivesFailedGrantedUnits(t *testing.T) {
	changed := time.Hour
	s, r, ms := grantedDemo(t, changed)
	r.Rules = append([]tooltest.Rule{showDemo("failed", changed+time.Second)}, r.Rules...)
	if _, err := s.ApplyConfig(context.Background(), &nodev1.ApplyConfigRequest{Materials: ms}); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(r.Calls, "systemctl restart demo.service") || demoRestarted(r) {
		t.Errorf("the retry ran %v, want demo.service restarted, not try-restarted", r.Calls)
	}
}
