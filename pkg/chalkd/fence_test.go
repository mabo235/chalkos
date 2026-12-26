package chalkd

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"connectrpc.com/connect/v2"

	nodev1 "github.com/chalkos-dev/chalkos/pkg/api/node/v1"
	"github.com/chalkos-dev/chalkos/pkg/chalkd/rpc"
	"github.com/chalkos-dev/chalkos/pkg/client"
	"github.com/chalkos-dev/chalkos/pkg/config/slot"
	"github.com/chalkos-dev/chalkos/pkg/fencefile"
	"github.com/chalkos-dev/chalkos/pkg/install"
	"github.com/chalkos-dev/chalkos/pkg/pki"
	"github.com/chalkos-dev/chalkos/pkg/reason"
	"github.com/chalkos-dev/chalkos/pkg/testwait"
	"github.com/chalkos-dev/chalkos/pkg/upgrade"
)

// fencedNode serves a normal-mode test server and returns it with an admin's connection.
func fencedNode(t *testing.T) (*Server, *client.Conn) {
	t.Helper()
	s, _ := newTestServer(t, normal, vda)
	c := newCreds(t)
	return s, dial(t, serve(t, s, c, c.pool), c.clients[pki.RoleAdmin])
}

// fencedCtx returns a context whose calls have the token and come from the test executor.
func fencedCtx(token string) context.Context {
	f, err := client.ParseFence(token)
	if err != nil {
		panic(err)
	}
	f.Executor = "chalkctl/test@host"
	return client.WithFence(context.Background(), f)
}

// readStoredFence reads the node's fence file, and returns nil if there is none.
func readStoredFence(t *testing.T, s *Server) *fencefile.Record {
	t.Helper()
	f, err := fencefile.Read(s.Paths.StateDir)
	if err != nil {
		t.Fatal(err)
	}
	return f
}

// fence calls Fence with ctx and returns its error.
func fence(ctx context.Context, conn *client.Conn) error {
	_, err := conn.Fence(ctx, &nodev1.FenceRequest{})
	return err
}

// The first token is stored, and an equal one passes. An older one is refused with the reason and
// its metadata. A call without a token is refused once the node has a fence.
func TestFenceAdmitsNewerTokens(t *testing.T) {
	s, conn := fencedNode(t)
	if err := fence(context.Background(), conn); err != nil {
		t.Fatalf("a call without a token before the first: %v", err)
	}
	if f := readStoredFence(t, s); f != nil {
		t.Fatalf("a call without a token stored %+v", f)
	}
	if err := fence(fencedCtx("lab/43"), conn); err != nil {
		t.Fatal(err)
	}
	f := readStoredFence(t, s)
	if f == nil || f.Cluster != "lab" || f.Generation != 43 || f.Executor != "chalkctl/test@host" || f.Accepted.IsZero() {
		t.Fatalf("stored %+v", f)
	}
	if err := fence(fencedCtx("lab/43"), conn); err != nil {
		t.Errorf("the same token again: %v", err)
	}
	err := fence(fencedCtx("lab/42"), conn)
	r, md := client.ReasonOf(err)
	if connect.CodeOf(err) != connect.CodeFailedPrecondition || r != reason.StaleFence || md["fence"] != "lab/42" || md["accepted"] != "lab/43" || md["acceptedAt"] == "" {
		t.Errorf("an older token: %v, %v %v", err, r, md)
	}
	if msg := err.Error(); !strings.Contains(msg, "fence lab/42 is older than lab/43, which ") || !strings.Contains(msg, " accepted at ") {
		t.Errorf("an older token's message: %v", err)
	}
	err = fence(context.Background(), conn)
	if r, md := client.ReasonOf(err); r != reason.FenceRequired || md["accepted"] != "lab/43" {
		t.Errorf("no token after the first: %v, %v %v", err, r, md)
	}
	if f := readStoredFence(t, s); f.Generation != 43 {
		t.Errorf("a refused call changed the fence to %+v", f)
	}
}

// Reads and calls on the console's socket are never fenced.
func TestFenceLeavesReadsAndTheConsoleAlone(t *testing.T) {
	s, conn := fencedNode(t)
	if err := fence(fencedCtx("lab/43"), conn); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Info(context.Background(), &nodev1.InfoRequest{}); err != nil {
		t.Errorf("Info without a token: %v", err)
	}
	if _, err := conn.Status(fencedCtx("lab/1"), &nodev1.StatusRequest{}); err != nil {
		t.Errorf("Status with an older token: %v", err)
	}
	s.ConsoleActions = true
	// The empty rollback passes the authorizer and is refused only because of its request.
	_, err := serveConsole(t, s).RollbackConfig(context.Background(), &nodev1.RollbackConfigRequest{})
	if connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Errorf("the console's rollback without a token: %v", err)
	}
}

// Fence raises the node's fence and returns it; Status reports it.
func TestFenceRPCAndStatus(t *testing.T) {
	_, conn := fencedNode(t)
	resp, err := conn.Fence(context.Background(), &nodev1.FenceRequest{})
	if err != nil || resp.Fence != nil {
		t.Fatalf("Fence without a token on a node without one: %v, %v", resp, err)
	}
	if resp, err = conn.Fence(fencedCtx("lab/7"), &nodev1.FenceRequest{}); err != nil || resp.Fence.GetGeneration() != 7 || resp.Fence.GetCluster() != "lab" {
		t.Fatalf("Fence lab/7: %v, %v", resp, err)
	}
	st, err := conn.Status(context.Background(), &nodev1.StatusRequest{})
	if err != nil || st.Fence.GetGeneration() != 7 || st.Fence.GetExecutor() != "chalkctl/test@host" || !st.Fence.GetAccepted().IsValid() {
		t.Errorf("Status's fence %v, %v", st.GetFence(), err)
	}
	if err := fence(fencedCtx("lab/6"), conn); !client.IsReason(err, reason.StaleFence) {
		t.Errorf("Fence lab/6: %v", err)
	}
}

// When calls with two tokens arrive at once, the higher token is stored and its calls pass. A call
// with the lower token is refused unless it ran first.
func TestFenceConcurrentTokens(t *testing.T) {
	s, conn := fencedNode(t)
	tokens := []string{"lab/5", "lab/9", "lab/5", "lab/9", "lab/5", "lab/9"}
	errs := make([]error, len(tokens))
	var wg sync.WaitGroup
	for i, token := range tokens {
		wg.Go(func() { errs[i] = fence(fencedCtx(token), conn) })
	}
	wg.Wait()
	if f := readStoredFence(t, s); f == nil || f.Generation != 9 {
		t.Errorf("stored %+v, want lab/9", f)
	}
	for i, token := range tokens {
		switch err := errs[i]; {
		case token == "lab/9" && err != nil:
			t.Errorf("a call with %s: %v", token, err)
		case token == "lab/5" && err != nil && !client.IsReason(err, reason.StaleFence):
			t.Errorf("a call with %s: %v, want it passed or refused as stale", token, err)
		}
	}
}

// A newer token can be admitted while an admitted call waits for another change. The waiting call
// is then refused when it gets the lock, before it changes anything.
func TestFenceCheckedAgainOnceTheCallHoldsTheLock(t *testing.T) {
	s, conn := fencedNode(t)
	s.mu.Lock()
	confirmed := make(chan error, 1)
	go func() {
		_, err := conn.ConfirmConfig(fencedCtx("lab/5"), &nodev1.ConfirmConfigRequest{Version: "v2"})
		confirmed <- err
	}()
	testwait.Eventually(t, "the confirmation is admitted", func() bool { return readStoredFence(t, s) != nil })
	if err := fence(fencedCtx("lab/6"), conn); err != nil {
		t.Fatal(err)
	}
	s.mu.Unlock()
	err := <-confirmed
	if r, md := client.ReasonOf(err); r != reason.StaleFence || md["fence"] != "lab/5" || md["accepted"] != "lab/6" {
		t.Errorf("the waiting call: %v, %v %v", err, r, md)
	}
}

// fenceStill refuses a call admitted without a token once the node accepted one, and passes it
// again after the console cleared the fence. It passes a call admitted with a token while the node
// has that token or none.
func TestFenceStill(t *testing.T) {
	s, _ := fencedNode(t)
	none, err := s.admitFence("", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.admitFence("lab/5", "x"); err != nil {
		t.Fatal(err)
	}
	if r, md := client.ReasonOf(rpc.Codes(nil).Error(s.fenceStill(none))); r != reason.FenceRequired || md["accepted"] != "lab/5" {
		t.Errorf("admitted without a token, then lab/5: %v %v", r, md)
	}
	five, _ := client.ParseFence("lab/5")
	five.Executor = "x"
	if err := s.fenceStill(five); err != nil {
		t.Errorf("admitted with lab/5, which the node holds: %v", err)
	}
	if err := s.clearFence(); err != nil {
		t.Fatal(err)
	}
	if err := s.fenceStill(none); err != nil {
		t.Errorf("admitted without a token, the fence cleared: %v", err)
	}
}

// If a newer token arrives while a reboot waits for a change to end, the reboot is refused and the
// node stays up.
func TestFenceCheckedAgainBeforeAReboot(t *testing.T) {
	s, conn := fencedNode(t)
	s.RebootNode = func() error { t.Error("the node rebooted"); return nil }
	s.mu.Lock()
	rebooted := make(chan error, 1)
	go func() {
		_, err := conn.Reboot(fencedCtx("lab/5"), &nodev1.RebootRequest{})
		rebooted <- err
	}()
	testwait.Eventually(t, "the reboot is admitted", func() bool { return readStoredFence(t, s) != nil })
	if err := fence(fencedCtx("lab/6"), conn); err != nil {
		t.Fatal(err)
	}
	s.mu.Unlock()
	if err := <-rebooted; !client.IsReason(err, reason.StaleFence) {
		t.Errorf("the waiting reboot: %v", err)
	}
	if !s.upgrading.TryLock() || !s.mu.TryLock() {
		t.Fatal("the refused reboot kept the changes' locks")
	}
}

// An upgrade's Install must not activate its image if a newer token arrived during the upload. The
// check is CheckStaged of the upgrade.Node from bootDisk.installNode. The fake install replaces
// writing the image and then calls that check, as Activate does.
func TestFenceCheckedAgainBeforeAnUpgradeActivates(t *testing.T) {
	s, conn := fencedNode(t)
	fakeImageSlots(t, s).install = func(ctx context.Context, _ upgrade.Header, _, _ string, _ bool, r io.Reader) (upgrade.Result, imageConfig, error) {
		io.Copy(io.Discard, r)
		n, err := bootDisk{s}.installNode(ctx)
		if err == nil && n.CheckStaged == nil {
			err = errors.New("the install's node activates without checking the call's token")
		}
		if err != nil {
			t.Error(err)
			return upgrade.Result{}, imageConfig{}, err
		}
		if err := n.CheckStaged([]byte{1, 2}); err != nil {
			t.Errorf("before the newer token: %v", err)
		}
		if _, err := s.admitFence("lab/6", "chalkctl/bob@x2"); err != nil {
			t.Error(err)
			return upgrade.Result{}, imageConfig{}, err
		}
		err = n.CheckStaged([]byte{1, 2})
		if !client.IsReason(err, reason.StaleFence) {
			t.Errorf("after the newer token: %v", err)
		}
		return upgrade.Result{}, imageConfig{}, &upgrade.StagedError{Result: upgrade.Result{Entry: ".staged-chalkos_2.efi"}, Err: err}
	}
	stream, err := conn.Upgrade(fencedCtx("lab/5"))
	if err != nil {
		t.Fatal(err)
	}
	_, err = sendAll(t, stream, &nodev1.UpgradeRequest{Message: &nodev1.UpgradeRequest_Header{Header: &nodev1.UpgradeHeader{Image: &nodev1.ImageHeader{ImageId: "chalkos", RootHash: []byte{1, 2}}}}})
	if !client.IsReason(err, reason.StaleFence) {
		t.Errorf("the upgrade: %v", err)
	}
}

// An upgrade must not write the image's config slot, nor use up the pending config, if a newer token
// arrived while the image checked the config. The refusal is no refusal of the config, so an image
// that is already staged is not retired.
func TestFenceCheckedAgainBeforeAnUpgradeWritesTheConfig(t *testing.T) {
	s, _ := configServer(t)
	sendPending(t, s, nextConfig)
	admitted, err := s.admitFence("lab/5", "chalkctl/alice@x1")
	if err != nil {
		t.Fatal(err)
	}
	ctx := rpc.WithFenceCheck(context.Background(), func() error { return s.fenceStill(admitted) })
	if _, err := s.admitFence("lab/6", "chalkctl/bob@x2"); err != nil {
		t.Fatal(err)
	}
	_, err = s.stageConfig(ctx, imageWith(t, s, fixtureSchemas(t), ""), "/nix/store/x", "metal", newImage, "", "")
	if err == nil || !client.IsReason(rpc.Codes(nil).Error(err), reason.StaleFence) || strings.Contains(err.Error(), "does not suit") {
		t.Errorf("err = %v, want the stale token", err)
	}
	if _, refused := errors.AsType[*upgrade.CheckError](checkError(err)); refused {
		t.Errorf("checkError(%v) is a refusal of the config", err)
	}
	if v, err := slot.Version(slot.Dir(s.Loader.Slots, newImage)); err != nil || v != "" {
		t.Errorf("the image's slot has config %q, %v; want none", v, err)
	}
	if v := pendingVersion(t, s); v != hashOf(t, nextConfig) {
		t.Errorf("pending version = %q, want it kept", v)
	}
}

// An unreadable fence file refuses every fenced call. The error has the file and the way out: the
// console's action if the image allows it, otherwise a reinstall.
func TestFenceRefusesWhileTheFileIsUnreadable(t *testing.T) {
	for _, tc := range []struct {
		actions   bool
		way, none string
	}{
		{true, `the console's "Clear the fence" action removes`, "reinstall"},
		{false, "until it is reinstalled from the installer", "Clear the fence"},
	} {
		s, conn := fencedNode(t)
		s.ConsoleActions = tc.actions
		write(t, s.fenceFile(), "{\"cluster\":")
		err := fence(fencedCtx("lab/1"), conn)
		if connect.CodeOf(err) != connect.CodeFailedPrecondition || !strings.Contains(err.Error(), s.fenceFile()) ||
			!strings.Contains(err.Error(), tc.way) || strings.Contains(err.Error(), tc.none) {
			t.Errorf("a fenced call with the console's actions %v: %v", tc.actions, err)
		}
	}
}

// The console can clear the fence, even an unreadable one, and calls without a token pass again. A
// call over the network may not clear it.
func TestConsoleClearsTheFence(t *testing.T) {
	for _, corrupt := range []bool{false, true} {
		s, conn := fencedNode(t)
		s.ConsoleActions = true
		if err := fence(fencedCtx("lab/43"), conn); err != nil {
			t.Fatal(err)
		}
		_, err := conn.Fence(fencedCtx("lab/43"), &nodev1.FenceRequest{Clear: true})
		if connect.CodeOf(err) != connect.CodePermissionDenied {
			t.Errorf("a clear over the network: %v", err)
		}
		if corrupt {
			write(t, s.fenceFile(), "not json")
		}
		resp, err := serveConsole(t, s).Fence(context.Background(), &nodev1.FenceRequest{Clear: true})
		if err != nil || resp.Fence != nil {
			t.Fatalf("the console's clear (corrupt %v): %v, %v", corrupt, resp, err)
		}
		if _, err := os.Stat(s.fenceFile()); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("the fence file after a clear: %v", err)
		}
		if err := fence(context.Background(), conn); err != nil {
			t.Errorf("a call without a token after a clear: %v", err)
		}
		if err := fence(fencedCtx("lab/2"), conn); err != nil {
			t.Errorf("an older token after a clear: %v", err)
		}
	}
}

// The console may not clear the fence if the image turns its actions off.
func TestConsoleClearsTheFenceOnlyWithActions(t *testing.T) {
	s, _ := fencedNode(t)
	_, err := serveConsole(t, s).Fence(context.Background(), &nodev1.FenceRequest{Clear: true})
	if connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Errorf("a clear with the console's actions off: %v", err)
	}
}

// If a token cannot be stored, the call is refused and the error has the file.
func TestFenceRefusesWhenItCannotPersist(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes into a read-only directory")
	}
	s, conn := fencedNode(t)
	if err := fence(fencedCtx("lab/1"), conn); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Dir(s.fenceFile())
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(dir, 0o700) })
	if err := fence(fencedCtx("lab/2"), conn); err == nil || !strings.Contains(err.Error(), "chalkd/fence.json") {
		t.Errorf("a token that cannot be stored: %v", err)
	}
}

// A malformed token is reported as the client's error.
func TestFenceRefusesAMalformedToken(t *testing.T) {
	_, conn := fencedNode(t)
	ctx := client.WithFence(context.Background(), client.Fence{Cluster: "", Generation: 3})
	if err := fence(ctx, conn); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Errorf("a token without a cluster: %v", err)
	}
}

// An install passes the installing call's token on in its request, which writes it to the new
// STATE. An install without a token writes none.
func TestInstallSeedsTheFence(t *testing.T) {
	for _, tc := range []struct {
		ctx  context.Context
		want uint64
	}{{fencedCtx("lab/12"), 12}, {context.Background(), 0}} {
		s, _ := newTestServer(t, maintenance, vda)
		var got install.Request
		s.InPlace = func(_ context.Context, req install.Request, _ []byte) error { got = req; return nil }
		c := newCreds(t)
		conn := dial(t, serve(t, s, c, nil), nil)
		stream, err := conn.Install(tc.ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := sendAll(t, stream, &nodev1.InstallRequest{Message: &nodev1.InstallRequest_Header{Header: header(t, &nodev1.InstallHeader_InPlace{InPlace: &nodev1.InPlace{}})}}); err != nil {
			t.Fatal(err)
		}
		if tc.want == 0 {
			if got.Fence != nil {
				t.Errorf("an install without a token seeds %+v", got.Fence)
			}
			continue
		}
		if f := got.Fence; f == nil || f.Generation != tc.want || f.Cluster != "lab" || f.Executor != "chalkctl/test@host" || f.Accepted.IsZero() {
			t.Errorf("seeded %+v", f)
		}
	}
}

// An install refuses a malformed token before it takes a lock or checks the config.
func TestInstallRefusesAMalformedTokenFirst(t *testing.T) {
	s, _ := newTestServer(t, maintenance, vda)
	s.InPlace = func(context.Context, install.Request, []byte) error { t.Error("installed"); return nil }
	conn := dial(t, serve(t, s, newCreds(t), nil), nil)
	s.mu.Lock()
	defer s.mu.Unlock()
	stream, err := conn.Install(client.WithFence(context.Background(), client.Fence{Cluster: "", Generation: 3}))
	if err != nil {
		t.Fatal(err)
	}
	_, err = sendAll(t, stream, &nodev1.InstallRequest{Message: &nodev1.InstallRequest_Header{Header: header(t, &nodev1.InstallHeader_InPlace{InPlace: &nodev1.InPlace{}})}})
	if connect.CodeOf(err) != connect.CodeInvalidArgument || !strings.Contains(err.Error(), client.FenceHeader) {
		t.Errorf("an install with a malformed token: %v", err)
	}
}

// ctxAs returns a context whose calls have the token and come from executor. An empty executor is
// not sent.
func ctxAs(token, executor string) context.Context {
	f, err := client.ParseFence(token)
	if err != nil {
		panic(err)
	}
	f.Executor = executor
	return client.WithFence(context.Background(), f)
}

// A token equal to the node's passes only from the executor that sent it first. From another
// executor, or without one, it is refused as stale. Two executors that took the same generation
// therefore cannot both run.
func TestFenceRefusesAnEqualTokenOfAnotherExecutor(t *testing.T) {
	s, conn := fencedNode(t)
	if err := fence(ctxAs("lab/41", "chalkctl/alice@x1#3f9a"), conn); err != nil {
		t.Fatal(err)
	}
	if err := fence(ctxAs("lab/41", "chalkctl/alice@x1#3f9a"), conn); err != nil {
		t.Errorf("the same executor again: %v", err)
	}
	err := fence(ctxAs("lab/41", "chalkctl/bob@y2#77c1"), conn)
	r, md := client.ReasonOf(err)
	if connect.CodeOf(err) != connect.CodeFailedPrecondition || r != reason.StaleFence || md["fence"] != "lab/41" || md["accepted"] != "lab/41" || md["acceptedAt"] == "" {
		t.Errorf("another executor's equal token: %v, %v %v", err, r, md)
	}
	if err == nil || !strings.Contains(err.Error(), "fence lab/41 is held by chalkctl/alice@x1#3f9a, which ") || !strings.Contains(err.Error(), "; take a newer one") {
		t.Errorf("the message: %v", err)
	}
	if err := fence(ctxAs("lab/41", ""), conn); !client.IsReason(err, reason.StaleFence) {
		t.Errorf("an equal token without an executor: %v", err)
	}
	if f := readStoredFence(t, s); f.Executor != "chalkctl/alice@x1#3f9a" {
		t.Errorf("the refusals changed the fence to %+v", f)
	}
}

// fenceStill refuses an admitted call if another executor now has the same generation. This can
// happen when the console clears the fence and that executor raises it again.
func TestFenceStillRefusesAnEqualTokenOfAnotherExecutor(t *testing.T) {
	s, _ := fencedNode(t)
	alice, err := s.admitFence("lab/41", "chalkctl/alice@x1#3f9a")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.fenceStill(alice); err != nil {
		t.Fatalf("while alice holds it: %v", err)
	}
	if err := s.clearFence(); err != nil {
		t.Fatal(err)
	}
	if _, err := s.admitFence("lab/41", "chalkctl/bob@y2#77c1"); err != nil {
		t.Fatal(err)
	}
	if r, _ := client.ReasonOf(rpc.Codes(nil).Error(s.fenceStill(alice))); r != reason.StaleFence {
		t.Errorf("alice's call once bob holds lab/41: %v", r)
	}
}

// A dry run of ApplyConfig changes nothing, so it is not fenced. It passes without a token or with
// an older one, and a newer one does not change the node's fence. A real delivery still needs a
// token.
func TestFenceSkipsADryRun(t *testing.T) {
	s, _ := configServer(t)
	c := newCreds(t)
	conn := dial(t, serve(t, s, c, c.pool), c.clients[pki.RoleAdmin])
	if err := fence(fencedCtx("lab/43"), conn); err != nil {
		t.Fatal(err)
	}
	next := strings.Replace(baseConfig, "name: first", "name: second", 1)
	for name, ctx := range map[string]context.Context{
		"no token":            context.Background(),
		"an older token":      fencedCtx("lab/1"),
		"a newer token":       fencedCtx("lab/99"),
		"another's equal one": ctxAs("lab/43", "chalkctl/bob@y2#77c1"),
	} {
		if _, err := conn.ApplyConfig(ctx, &nodev1.ApplyConfigRequest{Config: next, DryRun: true}); err != nil {
			t.Errorf("a dry run with %s: %v", name, err)
		}
	}
	if f := readStoredFence(t, s); f.Generation != 43 || f.Executor != "chalkctl/test@host" {
		t.Errorf("the dry runs changed the fence to %+v", f)
	}
	if _, err := conn.ApplyConfig(context.Background(), &nodev1.ApplyConfigRequest{Config: next}); !client.IsReason(err, reason.FenceRequired) {
		t.Errorf("a delivery without a token: %v", err)
	}
}
