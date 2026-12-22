// Package fixture has the hooks of the test image's fixture hook program:
//
//   - echo, a read hook, and settle, a write hook that retries once
//   - refuse, which always denies
//   - token, which takes a credential
//   - peek, which shows what its unit's sandbox lets it see
//   - check-delivery, the image's delivery check
//   - status and status-admin, the status hooks of the chalktest flavor
//   - agent-status and agent-dial, thin clients of the chalktest agent
//   - material-digest, which reads a material granted to it
package fixture

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/chalkos-dev/chalkos/pkg/hook"
	"github.com/chalkos-dev/chalkos/pkg/hook/display"
	"github.com/chalkos-dev/chalkos/test/fixtures/agent/sock"
)

type echoArgs struct {
	Message string `json:"message"`
}

// Peers of echoFacts is always nil, which is encoded as null.
type echoFacts struct {
	Message string   `json:"message"`
	Self    string   `json:"self"`
	Peers   []string `json:"peers"`
}

type tokenArgs struct {
	Token string `json:"token" chalkos:"credential"`
}

type peekArgs struct {
	Path string `json:"path"`
}

// peekFacts has the entries of a directory, or the error from reading it. It also has the
// capability bounding set of the hook's process in hex, from /proc/self/status.
type peekFacts struct {
	Entries            []string `json:"entries"`
	Error              string   `json:"error,omitempty"`
	CapabilityBounding string   `json:"capabilityBounding"`
}

type dialArgs struct {
	Address string `json:"address"`
}

type digestFacts struct {
	Digest string `json:"digest"`
}

type countFacts struct {
	Attempt uint32 `json:"attempt"`
}

// Handlers returns the fixture's hooks.
func Handlers() []hook.Handler {
	return []hook.Handler{
		hook.Read("echo", func(_ context.Context, c hook.Call, a echoArgs) hook.Result[echoFacts] {
			slog.Info("echo", "message", a.Message, "attempt", c.Attempt)
			return hook.OK(echoFacts{Message: a.Message, Self: c.Self}, "echoed %q", a.Message)
		}),
		hook.Write("settle", func(_ context.Context, c hook.Call, _ hook.None) hook.Result[countFacts] {
			if c.Attempt < 2 {
				return hook.Retry[countFacts](time.Second, "settling, attempt %d", c.Attempt)
			}
			return hook.OK(countFacts{Attempt: c.Attempt}, "settled at attempt %d", c.Attempt)
		}),
		hook.Read("refuse", func(context.Context, hook.Call, hook.None) hook.Result[hook.None] {
			return hook.Denied[hook.None]("NOT_TODAY", "the fixture refuses")
		}, hook.Reasons("NOT_TODAY")),
		hook.Read("peek", func(_ context.Context, _ hook.Call, a peekArgs) hook.Result[peekFacts] {
			f := peekFacts{Entries: []string{}}
			entries, err := os.ReadDir(a.Path)
			if err != nil {
				f.Error = err.Error()
			}
			for _, e := range entries {
				f.Entries = append(f.Entries, e.Name())
			}
			if status, err := os.ReadFile("/proc/self/status"); err == nil {
				for line := range strings.Lines(string(status)) {
					if v, ok := strings.CutPrefix(line, "CapBnd:"); ok {
						f.CapabilityBounding = strings.TrimSpace(v)
					}
				}
			}
			return hook.OK(f, "%s holds %d entries", a.Path, len(f.Entries))
		}),
		hook.Read("token", func(_ context.Context, _ hook.Call, a tokenArgs) hook.Result[hook.None] {
			slog.Info("logging in")
			return hook.OK(hook.None{}, "logged in")
		}),
		hook.DeliveryCheck("check-delivery", checkDelivery, hook.Reasons("REFUSED")),
		hook.Read("agent-status", func(ctx context.Context, _ hook.Call, _ hook.None) hook.Result[sock.Status] {
			var st sock.Status
			if err := sock.Ask(ctx, sock.Path, sock.Request{Op: sock.OpStatus}, &st); err != nil {
				return hook.Retry[sock.Status](time.Second, "the agent does not answer: %v", err)
			}
			return hook.OK(st, "the agent on %s reloaded %d times", st.Node, st.Reloads)
		}),
		hook.Read("agent-dial", func(ctx context.Context, _ hook.Call, a dialArgs) hook.Result[sock.Dial] {
			var d sock.Dial
			if err := sock.Ask(ctx, sock.Path, sock.Request{Op: sock.OpDial, Address: a.Address}, &d); err != nil {
				return hook.Denied[sock.Dial]("UNREACHABLE", "the agent at %s: %v", a.Address, err)
			}
			return hook.OK(d, "reached the agent of %s", d.Peer)
		}, hook.Reasons("UNREACHABLE")),
		hook.Read("material-digest", func(context.Context, hook.Call, hook.None) hook.Result[digestFacts] {
			value, err := os.ReadFile(filepath.Join(os.Getenv("CREDENTIALS_DIRECTORY"), TokenCredential))
			if err != nil {
				return hook.Denied[digestFacts]("NO_TOKEN", "%v", err)
			}
			sum := sha256.Sum256(value)
			return hook.OK(digestFacts{Digest: hex.EncodeToString(sum[:8])}, "the token's digest")
		}, hook.Reasons("NO_TOKEN")),
		hook.Read("status", func(_ context.Context, c hook.Call, _ hook.None) hook.Result[display.Status] {
			return hook.OK(Status(c.Self), "")
		}),
		hook.Read("status-admin", func(context.Context, hook.Call, hook.None) hook.Result[display.Status] {
			return hook.OK(display.Status{Blocks: []display.Block{{Line: "credentials: the fixture holds none"}}}, "")
		}),
	}
}

// TokenCredential is the credential with the material chalktestToken, which material-digest reads.
const TokenCredential = "material_chalktestToken.value"

// RefusedMessage is the message of a Greeting that the delivery check refuses.
const RefusedMessage = "refuse this delivery"

// BusyFile is a file that makes the delivery check answer that the node is busy while it exists.
const BusyFile = "/run/chalktest-busy"

// checkDelivery refuses config with a Greeting whose message is RefusedMessage. It answers that the
// node is busy while BusyFile exists.
func checkDelivery(_ context.Context, _ hook.Call, d hook.Delivery) hook.Result[hook.DeliveryFacts] {
	if d.Config != nil {
		for _, doc := range d.Config.Documents {
			spec, _ := doc["spec"].(map[string]any)
			if doc["kind"] == "Greeting" && spec["message"] == RefusedMessage {
				return hook.Denied[hook.DeliveryFacts]("REFUSED", "the fixture refuses a Greeting of %q", RefusedMessage)
			}
		}
	}
	if _, err := os.Stat(BusyFile); err == nil {
		return hook.Retry[hook.DeliveryFacts](time.Second, "%s exists", BusyFile)
	}
	return hook.OK(hook.DeliveryFacts{}, "%s delivery checked", d.Phase)
}

// Status returns the chalktest flavor's status of the node self: a line, and a table of the
// fixture's hooks.
func Status(self string) display.Status {
	return display.Status{Blocks: []display.Block{
		{Line: "fixture: answering on " + self},
		{Line: "hooks:", Table: &display.Table{
			Columns: []string{"HOOK", "EFFECT"},
			Rows:    [][]string{{"echo", "read"}, {"settle", "write"}, {"refuse", "read"}},
		}},
	}}
}
