package chalkd

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/types/known/durationpb"

	nodev1 "github.com/chalkos-dev/chalkos/pkg/api/node/v1"
	"github.com/chalkos-dev/chalkos/pkg/client"
	"github.com/chalkos-dev/chalkos/pkg/config/slot"
	"github.com/chalkos-dev/chalkos/pkg/contract"
	"github.com/chalkos-dev/chalkos/pkg/outputs"
	"github.com/chalkos-dev/chalkos/pkg/pki"
	"github.com/chalkos-dev/chalkos/pkg/reason"
	"github.com/chalkos-dev/chalkos/pkg/testwait"
	"github.com/chalkos-dev/chalkos/pkg/tool/tooltest"
)

// nextConfig is baseConfig with another name in the Demo. Delivering it restarts demo.service.
var nextConfig = strings.Replace(baseConfig, "name: first", "name: second", 1)

// recordTrial delivers next without a trial, then writes a record that puts it on trial for an
// hour. This leaves the node as a trial's delivery would: the slot runs next, with baseConfig as
// its previous config.
func recordTrial(t *testing.T, s *Server, next string) trialRecord {
	t.Helper()
	if _, err := sendConfig(s, next); err != nil {
		t.Fatal(err)
	}
	r := trialRecord{
		Slot:     filepath.Base(slotOf(t, s)),
		Version:  hashOf(t, next),
		Previous: hashOf(t, baseConfig),
		Deadline: time.Now().Add(time.Hour).Truncate(time.Second).UTC(),
	}
	if err := writeTrial(s.Paths.StateDir, r); err != nil {
		t.Fatal(err)
	}
	return r
}

// trialOpenOn reports whether STATE has a trial record. It takes s.mu, so a rollback at the
// deadline has finished before it reads.
func trialOpenOn(t *testing.T, s *Server) bool {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	_, open, err := readTrial(s.Paths.StateDir)
	if err != nil {
		t.Fatal(err)
	}
	return open
}

func sendConfirm(s *Server, version string) error {
	_, err := s.ConfirmConfig(context.Background(), &nodev1.ConfirmConfigRequest{Version: version})
	return err
}

func statusOf(t *testing.T, s *Server) *nodev1.StatusResponse {
	t.Helper()
	resp, err := s.Status(context.Background(), &nodev1.StatusRequest{})
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

// TestConfirmConfig checks that a confirmation ends the trial if the node is healthy, and that the
// health check leaves out the units the trial ignores. Status shows the trial until then. An
// unhealthy node or another version is refused. Repeating the confirmation succeeds while the node
// runs the version.
func TestConfirmConfig(t *testing.T) {
	s, _ := configServer(t)
	r := recordTrial(t, s, nextConfig)
	r.IgnoreUnits = []string{"late.service"}
	if err := writeTrial(s.Paths.StateDir, r); err != nil {
		t.Fatal(err)
	}
	if tr := statusOf(t, s).Trial; tr == nil || tr.Version != r.Version || tr.PreviousVersion != r.Previous || !tr.Deadline.AsTime().Equal(r.Deadline) || tr.Error != "" || !slices.Equal(tr.IgnoreUnits, r.IgnoreUnits) {
		t.Errorf("status trial = %+v, want %+v", tr, r)
	}
	if err := sendConfirm(s, ""); codeOf(err) != connect.CodeInvalidArgument || !strings.Contains(err.Error(), "the request names no config version to confirm") {
		t.Errorf("without a version: %v", err)
	}
	var ignored []string
	s.Healthy = func(_ context.Context, ignore []string) error {
		ignored = ignore
		return errors.New("units failed: demo.service")
	}
	if err := sendConfirm(s, r.Version); codeOf(err) != connect.CodeUnavailable || !strings.Contains(err.Error(), "the node is not healthy: units failed: demo.service") {
		t.Errorf("unhealthy: %v", err)
	}
	if !slices.Equal(ignored, r.IgnoreUnits) {
		t.Errorf("the health check left out %q, want the trial's %q", ignored, r.IgnoreUnits)
	}
	if !trialOpenOn(t, s) {
		t.Fatal("an unhealthy node ended the trial")
	}
	s.Healthy = nil
	if err := sendConfirm(s, r.Previous); codeOf(err) != connect.CodeFailedPrecondition || !strings.Contains(err.Error(), "the trial is of config "+r.Version+", not "+r.Previous) {
		t.Errorf("another version: %v", err)
	}
	if err := sendConfirm(s, r.Version); err != nil {
		t.Fatal(err)
	}
	if trialOpenOn(t, s) || statusOf(t, s).Trial != nil {
		t.Error("the confirmed trial is still open")
	}
	if v, _ := slot.Version(slotOf(t, s)); v != r.Version {
		t.Errorf("the node runs %s after the confirmation, want %s", v, r.Version)
	}
	if err := sendConfirm(s, r.Version); err != nil {
		t.Errorf("a confirmation sent again: %v", err)
	}
	if err := sendConfirm(s, r.Previous); codeOf(err) != connect.CodeFailedPrecondition || !strings.Contains(err.Error(), "no trial is open, and the node runs config "+r.Version+", not "+r.Previous) {
		t.Errorf("no trial: %v", err)
	}
}

// TestTrialState checks the state of a trial for each state of its slot:
//
//   - applied: the slot runs the version on trial, with the one from before as its previous config.
//   - ended: the slot runs the version from before, even if an interrupted write left both links on
//     it.
//   - lost: anything else, such as the version on trial with another previous config.
func TestTrialState(t *testing.T) {
	s, _ := configServer(t)
	r := recordTrial(t, s, nextConfig)
	dir := slotOf(t, s)
	check := func(want trialState) {
		t.Helper()
		if _, got, err := r.state(s.Loader.Slots); err != nil || got != want {
			t.Errorf("state = %v, %v; want %v", got, err, want)
		}
	}
	readlink := func(link string) string {
		t.Helper()
		target, err := os.Readlink(link)
		if err != nil {
			t.Fatal(err)
		}
		return target
	}
	relink := func(link, target string) {
		t.Helper()
		if err := os.Remove(link); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
	}
	next, base := readlink(dir), readlink(slot.Previous(dir))
	check(trialApplied)
	relink(slot.Previous(dir), next)
	check(trialLost)
	relink(slot.Previous(dir), base)
	if err := slot.RestorePrevious(dir); err != nil {
		t.Fatal(err)
	}
	check(trialEnded)
	relink(slot.Previous(dir), base)
	check(trialEnded)
	r.Version, r.Previous = "v8", "v9"
	check(trialLost)
}

// TestChangesWaitForATrial checks that deliveries, volume resets, upgrades and image rollbacks are
// refused while a config is on trial. The error says how to end the trial, and nothing changes.
func TestChangesWaitForATrial(t *testing.T) {
	s, r := configServer(t)
	rec := recordTrial(t, s, nextConfig)
	c := newCreds(t)
	conn := dial(t, serve(t, s, c, c.pool), c.clients[pki.RoleAdmin])
	r.Calls = nil
	ctx := context.Background()
	apply := func(m *nodev1.ApplyConfigRequest) func() error {
		return func() error {
			_, err := s.ApplyConfig(ctx, m)
			return err
		}
	}
	for _, tc := range []struct {
		name, what string
		call       func() error
	}{
		{"config", "another delivery", apply(&nodev1.ApplyConfigRequest{Config: baseConfig})},
		{"staged config", "another delivery", apply(&nodev1.ApplyConfigRequest{Config: baseConfig, Staged: true})},
		{"cluster CAs", "another delivery", apply(&nodev1.ApplyConfigRequest{Trust: &nodev1.TrustBundle{}})},
		{"volume reset", "a volume reset", func() error {
			_, err := s.ResetVolume(ctx, &nodev1.ResetVolumeRequest{Volume: "data", Config: baseConfig})
			return err
		}},
		{"image rollback", "an image rollback", func() error {
			_, err := s.RollbackImage(ctx, &nodev1.RollbackImageRequest{RootHash: bytes.Repeat([]byte{1}, 32)})
			return err
		}},
		{"upgrade", "an upgrade", func() error {
			stream, err := conn.Upgrade(ctx)
			if err != nil {
				return err
			}
			stream.Send(&nodev1.UpgradeRequest{Message: &nodev1.UpgradeRequest_Header{Header: &nodev1.UpgradeHeader{Image: &nodev1.ImageHeader{}}}})
			_, err = stream.CloseAndReceive()
			return err
		}},
	} {
		want := "config " + rec.Version + " is on trial until " + rec.Deadline.Format(time.RFC3339) + ": confirm it with chalkctl config confirm n1, or roll it back with chalkctl config rollback n1, before " + tc.what
		if err := tc.call(); codeOf(err) != connect.CodeFailedPrecondition || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %q", tc.name, err, want)
		}
	}
	if len(r.Calls) != 0 {
		t.Errorf("the refusals ran %v", r.Calls)
	}
	if v, _ := slot.Version(slotOf(t, s)); v != rec.Version {
		t.Errorf("the node runs %s, want the config on trial", v)
	}
}

// TestRollbackConfigEndsATrial checks that a rollback on request ends the trial, after which the
// node takes deliveries again.
func TestRollbackConfigEndsATrial(t *testing.T) {
	s, _ := configServer(t)
	rec := recordTrial(t, s, nextConfig)
	if _, err := sendRollback(s, rec.Previous); err != nil {
		t.Fatal(err)
	}
	if trialOpenOn(t, s) {
		t.Error("the trial is open after the rollback")
	}
	if v, _ := slot.Version(slotOf(t, s)); v != rec.Previous {
		t.Errorf("the node runs %s, want %s", v, rec.Previous)
	}
	if _, err := sendConfig(s, nextConfig); err != nil {
		t.Errorf("a delivery after the trial ended: %v", err)
	}
}

// TestConfirmConfigChecksTheTrialFirst checks that another version, or a node without a trial, is
// refused before the health check. An unhealthy node then returns FAILED_PRECONDITION, not
// UNAVAILABLE.
func TestConfirmConfigChecksTheTrialFirst(t *testing.T) {
	s, _ := configServer(t)
	r := recordTrial(t, s, nextConfig)
	checked := false
	s.Healthy = func(context.Context, []string) error {
		checked = true
		return errors.New("units failed: demo.service")
	}
	if err := sendConfirm(s, r.Previous); codeOf(err) != connect.CodeFailedPrecondition || !strings.Contains(err.Error(), "the trial is of config "+r.Version+", not "+r.Previous) {
		t.Errorf("another version: %v", err)
	}
	if err := removeTrialRecord(s.Paths.StateDir); err != nil {
		t.Fatal(err)
	}
	if err := sendConfirm(s, r.Previous); codeOf(err) != connect.CodeFailedPrecondition || !strings.Contains(err.Error(), "no trial is open, and the node runs config "+r.Version+", not "+r.Previous) {
		t.Errorf("no trial: %v", err)
	}
	if checked {
		t.Error("the node's health was checked for a confirmation that cannot succeed")
	}
}

// TestConfirmConfigTrialChanged checks that a confirmation is refused if the trial's record changed
// during the health check. The client can then try again.
func TestConfirmConfigTrialChanged(t *testing.T) {
	s, _ := configServer(t)
	r := recordTrial(t, s, nextConfig)
	later := r
	later.Deadline = r.Deadline.Add(time.Hour)
	s.Healthy = func(context.Context, []string) error {
		return writeTrial(s.Paths.StateDir, later)
	}
	if err := sendConfirm(s, r.Version); codeOf(err) != connect.CodeUnavailable || !strings.Contains(err.Error(), "the trial changed while the node's health was checked") {
		t.Errorf("a changed trial: %v", err)
	}
	if got, open, err := readTrial(s.Paths.StateDir); err != nil || !open || !got.Deadline.Equal(later.Deadline) {
		t.Errorf("the record is %+v, open %v, %v; want the changed trial open", got, open, err)
	}
}

// TestConfirmConfigNotApplied checks that a trial cannot be confirmed if its slot has another
// previous config, or if it was rolled back.
func TestConfirmConfigNotApplied(t *testing.T) {
	s, _ := configServer(t)
	r := recordTrial(t, s, nextConfig)
	lost := r
	lost.Previous = "v0"
	if err := writeTrial(s.Paths.StateDir, lost); err != nil {
		t.Fatal(err)
	}
	if err := sendConfirm(s, r.Version); codeOf(err) != connect.CodeFailedPrecondition || !strings.Contains(err.Error(), "the node does not run config "+r.Version+" on trial with config v0 as its previous config") {
		t.Errorf("a trial lost: %v", err)
	}
	if err := writeTrial(s.Paths.StateDir, r); err != nil {
		t.Fatal(err)
	}
	if err := slot.RestorePrevious(slotOf(t, s)); err != nil {
		t.Fatal(err)
	}
	if err := sendConfirm(s, r.Version); codeOf(err) != connect.CodeFailedPrecondition || !strings.Contains(err.Error(), "the node does not run config "+r.Version+" on trial") {
		t.Errorf("a trial rolled back: %v", err)
	}
	if !trialOpenOn(t, s) {
		t.Error("the refusal ended the trial")
	}
}

// TestConfirmConfigAfterTheDeadline checks that a trial past its deadline is refused without a
// health check. If the rollback at the deadline failed, the confirmation does check the node, and
// it ends the trial and the retries.
func TestConfirmConfigAfterTheDeadline(t *testing.T) {
	s, _ := configServer(t)
	r := recordTrial(t, s, nextConfig)
	r.Deadline = time.Now().Add(-time.Minute).Truncate(time.Second).UTC()
	if err := writeTrial(s.Paths.StateDir, r); err != nil {
		t.Fatal(err)
	}
	checks := 0
	s.Healthy = func(context.Context, []string) error {
		checks++
		return nil
	}
	if err := sendConfirm(s, r.Version); codeOf(err) != connect.CodeFailedPrecondition || !strings.Contains(err.Error(), "the trial of config "+r.Version+" ended at its deadline, "+r.Deadline.Format(time.RFC3339)) {
		t.Errorf("past the deadline: %v", err)
	}
	if checks != 0 {
		t.Error("the node's health was checked for a trial past its deadline")
	}
	if !trialOpenOn(t, s) {
		t.Fatal("the refusal ended the trial")
	}
	r.Error, r.Attempts = "an output failed", 1
	if err := writeTrial(s.Paths.StateDir, r); err != nil {
		t.Fatal(err)
	}
	if err := sendConfirm(s, r.Version); err != nil {
		t.Fatalf("past the deadline with a failed rollback: %v", err)
	}
	if checks != 1 {
		t.Errorf("the node's health was checked %d times, want once", checks)
	}
	if trialOpenOn(t, s) {
		t.Error("the confirmed trial is still open")
	}
}

// TestConfirmConfigCorruptRecord checks that a confirmation fails if the trial record cannot be
// read. Status then leaves out the trial and reports the reason.
func TestConfirmConfigCorruptRecord(t *testing.T) {
	s, _ := configServer(t)
	r := recordTrial(t, s, nextConfig)
	if err := os.WriteFile(filepath.Join(s.Paths.StateDir, trialFile), []byte("{"), 0o644); err != nil {
		t.Fatal(err)
	}
	err := sendConfirm(s, r.Version)
	if codeOf(err) != connect.CodeFailedPrecondition || reasonOf(err) != reason.TrialRecordUnreadable ||
		!strings.Contains(err.Error(), "; other changes are refused until chalkctl config rollback ") ||
		!strings.Contains(err.Error(), " restores the previous config, which removes the record") {
		t.Errorf("a corrupt record: %v", err)
	}
	st := statusOf(t, s)
	if st.Trial != nil {
		t.Errorf("status trial = %+v, want none", st.Trial)
	}
	if !strings.Contains(st.TrialError, "unexpected end of JSON input") {
		t.Errorf("status trial error = %q, want why the record cannot be read", st.TrialError)
	}
}

// TestReadTrialRefusesNoDeadline checks that a record without a deadline is refused.
func TestReadTrialRefusesNoDeadline(t *testing.T) {
	dir := t.TempDir()
	if err := writeTrial(dir, trialRecord{Slot: "ab", Version: "v2", Previous: "v1"}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := readTrial(dir); err == nil || !strings.Contains(err.Error(), "names no deadline") {
		t.Errorf("readTrial = %v, want the missing deadline", err)
	}
}

// TestRollbackConfigFailingKeepsTheTrial checks that the trial stays open if a rollback on request
// fails. It can still be confirmed or reach its deadline.
func TestRollbackConfigFailingKeepsTheTrial(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes to read-only directories")
	}
	s, _ := configServer(t)
	rec := recordTrial(t, s, nextConfig)
	slots := filepath.Dir(slotOf(t, s))
	// No new slot directory can be created here.
	if err := os.Chmod(slots, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(slots, 0o755) })
	if _, err := sendRollback(s, rec.Previous); err == nil || !strings.Contains(err.Error(), "store the config") {
		t.Fatalf("err = %v, want the slot's failure", err)
	}
	if !trialOpenOn(t, s) {
		t.Error("a failed rollback ended the trial")
	}
	if v, _ := slot.Version(slotOf(t, s)); v != rec.Version {
		t.Errorf("the node runs %s, want the config on trial", v)
	}
}

// TestRollbackConfigKeepsATrialItCannotRemove checks a rollback that cannot remove the trial's
// record. The config is still rolled back, with a warning, and the record and the deadline stay.
// The next delivery finds the trial ended and removes the record.
func TestRollbackConfigKeepsATrialItCannotRemove(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes to read-only directories")
	}
	s, _ := configServer(t)
	rec := recordTrial(t, s, nextConfig)
	timer := time.AfterFunc(time.Hour, func() {})
	defer timer.Stop()
	s.trial.timer = timer
	dir := filepath.Dir(filepath.Join(s.Paths.StateDir, trialFile))
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(dir, 0o755) })
	resp, err := sendRollback(s, rec.Previous)
	if err != nil {
		t.Fatal(err)
	}
	want := "the config was rolled back, but the record of its trial could not be removed for good: "
	if !slices.ContainsFunc(resp.Warnings, func(w string) bool { return strings.HasPrefix(w, want) }) {
		t.Errorf("warnings = %q, want one starting %q", resp.Warnings, want)
	}
	if v, _ := slot.Version(slotOf(t, s)); v != rec.Previous {
		t.Errorf("the node runs %s, want %s", v, rec.Previous)
	}
	if !trialOpenOn(t, s) {
		t.Error("the record is gone")
	}
	s.mu.Lock()
	armed := s.trial.timer == timer
	s.mu.Unlock()
	if !armed {
		t.Error("the deadline was stopped although the record stays")
	}
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := sendConfig(s, nextConfig); err != nil {
		t.Fatalf("a delivery after the rollback: %v", err)
	}
	if trialOpenOn(t, s) {
		t.Error("the delivery kept the ended trial's record")
	}
	s.mu.Lock()
	stopped := s.trial.timer == nil
	s.mu.Unlock()
	if !stopped {
		t.Error("the delivery kept the ended trial's deadline")
	}
}

// TestChangesPassAnEndedTrial checks that every change is allowed if the trial's slot already runs
// the config from before it, and that the record is removed. A crash or a failed removal after a
// rollback can leave such a record.
func TestChangesPassAnEndedTrial(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		call func(s *Server, conn *client.Conn) error
		want string
	}{
		{"delivery", func(s *Server, _ *client.Conn) error {
			_, err := sendConfig(s, nextConfig)
			return err
		}, ""},
		{"image rollback", func(s *Server, _ *client.Conn) error {
			_, err := s.RollbackImage(ctx, &nodev1.RollbackImageRequest{RootHash: bytes.Repeat([]byte{1}, 32)})
			return err
		}, "STATE holds no config for the image"},
		{"upgrade", func(_ *Server, conn *client.Conn) error {
			stream, err := conn.Upgrade(ctx)
			if err != nil {
				return err
			}
			stream.Send(&nodev1.UpgradeRequest{Message: &nodev1.UpgradeRequest_Header{Header: &nodev1.UpgradeHeader{Image: &nodev1.ImageHeader{}}}})
			_, err = stream.CloseAndReceive()
			return err
		}, "the image's ID and platform are required"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := configServer(t)
			recordTrial(t, s, nextConfig)
			if err := slot.RestorePrevious(slotOf(t, s)); err != nil {
				t.Fatal(err)
			}
			c := newCreds(t)
			conn := dial(t, serve(t, s, c, c.pool), c.clients[pki.RoleAdmin])
			err := tc.call(s, conn)
			if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
				t.Errorf("err = %v, want %q", err, tc.want)
			}
			if trialOpenOn(t, s) {
				t.Error("the ended trial's record stays")
			}
		})
	}
}

// lostTrial records a trial whose slot runs neither the config on trial nor the one from before it.
func lostTrial(t *testing.T, s *Server) trialRecord {
	t.Helper()
	rec := recordTrial(t, s, nextConfig)
	rec.Version, rec.Previous = "v8", "v9"
	if err := writeTrial(s.Paths.StateDir, rec); err != nil {
		t.Fatal(err)
	}
	return rec
}

// TestChangesDropALostTrial checks that a change is allowed if the trial's slot runs neither of its
// configs. The record is removed, as it would be at the deadline.
func TestChangesDropALostTrial(t *testing.T) {
	s, _ := configServer(t)
	lostTrial(t, s)
	if _, err := sendConfig(s, nextConfig); err != nil {
		t.Errorf("a delivery past a lost trial: %v", err)
	}
	if trialOpenOn(t, s) {
		t.Error("the lost trial's record stays")
	}
}

// TestLostTrialKeepsARecordItCannotRemove checks that a change is refused with INTERNAL if the
// record of a lost trial cannot be removed. Settling the trial then arms the deadline to try again.
func TestLostTrialKeepsARecordItCannotRemove(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes to read-only directories")
	}
	s := trialServer(t)
	s.trial.retryAfter = time.Hour
	rec := lostTrial(t, s)
	dir := filepath.Dir(filepath.Join(s.Paths.StateDir, trialFile))
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(dir, 0o755) })
	if _, err := sendConfig(s, nextConfig); codeOf(err) != connect.CodeInternal || !strings.Contains(err.Error(), "remove the record of the lost trial of config v8") {
		t.Errorf("err = %v, want the record that stays", err)
	}
	s.upgrading.Lock()
	s.mu.Lock()
	_, _ = s.settleTrial(rec, trialStarted)
	armed := s.trial.timer != nil
	s.mu.Unlock()
	s.upgrading.Unlock()
	if !trialOpenOn(t, s) || !armed {
		t.Errorf("the record stays %v and the deadline is armed %v, want both", trialOpenOn(t, s), armed)
	}
}

// TestChangesStopAtAnEndedTrialTheyCannotRemove checks that a change is refused with INTERNAL if
// the record of an ended trial cannot be removed. The record stays.
func TestChangesStopAtAnEndedTrialTheyCannotRemove(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes to read-only directories")
	}
	s, _ := configServer(t)
	rec := recordTrial(t, s, nextConfig)
	if err := slot.RestorePrevious(slotOf(t, s)); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Dir(filepath.Join(s.Paths.StateDir, trialFile))
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(dir, 0o755) })
	_, err := sendConfig(s, nextConfig)
	if codeOf(err) != connect.CodeInternal || !strings.Contains(err.Error(), "remove the record of the ended trial of config "+rec.Version) {
		t.Errorf("err = %v, want the record that stays", err)
	}
	if !trialOpenOn(t, s) {
		t.Error("the record is gone")
	}
}

// TestConfirmConfigDuringARollbackAttempt checks a confirmation during whose health check another
// rollback attempt at the deadline failed, with the same error or a different one. It is refused
// with UNAVAILABLE so that the client tries again.
func TestConfirmConfigDuringARollbackAttempt(t *testing.T) {
	for name, attempt := range map[string]func(*trialRecord){
		"the same failure": func(r *trialRecord) { r.Attempts++ },
		"another failure":  func(r *trialRecord) { r.Attempts, r.Error = r.Attempts+1, "another output failed" },
	} {
		t.Run(name, func(t *testing.T) {
			s, _ := configServer(t)
			r := recordTrial(t, s, nextConfig)
			r.Error, r.Attempts = "an output failed", 1
			if err := writeTrial(s.Paths.StateDir, r); err != nil {
				t.Fatal(err)
			}
			s.Healthy = func(context.Context, []string) error {
				again := r
				attempt(&again)
				return writeTrial(s.Paths.StateDir, again)
			}
			if err := sendConfirm(s, r.Version); codeOf(err) != connect.CodeUnavailable || !strings.Contains(err.Error(), "the trial changed while the node's health was checked") {
				t.Errorf("err = %v, want the changed trial", err)
			}
			if !trialOpenOn(t, s) {
				t.Error("the refusal ended the trial")
			}
		})
	}
}

// waitForLock waits until a goroutine with fn in its stack blocks on a mutex. It looks for
// sync.runtime_SemacquireMutex in the Go runtime's goroutine dump. If a Go version renames that
// function, waitForLock times out.
func waitForLock(t *testing.T, fn string) {
	t.Helper()
	buf := make([]byte, 1<<20)
	testwait.Eventually(t, fn+" waiting for a lock", func() bool {
		for _, g := range strings.Split(string(buf[:runtime.Stack(buf, true)]), "\n\n") {
			if strings.Contains(g, fn) && strings.Contains(g, "SemacquireMutex") {
				return true
			}
		}
		return false
	})
}

// TestConfirmConfigTrialRecordedMeanwhile checks a confirmation that finds no trial at first, but
// finds one of its version after it takes the lock. It is refused with UNAVAILABLE, because the
// node's health was not checked for that trial.
func TestConfirmConfigTrialRecordedMeanwhile(t *testing.T) {
	s, _ := configServer(t)
	r := recordTrial(t, s, nextConfig)
	if err := removeTrialRecord(s.Paths.StateDir); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	done := make(chan error, 1)
	go func() { done <- sendConfirm(s, r.Version) }()
	waitForLock(t, "(*Server).ConfirmConfig")
	err := writeTrial(s.Paths.StateDir, r)
	s.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if err := <-done; codeOf(err) != connect.CodeUnavailable || !strings.Contains(err.Error(), "the trial changed while the node's health was checked") {
		t.Errorf("err = %v, want the changed trial", err)
	}
	if !trialOpenOn(t, s) {
		t.Error("the refusal ended the trial")
	}
}

// expire runs the deadline of the trial r, as if the latest timer had fired.
func expire(s *Server, r trialRecord) {
	s.mu.Lock()
	armed := s.trial.armed
	s.mu.Unlock()
	s.expireTrial(r.Version, r.Deadline, armed)
}

func sendTrial(s *Server, text string, d time.Duration) (*nodev1.ApplyConfigResponse, error) {
	resp, err := s.ApplyConfig(context.Background(), &nodev1.ApplyConfigRequest{Config: text, Try: durationpb.New(d)})
	if err != nil {
		return nil, err
	}
	return resp, nil
}

// trialServer returns a configServer whose trial deadlines are stopped when the test ends.
func trialServer(t *testing.T) *Server {
	t.Helper()
	s, _ := configServer(t)
	stopTrials(t, s)
	return s
}

// TestApplyConfigOnTrial checks that config on trial is delivered like any other. The trial is
// recorded with the config from before it and the units its health check ignores, and its deadline
// is armed.
func TestApplyConfigOnTrial(t *testing.T) {
	s := trialServer(t)
	before := time.Now()
	ignore := []string{"late.service", "sync@a.timer"}
	m, err := s.ApplyConfig(context.Background(), &nodev1.ApplyConfigRequest{Config: nextConfig, Try: durationpb.New(time.Hour), IgnoreUnits: ignore})
	if err != nil {
		t.Fatal(err)
	}
	resp := m
	if len(resp.RestartedUnits) != 1 || resp.RestartedUnits[0] != "demo.service" {
		t.Errorf("restarted %v, want demo.service", resp.RestartedUnits)
	}
	r, open, err := readTrial(s.Paths.StateDir)
	if err != nil || !open {
		t.Fatalf("no trial recorded: %v", err)
	}
	if r.Slot != filepath.Base(slotOf(t, s)) || r.Version != hashOf(t, nextConfig) || r.Previous != hashOf(t, baseConfig) || r.Deadline.Before(before.Add(time.Hour)) || r.Deadline.After(time.Now().Add(time.Hour)) || !slices.Equal(r.IgnoreUnits, ignore) || r.Error != "" || r.Attempts != 0 || r.Changed {
		t.Errorf("record %+v", r)
	}
	s.mu.Lock()
	armed := s.trial.timer != nil
	s.mu.Unlock()
	if !armed {
		t.Error("the deadline is not armed")
	}
}

// TestTrialRollsBackAtItsDeadline checks that an unconfirmed trial is rolled back at its deadline.
// demo.service restarts, the node runs the config from before the trial with the one on trial as
// its previous config, and the trial ends.
//
// The deadline also limits the delivery. The test uses fake time, which does not advance while the
// delivery writes files, so the deadline cannot pass during the delivery.
func TestTrialRollsBackAtItsDeadline(t *testing.T) {
	testwait.Bubble(t, func(t *testing.T) {
		s := trialServer(t)
		if _, err := sendTrial(s, nextConfig, time.Minute); err != nil {
			t.Fatal(err)
		}
		if !trialOpenOn(t, s) {
			t.Fatal("no trial is open")
		}
		time.Sleep(time.Minute + time.Second)
		synctest.Wait()
		if trialOpenOn(t, s) {
			t.Fatal("the trial is open past its deadline")
		}
		if v, _ := slot.Version(slotOf(t, s)); v != hashOf(t, baseConfig) {
			t.Errorf("the node runs %s, want baseConfig's", v)
		}
		if v, _ := slot.Version(slot.Previous(slotOf(t, s))); v != hashOf(t, nextConfig) {
			t.Errorf("the previous config is %s, want the one on trial", v)
		}
		if got := readFile(t, filepath.Join(s.Loader.RunDir, "credentials", "demo", "demo.token")); got != "s3cret" {
			t.Errorf("demo's credential = %q", got)
		}
	})
}

// TestTrialRefusals checks that a trial is refused if a rollback could not undo it, if there is no
// config to roll back to, or if the node already runs the config. No trial is recorded.
func TestTrialRefusals(t *testing.T) {
	s := trialServer(t)
	s.Run.(*tooltest.Runner).Rules = volumeRules(s)
	try := durationpb.New(time.Minute)
	for _, tc := range []struct {
		name string
		req  *nodev1.ApplyConfigRequest
		code connect.Code
		want string
	}{
		{"staged", &nodev1.ApplyConfigRequest{Config: nextConfig, Staged: true, Try: try}, connect.CodeInvalidArgument, "a trial delivers config to the running image"},
		{"no config", &nodev1.ApplyConfigRequest{Trust: &nodev1.TrustBundle{}, Try: try}, connect.CodeInvalidArgument, "a trial delivers config to the running image"},
		{"cluster CAs", &nodev1.ApplyConfigRequest{Config: nextConfig, Trust: &nodev1.TrustBundle{}, Try: try}, connect.CodeInvalidArgument, "a trial delivers config alone"},
		{"materials", &nodev1.ApplyConfigRequest{Config: nextConfig, Materials: &nodev1.Materials{}, Try: try}, connect.CodeInvalidArgument, "a trial delivers config alone"},
		{"zero", &nodev1.ApplyConfigRequest{Config: nextConfig, Try: durationpb.New(0)}, connect.CodeInvalidArgument, "a trial lasts more than 0s and at most 24h0m0s, not 0s"},
		{"a day and more", &nodev1.ApplyConfigRequest{Config: nextConfig, Try: durationpb.New(25 * time.Hour)}, connect.CodeInvalidArgument, "not 25h0m0s"},
		{"ignored units without a trial", &nodev1.ApplyConfigRequest{Config: nextConfig, IgnoreUnits: []string{"late.service"}}, connect.CodeInvalidArgument, "ignore_units goes with try"},
		{"no unit name", &nodev1.ApplyConfigRequest{Config: nextConfig, Try: try, IgnoreUnits: []string{"late.service", "../late"}}, connect.CodeInvalidArgument, `"../late" is no unit name, such as demo.service`},
		{"a unit without a type", &nodev1.ApplyConfigRequest{Config: nextConfig, Try: try, IgnoreUnits: []string{"late"}}, connect.CodeInvalidArgument, `"late" is no unit name`},
		{"the running config", &nodev1.ApplyConfigRequest{Config: baseConfig, Try: try}, connect.CodeFailedPrecondition, "the node runs config " + hashOf(t, baseConfig) + " already; a trial needs a config that changes it"},
		{"a volume", &nodev1.ApplyConfigRequest{Config: extraConfig("ext4"), FallbackSecret: secret, Try: try}, connect.CodeFailedPrecondition, "the config changes the node's storage, volume extra: "},
	} {
		_, err := s.ApplyConfig(context.Background(), tc.req)
		if codeOf(err) != tc.code || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, want %v %q", tc.name, err, tc.code, tc.want)
		}
	}
	if trialOpenOn(t, s) {
		t.Error("a refused trial was recorded")
	}
	if v, _ := slot.Version(slotOf(t, s)); v != hashOf(t, baseConfig) {
		t.Errorf("the node runs %s after the refusals", v)
	}
}

// TestTrialExpiryAfterTheTrialEnded checks a deadline on a node that already runs the config from
// before the trial. That happens if a crash kept the record after a rollback on request, or if an
// interrupted write left both links on that config. Delivering the config again restarts nothing,
// and the record is removed.
//
// The record of a later trial of another version stays.
func TestTrialExpiryAfterTheTrialEnded(t *testing.T) {
	s := trialServer(t)
	r := s.Run.(*tooltest.Runner)
	rec := recordTrial(t, s, nextConfig)
	if _, err := sendRollback(s, rec.Previous); err != nil {
		t.Fatal(err)
	}
	dir := slotOf(t, s)
	check := func(name string) {
		t.Helper()
		if err := writeTrial(s.Paths.StateDir, rec); err != nil {
			t.Fatal(err)
		}
		r.Calls = nil
		expire(s, rec)
		if trialOpenOn(t, s) {
			t.Errorf("%s: the record stays", name)
		}
		if len(r.Calls) != 0 {
			t.Errorf("%s: ran %v", name, r.Calls)
		}
		if v, _ := slot.Version(dir); v != rec.Previous {
			t.Errorf("%s: the node runs %s, want %s", name, v, rec.Previous)
		}
	}
	check("after a rollback on request")
	held, err := os.Readlink(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(slot.Previous(dir)); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(held, slot.Previous(dir)); err != nil {
		t.Fatal(err)
	}
	check("after an interrupted write")
	later := rec
	later.Version = "later"
	if err := writeTrial(s.Paths.StateDir, later); err != nil {
		t.Fatal(err)
	}
	expire(s, rec)
	if !trialOpenOn(t, s) {
		t.Error("an earlier deadline ended a later trial")
	}
}

// TestTrialExpiryOfAnEarlierTrial checks that the deadline of an earlier trial does not roll back a
// later trial of the same version.
func TestTrialExpiryOfAnEarlierTrial(t *testing.T) {
	s := trialServer(t)
	rec := recordTrial(t, s, nextConfig)
	early := rec
	early.Deadline = rec.Deadline.Add(-time.Hour)
	expire(s, early)
	if !trialOpenOn(t, s) {
		t.Error("an earlier deadline ended the trial")
	}
	if v, _ := slot.Version(slotOf(t, s)); v != rec.Version {
		t.Errorf("the node runs %s, want the config on trial", v)
	}
}

// TestTrialExpiryRetries checks that the trial stays open if its rollback fails. The record has the
// error and the number of attempts, and Status has the error. The trial is rolled back once an
// attempt succeeds. If the rollback was refused before it changed the node, the trial can still be
// confirmed.
func TestTrialExpiryRetries(t *testing.T) {
	s := trialServer(t)
	s.trial.retryAfter = time.Hour
	if _, err := sendTrial(s, nextConfig, time.Hour); err != nil {
		t.Fatal(err)
	}
	outputsWith := func(demo string) map[string]outputs.Definition {
		return map[string]outputs.Definition{"demo": demoOutput(t, s, demo, ""), "networkd": networkdOutput(t, s), "chrony": chronyOutput(t, s)}
	}
	writeOutputs(t, s, outputsWith("exit 3"))
	first, _, err := readTrial(s.Paths.StateDir)
	if err != nil {
		t.Fatal(err)
	}
	expire(s, first)
	expire(s, first)
	rec, open, err := readTrial(s.Paths.StateDir)
	if err != nil || !open || rec.Error == "" || rec.Attempts != 2 || rec.Changed {
		t.Fatalf("after two failed rollbacks the record is %+v, open %v, %v; want it open with the failure and two attempts", rec, open, err)
	}
	if tr := statusOf(t, s).Trial; tr == nil || tr.Error != rec.Error {
		t.Errorf("status trial = %+v, want the failure", tr)
	}
	if v, _ := slot.Version(slotOf(t, s)); v != hashOf(t, nextConfig) {
		t.Errorf("the node runs %s after the failed rollback", v)
	}
	writeOutputs(t, s, outputsWith(`cat > "$OUT/demo.json"`))
	expire(s, rec)
	if trialOpenOn(t, s) {
		t.Error("the trial is open after the rollback went through")
	}
	if v, _ := slot.Version(slotOf(t, s)); v != hashOf(t, baseConfig) {
		t.Errorf("the node runs %s, want baseConfig's", v)
	}
}

// TestTrialExpiryFailingPartWay checks a rollback at the deadline that fails after it changed the
// node. The record says so, and a confirmation is refused. A rollback on request finishes it.
func TestTrialExpiryFailingPartWay(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes to read-only directories")
	}
	s := trialServer(t)
	s.trial.retryAfter = time.Hour
	if _, err := sendTrial(s, nextConfig, time.Hour); err != nil {
		t.Fatal(err)
	}
	first, _, err := readTrial(s.Paths.StateDir)
	if err != nil {
		t.Fatal(err)
	}
	slots := filepath.Dir(slotOf(t, s))
	// No new slot directory can be created here.
	if err := os.Chmod(slots, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(slots, 0o755) })
	expire(s, first)
	rec, open, err := readTrial(s.Paths.StateDir)
	if err != nil || !open || !strings.Contains(rec.Error, "store the config") || rec.Attempts != 1 || !rec.Changed {
		t.Fatalf("after a rollback that failed part way the record is %+v, open %v, %v; want it open and changed", rec, open, err)
	}
	if err := os.Chmod(slots, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := sendConfirm(s, rec.Version); codeOf(err) != connect.CodeFailedPrecondition || !strings.Contains(err.Error(), "chalkctl config rollback n1") {
		t.Errorf("a confirmation: %v, want the rollback on request", err)
	}
	if _, err := sendRollback(s, rec.Previous); err != nil {
		t.Fatal(err)
	}
	if trialOpenOn(t, s) {
		t.Error("the trial is open after the rollback on request")
	}
}

// TestTrialExpiryFailingBeforeItChanges checks a rollback at the deadline that fails before it
// changes the node, here because its attempt cannot be recorded in the effects' baseline. The trial
// can still be confirmed.
func TestTrialExpiryFailingBeforeItChanges(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes to read-only directories")
	}
	s := trialServer(t)
	s.trial.retryAfter = time.Hour
	if _, err := sendTrial(s, nextConfig, time.Hour); err != nil {
		t.Fatal(err)
	}
	first, _, err := readTrial(s.Paths.StateDir)
	if err != nil {
		t.Fatal(err)
	}
	// There is a baseline from an earlier delivery, but its directory is not writable, so the
	// attempt cannot be recorded.
	write(t, s.Paths.EffectsBaseline, `{"documents": [], "facts": {}, "outputs": {}}`)
	dir := filepath.Dir(s.Paths.EffectsBaseline)
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(dir, 0o755) })
	expire(s, first)
	rec, open, err := readTrial(s.Paths.StateDir)
	if err != nil || !open || !strings.Contains(rec.Error, "record the delivery in the baseline of the effects") || rec.Attempts != 1 || rec.Changed {
		t.Fatalf("after a rollback that failed before it changed the node the record is %+v, open %v, %v; want it open and unchanged", rec, open, err)
	}
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := sendConfirm(s, rec.Version); err != nil {
		t.Errorf("a confirmation: %v", err)
	}
	if trialOpenOn(t, s) {
		t.Error("the trial is open after the confirmation")
	}
}

// TestResumeTrial checks how chalkd handles a recorded trial when it starts. A trial past its
// deadline is rolled back at once. If a crash left the record before the slot was written, the
// running config is delivered again and the record is removed. A record that cannot be read stays,
// and every change is refused until a rollback removes it.
func TestResumeTrial(t *testing.T) {
	s := trialServer(t)
	rec := recordTrial(t, s, nextConfig)
	rec.Deadline = time.Now().Add(-time.Minute)
	if err := writeTrial(s.Paths.StateDir, rec); err != nil {
		t.Fatal(err)
	}
	s.ResumeTrial(context.Background())
	testwait.Eventually(t, "the rollback", func() bool { return !trialOpenOn(t, s) })
	if v, _ := slot.Version(slotOf(t, s)); v != rec.Previous {
		t.Errorf("the node runs %s, want %s", v, rec.Previous)
	}
	pending := rec
	pending.Version, pending.Deadline = "pending", time.Now().Add(time.Hour)
	if err := writeTrial(s.Paths.StateDir, pending); err != nil {
		t.Fatal(err)
	}
	s.ResumeTrial(context.Background())
	s.mu.Lock()
	armed := s.trial.timer != nil
	s.mu.Unlock()
	if trialOpenOn(t, s) || armed {
		t.Error("a trial whose slot was never written stays")
	}
	write(t, filepath.Join(s.Paths.StateDir, trialFile), "{")
	s.ResumeTrial(context.Background())
	if got := readFile(t, filepath.Join(s.Paths.StateDir, trialFile)); got != "{" {
		t.Errorf("a record that cannot be read is %q, want it kept", got)
	}
	if _, err := sendConfig(s, nextConfig); reasonOf(err) != reason.TrialRecordUnreadable {
		t.Errorf("a delivery past a record that cannot be read: %v", err)
	}
}

// TestResumeTrialStopsWithChalkd checks that the rollback of a trial, or the delivery that finishes
// it, stops when the context given to ResumeTrial ends, as when chalkd stops. It does not wait for
// its own timeout. The trial stays open for the next start.
func TestResumeTrialStopsWithChalkd(t *testing.T) {
	for name, prepare := range map[string]func(*testing.T, *Server, *trialRecord){
		"ended": func(t *testing.T, s *Server, _ *trialRecord) {
			if err := slot.RestorePrevious(slotOf(t, s)); err != nil {
				t.Fatal(err)
			}
		},
		"past its deadline": func(_ *testing.T, _ *Server, r *trialRecord) { r.Deadline = time.Now().Add(-time.Minute) },
	} {
		t.Run(name, func(t *testing.T) {
			s := trialServer(t)
			s.trial.timeout, s.trial.retryAfter = time.Hour, time.Hour
			rec := recordTrial(t, s, nextConfig)
			prepare(t, s, &rec)
			if err := writeTrial(s.Paths.StateDir, rec); err != nil {
				t.Fatal(err)
			}
			writeOutputs(t, s, map[string]outputs.Definition{
				"demo": demoOutput(t, s, `exec sleep 10`, ""), "networkd": networkdOutput(t, s), "chrony": chronyOutput(t, s),
			})
			ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
			defer cancel()
			start := time.Now()
			s.ResumeTrial(ctx)
			testwait.Eventually(t, "the failed attempt", func() bool {
				s.mu.Lock()
				defer s.mu.Unlock()
				r, _, _ := readTrial(s.Paths.StateDir)
				return r.Attempts == 1
			})
			if took := time.Since(start); took > 5*time.Second {
				t.Errorf("the rollback took %v after chalkd stopped", took)
			}
		})
	}
}

// TestResumeTrialAfterChalkdStopped checks that ResumeTrial does nothing if chalkd stopped before
// it took the locks. The next start settles the trial.
func TestResumeTrialAfterChalkdStopped(t *testing.T) {
	s := trialServer(t)
	rec := recordTrial(t, s, nextConfig)
	rec.Deadline = time.Now().Add(-time.Minute)
	if err := writeTrial(s.Paths.StateDir, rec); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	s.ResumeTrial(ctx)
	s.mu.Lock()
	armed := s.trial.timer != nil
	s.mu.Unlock()
	if armed {
		t.Error("the trial's deadline is armed after chalkd stopped")
	}
	if !trialOpenOn(t, s) {
		t.Error("the trial is not open")
	}
}

// TestTrialExpiryAfterChalkdStopped checks that a deadline that fires after chalkd stopped does
// nothing. It records no failure, and the next start settles the trial.
func TestTrialExpiryAfterChalkdStopped(t *testing.T) {
	s := trialServer(t)
	rec := recordTrial(t, s, nextConfig)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	s.mu.Lock()
	s.trial.ctx = ctx
	s.mu.Unlock()
	expire(s, rec)
	got, open, err := readTrial(s.Paths.StateDir)
	if err != nil || !open || !got.sameTrial(rec) {
		t.Errorf("after chalkd stopped the record is %+v, open %v, %v; want %+v", got, open, err, rec)
	}
	if v, _ := slot.Version(slotOf(t, s)); v != rec.Version {
		t.Errorf("the node runs %s, want %s", v, rec.Version)
	}
}

// TestTrialExpiryKeepsARecordItCannotRemove checks that the deadline is armed again if the record
// of an ended trial cannot be removed. Otherwise the trial would be lost.
func TestTrialExpiryKeepsARecordItCannotRemove(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes to read-only directories")
	}
	s := trialServer(t)
	s.trial.retryAfter = time.Hour
	rec := recordTrial(t, s, nextConfig)
	if err := slot.RestorePrevious(slotOf(t, s)); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Dir(filepath.Join(s.Paths.StateDir, trialFile))
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(dir, 0o755) })
	expire(s, rec)
	s.mu.Lock()
	armed := s.trial.timer != nil
	s.mu.Unlock()
	if !trialOpenOn(t, s) || !armed {
		t.Errorf("the record stays %v and the deadline is armed %v, want both", trialOpenOn(t, s), armed)
	}
}

// TestRestoreTrialAtBoot checks that the config from before an open trial is restored and the
// record removed. chalkos-config does this before it applies the slot. If the trial was never
// applied or has ended, the slot does not change. A record that cannot be read stays.
func TestRestoreTrialAtBoot(t *testing.T) {
	s := trialServer(t)
	rec := recordTrial(t, s, nextConfig)
	if err := RestoreTrialAtBoot(s.Paths.StateDir, s.Loader.Slots); err != nil {
		t.Fatal(err)
	}
	dir := slotOf(t, s)
	check := func(name string) {
		t.Helper()
		running, _ := slot.Version(dir)
		previous, _ := slot.Version(slot.Previous(dir))
		if running != rec.Previous || previous != rec.Version {
			t.Errorf("%s: the slot runs %s and keeps %s, want %s and %s", name, running, previous, rec.Previous, rec.Version)
		}
		if _, err := os.Stat(filepath.Join(s.Paths.StateDir, trialFile)); !os.IsNotExist(err) {
			t.Errorf("%s: the record stays: %v", name, err)
		}
	}
	check("an open trial")
	if err := RestoreTrialAtBoot(s.Paths.StateDir, s.Loader.Slots); err != nil {
		t.Errorf("without a record: %v", err)
	}
	check("without a record")
	if err := writeTrial(s.Paths.StateDir, rec); err != nil {
		t.Fatal(err)
	}
	if err := RestoreTrialAtBoot(s.Paths.StateDir, s.Loader.Slots); err != nil {
		t.Errorf("an ended trial: %v", err)
	}
	check("an ended trial")
	lost := rec
	lost.Version, lost.Previous = "other", "another"
	if err := writeTrial(s.Paths.StateDir, lost); err != nil {
		t.Fatal(err)
	}
	if err := RestoreTrialAtBoot(s.Paths.StateDir, s.Loader.Slots); err != nil {
		t.Errorf("a lost trial: %v", err)
	}
	check("a lost trial")
	write(t, filepath.Join(s.Paths.StateDir, trialFile), "{")
	if err := RestoreTrialAtBoot(s.Paths.StateDir, s.Loader.Slots); err == nil || !strings.Contains(err.Error(), "parse the trial record: ") {
		t.Errorf("a record that cannot be read: %v", err)
	}
	if got := readFile(t, filepath.Join(s.Paths.StateDir, trialFile)); got != "{" {
		t.Errorf("a record that cannot be read is %q, want it kept", got)
	}
}

// checkExpiredAtBoot checks that the boot kept the record rec with its deadline moved to the time
// of the boot. chalkd then rolls the trial back when it starts.
func checkExpiredAtBoot(t *testing.T, s *Server, rec trialRecord, booted time.Time) {
	t.Helper()
	r, open, err := readTrial(s.Paths.StateDir)
	if err != nil || !open {
		t.Fatalf("the record is gone: %v", err)
	}
	if r.Deadline.Before(booted) || r.Deadline.After(time.Now()) {
		t.Errorf("the deadline is %v, want the boot's time", r.Deadline)
	}
	r.Deadline = rec.Deadline
	if !r.sameTrial(rec) {
		t.Errorf("the record is %+v, want %+v with another deadline", r, rec)
	}
}

// TestRestoreTrialAtBootUnreadableSlot checks that if the trial's slot cannot be read, the record
// stays with its deadline moved to the time of the boot.
func TestRestoreTrialAtBootUnreadableSlot(t *testing.T) {
	s := trialServer(t)
	rec := recordTrial(t, s, nextConfig)
	version := filepath.Join(slotOf(t, s), "version")
	if err := os.Remove(version); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(version, 0o755); err != nil {
		t.Fatal(err)
	}
	booted := time.Now()
	if err := RestoreTrialAtBoot(s.Paths.StateDir, s.Loader.Slots); err == nil || !strings.Contains(err.Error(), "read the config of the trial's slot") {
		t.Errorf("err = %v, want the slot that cannot be read", err)
	}
	checkExpiredAtBoot(t, s, rec, booted)
}

// TestRollbackConfigRemovesAnUnreadableTrial checks that a rollback works with a trial record that
// cannot be read, and removes it. Every other change is refused in that state.
func TestRollbackConfigRemovesAnUnreadableTrial(t *testing.T) {
	s, _ := configServer(t)
	rec := recordTrial(t, s, nextConfig)
	write(t, filepath.Join(s.Paths.StateDir, trialFile), "{")
	want := "read the record of the config's trial: parse the trial record: "
	hint := "; other changes are refused until chalkctl config rollback n1 restores the previous config, which removes the record"
	if _, err := sendConfig(s, baseConfig); codeOf(err) != connect.CodeFailedPrecondition || reasonOf(err) != reason.TrialRecordUnreadable || !strings.Contains(err.Error(), want) || !strings.Contains(err.Error(), hint) {
		t.Errorf("a delivery: %v, want %q and %q", err, want, hint)
	}
	if _, err := sendRollback(s, rec.Previous); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(s.Paths.StateDir, trialFile)); !os.IsNotExist(err) {
		t.Errorf("the record stays: %v", err)
	}
	if v, _ := slot.Version(slotOf(t, s)); v != rec.Previous {
		t.Errorf("the node runs %s, want %s", v, rec.Previous)
	}
}

// TestRollbackConfigKeepsAnUnreadableTrialItCannotRollBack checks that an unreadable trial record
// stays if the rollback is refused. It is only removed after the config was rolled back.
func TestRollbackConfigKeepsAnUnreadableTrialItCannotRollBack(t *testing.T) {
	s, _ := configServer(t)
	recordTrial(t, s, nextConfig)
	write(t, filepath.Join(s.Paths.StateDir, trialFile), "{")
	if _, err := sendRollback(s, "v9"); codeOf(err) != connect.CodeFailedPrecondition {
		t.Errorf("a rollback to a config the node does not keep: %v, want it refused", err)
	}
	if got := readFile(t, filepath.Join(s.Paths.StateDir, trialFile)); got != "{" {
		t.Errorf("the record is %q, want it kept", got)
	}
}

// TestRollbackConfigFinishesAnUnreadableTrial checks a rollback to the version the slot already
// runs, with a trial record that cannot be read. A rollback at the deadline that failed after
// writing the slot leaves this state. The config is delivered again and the record is removed.
func TestRollbackConfigFinishesAnUnreadableTrial(t *testing.T) {
	s, _ := configServer(t)
	rec := recordTrial(t, s, nextConfig)
	if err := slot.RestorePrevious(slotOf(t, s)); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(s.Paths.StateDir, trialFile), "{")
	if _, err := sendRollback(s, rec.Previous); err != nil {
		t.Fatal(err)
	}
	if exists(filepath.Join(s.Paths.StateDir, trialFile)) {
		t.Error("the record stays")
	}
	checkRolledBack(t, s, rec)
}

// TestRestoreTrialAtBootFailing checks that if the trial's slot cannot be restored, the record
// stays with its deadline moved to the time of the boot. chalkd then rolls the trial back when it
// starts.
func TestRestoreTrialAtBootFailing(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes to read-only directories")
	}
	s := trialServer(t)
	rec := recordTrial(t, s, nextConfig)
	slots := filepath.Dir(slotOf(t, s))
	// No new link can be created here.
	if err := os.Chmod(slots, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(slots, 0o755) })
	booted := time.Now()
	if err := RestoreTrialAtBoot(s.Paths.StateDir, s.Loader.Slots); err == nil || !strings.Contains(err.Error(), "restore config "+rec.Previous) {
		t.Errorf("err = %v, want the failed restore", err)
	}
	if v, _ := slot.Version(slotOf(t, s)); v != rec.Version {
		t.Errorf("the node runs %s, want the config on trial", v)
	}
	checkExpiredAtBoot(t, s, rec, booted)
}

// failRestartOnce makes the next restart of demo.service fail.
func failRestartOnce(s *Server) *tooltest.Runner {
	r := s.Run.(*tooltest.Runner)
	r.Rules = append([]tooltest.Rule{{Prefix: "systemctl try-restart demo.service", Err: errors.New("exit status 1"), Times: 1}}, r.Rules...)
	return r
}

// openTrialOf delivers next on trial for an hour, with an hour between retries, and returns the
// trial's record.
func openTrialOf(t *testing.T, s *Server, next string) trialRecord {
	t.Helper()
	s.trial.retryAfter = time.Hour
	if _, err := sendTrial(s, next, time.Hour); err != nil {
		t.Fatal(err)
	}
	r, open, err := readTrial(s.Paths.StateDir)
	if err != nil || !open {
		t.Fatalf("no trial recorded: %v", err)
	}
	return r
}

// checkRolledBack checks that the slot runs the config from before the trial r, with the one on
// trial as its previous config.
func checkRolledBack(t *testing.T, s *Server, r trialRecord) {
	t.Helper()
	running, _ := slot.Version(slotOf(t, s))
	previous, _ := slot.Version(slot.Previous(slotOf(t, s)))
	if running != r.Previous || previous != r.Version {
		t.Errorf("the slot runs %s and keeps %s, want %s and %s", running, previous, r.Previous, r.Version)
	}
}

// TestTrialExpiryFinishesAFailedRestart checks a rollback at the deadline that wrote the slot but
// failed to restart demo.service. The slot runs the config from before the trial, while
// demo.service still runs the one on trial.
//
// The trial stays open, Status says that the rollback changed the node, and a confirmation is
// refused. The next attempt delivers the running config again, restarts demo.service and then ends
// the trial.
func TestTrialExpiryFinishesAFailedRestart(t *testing.T) {
	s := trialServer(t)
	first := openTrialOf(t, s, nextConfig)
	r := failRestartOnce(s)
	expire(s, first)
	rec, open, err := readTrial(s.Paths.StateDir)
	if err != nil || !open || !strings.Contains(rec.Error, "try-restart demo.service") || rec.Attempts != 1 || !rec.Changed {
		t.Fatalf("after a restart that failed the record is %+v, open %v, %v; want it open and changed", rec, open, err)
	}
	checkRolledBack(t, s, rec)
	if tr := statusOf(t, s).Trial; tr == nil || !tr.RollbackChanged || tr.Error != rec.Error {
		t.Errorf("status trial = %+v, want the failure that changed the node", tr)
	}
	err = sendConfirm(s, rec.Version)
	for _, want := range []string{"chalkd tries again each minute", "chalkctl config rollback n1 finishes it now"} {
		if codeOf(err) != connect.CodeFailedPrecondition || !strings.Contains(err.Error(), want) {
			t.Errorf("a confirmation: %v, want %q", err, want)
		}
	}
	r.ResetCalls()
	expire(s, rec)
	if trialOpenOn(t, s) {
		t.Error("the trial is open after the retry went through")
	}
	if !slices.Contains(r.Calls, "systemctl try-restart demo.service") {
		t.Errorf("the retry ran %v, want demo.service restarted", r.Calls)
	}
	checkRolledBack(t, s, rec)
}

// TestTrialExpiryUndoesAFailedTrialDelivery checks a trial whose delivery failed after it restarted
// demo.service with the config on trial. The rollback at the deadline restarts demo.service with
// the config from before the trial.
func TestTrialExpiryUndoesAFailedTrialDelivery(t *testing.T) {
	s := trialServer(t)
	s.trial.retryAfter = time.Hour
	writeContract(t, s, contract.EffectsFile, lateHookEffects)
	r := s.Run.(*tooltest.Runner)
	r.Rules = append([]tooltest.Rule{{Prefix: "hook", Err: errors.New("exit status 1"), Times: 1}}, r.Rules...)
	if _, err := sendTrial(s, nextConfig, time.Hour); err == nil || !strings.Contains(err.Error(), "stays on trial") {
		t.Fatalf("err = %v, want the hook's failure with the config on trial", err)
	}
	rec, open, err := readTrial(s.Paths.StateDir)
	if err != nil || !open {
		t.Fatalf("no trial recorded: %v", err)
	}
	r.ResetCalls()
	expire(s, rec)
	if trialOpenOn(t, s) {
		t.Error("the trial is open after its rollback")
	}
	if !slices.Contains(r.Calls, "systemctl try-restart demo.service") {
		t.Errorf("the rollback ran %v, want demo.service restarted", r.Calls)
	}
	checkRolledBack(t, s, rec)
}

// TestTrialDeliveryFailingWithAnUnreadableSlot checks a trial whose delivery failed and whose slot
// cannot be read afterwards. The trial stays open with its deadline armed. The error says that the
// slot could not be read and does not claim that the config on trial runs.
func TestTrialDeliveryFailingWithAnUnreadableSlot(t *testing.T) {
	s := trialServer(t)
	s.trial.retryAfter = time.Hour
	writeContract(t, s, contract.EffectsFile, lateHookEffects)
	r := s.Run.(*tooltest.Runner)
	r.Rules = append([]tooltest.Rule{{Prefix: "hook", Err: errors.New("exit status 1"), Times: 1}}, r.Rules...)
	version := filepath.Join(slotOf(t, s), "version")
	r.Before = func(line string) {
		if strings.HasPrefix(line, "hook") {
			if err := os.Remove(version); err != nil {
				t.Error(err)
			}
			if err := os.Mkdir(version, 0o755); err != nil {
				t.Error(err)
			}
		}
	}
	_, err := sendTrial(s, nextConfig, time.Hour)
	if err == nil || !strings.Contains(err.Error(), "but its slot could not be read") {
		t.Errorf("err = %v, want the slot that could not be read", err)
	}
	s.mu.Lock()
	armed := s.trial.timer != nil
	s.mu.Unlock()
	if !trialOpenOn(t, s) || !armed {
		t.Errorf("the trial is open %v and its deadline armed %v, want both", trialOpenOn(t, s), armed)
	}
}

// TestRollbackConfigFinishesATrialsRollback checks a rollback on request after the rollback at the
// deadline wrote the slot and then failed. The slot already runs the config from before the trial.
// It is delivered again, demo.service restarts and the trial ends.
func TestRollbackConfigFinishesATrialsRollback(t *testing.T) {
	s := trialServer(t)
	first := openTrialOf(t, s, nextConfig)
	r := failRestartOnce(s)
	expire(s, first)
	if !trialOpenOn(t, s) {
		t.Fatal("the trial ended with a restart that failed")
	}
	r.ResetCalls()
	if _, err := sendRollback(s, first.Previous); err != nil {
		t.Fatal(err)
	}
	if trialOpenOn(t, s) {
		t.Error("the trial is open after the rollback on request")
	}
	if !slices.Contains(r.Calls, "systemctl try-restart demo.service") {
		t.Errorf("the rollback ran %v, want demo.service restarted", r.Calls)
	}
	checkRolledBack(t, s, first)
}

// TestRollbackConfigDuringATrialTakesItsPrevious checks that during a trial, the only allowed
// rollback is to the config from before it. Once a rollback at the deadline has written the slot,
// the slot's previous config is the one on trial. Rolling back to that would apply it permanently.
func TestRollbackConfigDuringATrialTakesItsPrevious(t *testing.T) {
	s, r := configServer(t)
	rec := recordTrial(t, s, nextConfig)
	if err := slot.RestorePrevious(slotOf(t, s)); err != nil {
		t.Fatal(err)
	}
	r.ResetCalls()
	want := "config " + rec.Version + " is on trial, so a rollback delivers config " + rec.Previous + " from before it, not " + rec.Version
	if _, err := sendRollback(s, rec.Version); codeOf(err) != connect.CodeFailedPrecondition || !strings.Contains(err.Error(), want) {
		t.Errorf("err = %v, want %q", err, want)
	}
	if !trialOpenOn(t, s) {
		t.Error("the refusal ended the trial")
	}
	checkRolledBack(t, s, rec)
	if len(r.Calls) != 0 {
		t.Errorf("the refusal ran %v", r.Calls)
	}
}

// TestTrialFailingBeforeItsSlotIsFinished checks a trial whose delivery fails before it writes the
// slot. The running config is delivered again at once, so nothing of the config on trial stays
// applied, and no trial is open.
func TestTrialFailingBeforeItsSlotIsFinished(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes to read-only directories")
	}
	s := trialServer(t)
	slots := filepath.Dir(slotOf(t, s))
	// No new slot directory can be created here.
	if err := os.Chmod(slots, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(slots, 0o755) })
	base := hashOf(t, baseConfig)
	_, err := sendTrial(s, nextConfig, time.Hour)
	if err == nil || !strings.Contains(err.Error(), "store the config") || !strings.Contains(err.Error(), "config "+base+" is delivered again, and no trial is open") {
		t.Errorf("err = %v, want the slot's failure and the running config delivered again", err)
	}
	if trialOpenOn(t, s) {
		t.Error("the trial is open")
	}
	if exists(s.Paths.EffectsBaseline) {
		t.Error("the effects' baseline stays, so the delivery was not applied whole")
	}
	s.mu.Lock()
	armed := s.trial.timer != nil
	s.mu.Unlock()
	if armed {
		t.Error("a deadline is armed")
	}
	if v, _ := slot.Version(slotOf(t, s)); v != base {
		t.Errorf("the node runs %s, want %s", v, base)
	}
}

// TestTrialExpiryStaleDeadline checks that a deadline does nothing if a later one was armed. It
// neither rolls back the trial nor replaces the later deadline.
func TestTrialExpiryStaleDeadline(t *testing.T) {
	s := trialServer(t)
	rec := recordTrial(t, s, nextConfig)
	s.mu.Lock()
	s.armTrial(rec, time.Hour)
	stale := s.trial.armed
	s.armTrial(rec, time.Hour)
	timer := s.trial.timer
	s.mu.Unlock()
	s.expireTrial(rec.Version, rec.Deadline, stale)
	if !trialOpenOn(t, s) {
		t.Error("a stale deadline ended the trial")
	}
	if v, _ := slot.Version(slotOf(t, s)); v != rec.Version {
		t.Errorf("the node runs %s, want the config on trial", v)
	}
	s.mu.Lock()
	kept := s.trial.timer == timer
	s.mu.Unlock()
	if !kept {
		t.Error("a stale deadline replaced the one armed after it")
	}
}

// TestTrialExpiryTimesOut checks that a rollback at the deadline that exceeds its timeout counts as
// a failed attempt and is repeated.
func TestTrialExpiryTimesOut(t *testing.T) {
	s := trialServer(t)
	s.trial.timeout = time.Second
	first := openTrialOf(t, s, nextConfig)
	writeOutputs(t, s, map[string]outputs.Definition{
		"demo": demoOutput(t, s, `exec sleep 10`, ""), "networkd": networkdOutput(t, s), "chrony": chronyOutput(t, s),
	})
	expire(s, first)
	rec, open, err := readTrial(s.Paths.StateDir)
	if err != nil || !open || !strings.Contains(rec.Error, "its renderer did not finish") || rec.Attempts != 1 || rec.Changed {
		t.Fatalf("after a rollback that timed out the record is %+v, open %v, %v; want it open with one attempt", rec, open, err)
	}
	s.mu.Lock()
	armed := s.trial.timer != nil
	s.mu.Unlock()
	if !armed {
		t.Error("the retry is not armed")
	}
	if v, _ := slot.Version(slotOf(t, s)); v != rec.Version {
		t.Errorf("the node runs %s, want the config on trial", v)
	}
}

// TestChangesWaitForAnEndedTrialsRollback checks a delivery that finds a trial whose slot runs the
// config from before it, while an upgrade, an image rollback or a rollback at the deadline runs.
// The trial has to be finished before its record is removed, and the lock for that is taken. The
// delivery is refused with ABORTED.
func TestChangesWaitForAnEndedTrialsRollback(t *testing.T) {
	s, _ := configServer(t)
	rec := recordTrial(t, s, nextConfig)
	if err := slot.RestorePrevious(slotOf(t, s)); err != nil {
		t.Fatal(err)
	}
	s.upgrading.Lock()
	_, err := sendConfig(s, nextConfig)
	s.upgrading.Unlock()
	if codeOf(err) != connect.CodeAborted || !strings.Contains(err.Error(), "the trial of config "+rec.Version+" ended, and its record goes once the node delivered config "+rec.Previous+" again") {
		t.Errorf("err = %v, want the rollback to finish first", err)
	}
	if !trialOpenOn(t, s) {
		t.Error("the record is gone")
	}
}

// withDemoNameRule adds a rule on spec.name with the given message to the running image's Demo
// kind.
func withDemoNameRule(t *testing.T, s *Server, rule, message string) {
	t.Helper()
	name := filepath.Join(contract.SchemasDir, "demo.example.org_v1alpha1_Demo.json")
	raw := readFile(t, contractFile(s, name))
	with := strings.Replace(raw, `"name": { "type": "string", "description"`, `"name": { "type": "string", "x-chalkos-rules": [{"rule": "`+rule+`", "message": "`+message+`"}], "description"`, 1)
	if with == raw {
		t.Fatal("the Demo schema took no rule")
	}
	writeContract(t, s, name, with)
}

// TestTrialRollbackPassesOneWayRules checks that a trial can be rolled back, at its deadline or on
// request, even if the image's rules forbid the change back. The config from before the trial
// passed the rules when it was delivered, so rules that compare it with the config on trial are
// skipped. Rules that do not compare can still refuse the rollback. Outside a trial, every rule
// applies to a rollback.
func TestTrialRollbackPassesOneWayRules(t *testing.T) {
	const oneWay, message = `oldSelf != 'second' || self == 'second'`, "the name stays second once set"
	for name, end := range map[string]func(*Server, trialRecord) error{
		"at the deadline": func(s *Server, r trialRecord) error { expire(s, r); return nil },
		"on request": func(s *Server, r trialRecord) error {
			_, err := sendRollback(s, r.Previous)
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := trialServer(t)
			withDemoNameRule(t, s, oneWay, message)
			rec := openTrialOf(t, s, nextConfig)
			if err := end(s, rec); err != nil {
				t.Fatal(err)
			}
			if trialOpenOn(t, s) {
				r, _, _ := readTrial(s.Paths.StateDir)
				t.Fatalf("the trial is open: %s", r.Error)
			}
			checkRolledBack(t, s, rec)
		})
	}
	t.Run("a rule that does not compare", func(t *testing.T) {
		s := trialServer(t)
		rec := openTrialOf(t, s, nextConfig)
		withDemoNameRule(t, s, `self != 'first'`, "the name is not first")
		if _, err := sendRollback(s, rec.Previous); err == nil || !strings.Contains(err.Error(), "the name is not first") {
			t.Errorf("rollback = %v, want the rule's refusal", err)
		}
		if !trialOpenOn(t, s) {
			t.Error("the refusal ended the trial")
		}
	})
	t.Run("outside a trial", func(t *testing.T) {
		s, _ := configServer(t)
		withDemoNameRule(t, s, oneWay, message)
		if _, err := sendConfig(s, nextConfig); err != nil {
			t.Fatal(err)
		}
		if _, err := sendRollback(s, hashOf(t, baseConfig)); err == nil || !strings.Contains(err.Error(), message) {
			t.Errorf("rollback = %v, want the rule's refusal", err)
		}
	})
}
