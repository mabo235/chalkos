package chalkctl

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"google.golang.org/protobuf/types/known/structpb"

	hookv1 "github.com/chalkos-dev/chalkos/pkg/api/hook/v1"
	nodev1 "github.com/chalkos-dev/chalkos/pkg/api/node/v1"
	"github.com/chalkos-dev/chalkos/pkg/chalkctl/flavor"
	"github.com/chalkos-dev/chalkos/pkg/cli"
	"github.com/chalkos-dev/chalkos/pkg/client"
	"github.com/chalkos-dev/chalkos/pkg/hook"
	"github.com/chalkos-dev/chalkos/pkg/sdk"
	"github.com/chalkos-dev/chalkos/pkg/sdk/hookcall"
)

// hookRun is the run ID of every call that chalkctl node hook makes. The call's step identifies the
// call.
const hookRun = "chalkctl-node-hook"

// hookLogWait limits how long node hook waits for the call's last journal line after the answer. A
// replayed result never logs that line.
const hookLogWait = 5 * time.Second

type nodeHookFlags struct {
	node   nodeFlags
	args   []string
	staged bool
}

func (a *app) nodeHookCommand() *cobra.Command {
	var f nodeHookFlags
	cmd := a.command(&cobra.Command{
		Use:     "hook <node> <hook>",
		Short:   "Run one hook of a node's flavor",
		Long:    nodeHookLong,
		Example: nodeHookExample,
		Args:    cli.ExactArgs(2),
		// The node checks the role that each hook declares.
		Annotations: flavor.Meta{Credentials: flavor.Reader}.Annotations(),
	}, func(a *app, ctx context.Context, pos []string) error { return a.nodeHook(ctx, f, pos[0], pos[1]) })
	fs := cmd.Flags()
	f.node.RegisterClient(fs)
	f.node.RegisterRuns(fs)
	fs.StringArrayVar(&f.args, "arg", nil, "an argument of the hook as KEY=VALUE; a VALUE that parses as JSON, such as true, 3 or [\"a\"], is that value, any other a string (repeatable)")
	fs.BoolVar(&f.staged, "staged", false, "run the hook of the image staged in the node's inactive slot")
	return cmd
}

// nodeHook runs the hook on the node through HookService.Run and prints its journal lines and its
// answer. It takes a fence before a write hook, like any command that changes a node. It also takes
// one before a staged hook, because the node accepts staged calls only with a fence.
func (a *app) nodeHook(ctx context.Context, f nodeHookFlags, name, hookName string) error {
	args, err := hookArgs(f.args)
	if err != nil {
		return err
	}
	t, err := a.clientTarget(ctx, f.node, name)
	if err != nil {
		return err
	}
	var table *hook.Table
	if err := callNode(t, func(conn *client.Conn) error {
		contract := sdk.NodeContract
		if f.staged {
			contract = sdk.StagedContract
		}
		c, err := contract(ctx, conn, t.cluster.flavors, name)
		if err != nil {
			return err
		}
		if len(c.Hooks) == 0 {
			return fmt.Errorf("%s has no hooks: its image declares none", name)
		}
		table, err = hook.ParseTable(c.Hooks)
		return err
	}); err != nil {
		return err
	}
	_, schema, ok := table.Hook(hookName)
	if !ok {
		return fmt.Errorf("%s has no hook %s (it has: %s)", name, hookName, strings.Join(slices.Sorted(maps.Keys(table.Hooks)), ", "))
	}
	if f.staged || schema.Effect == hookv1.HookSchema_EFFECT_WRITE {
		var fz *fencing
		if ctx, fz, err = a.oneOff(ctx, t.nodes, f.node.NodeFlags, "node hook", name); err != nil {
			return err
		}
		defer fz.Close()
	}
	id := make([]byte, 8)
	rand.Read(id)
	callID := hex.EncodeToString(id)
	return callNode(t, func(conn *client.Conn) error {
		logCtx, stopLogs := context.WithCancel(ctx)
		defer stopLogs()
		logs := a.followHook(logCtx, conn, hookName, callID)
		answer, err := hookcall.Call(ctx, conn, hookcall.Request{
			Hook: hookName, Run: hookRun, Step: fmt.Sprintf("node-hook/%s/%s/%s", name, hookName, callID),
			Target: name, Args: args, Staged: f.staged, CallID: callID,
		})
		select {
		case <-logs:
		case <-time.After(hookLogWait):
		}
		// Stop the journal lines before printing the answer.
		stopLogs()
		<-logs
		return a.printHookAnswer(name, hookName, answer, err)
	})
}

// hookArgs converts the --arg values to the hook's arguments. A value that parses as JSON is passed
// as JSON, any other as a string.
func hookArgs(args []string) (*structpb.Struct, error) {
	m := map[string]any{}
	for _, a := range args {
		k, v, ok := strings.Cut(a, "=")
		if !ok || k == "" {
			return nil, cli.Usagef("--arg %q is no KEY=VALUE", a)
		}
		var value any
		if err := json.Unmarshal([]byte(v), &value); err != nil {
			value = v
		}
		m[k] = value
	}
	return structpb.NewStruct(m)
}

// followHook prints the journal lines of the call as "  HH:MM:SS <message>". It stops at the line
// with which chalkd ends every call, or when ctx ends, and then closes the returned channel.
//
// The stream opens in the background, because chalkd answers Logs only once the call has written a
// line. No line is missed, because journalctl starts at the first line of the boot.
func (a *app) followHook(ctx context.Context, conn *client.Conn, hookName, callID string) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		stream, err := conn.Logs(ctx, &nodev1.LogsRequest{CallId: callID, Follow: true})
		if err != nil {
			return
		}
		for {
			msg, err := stream.Receive()
			if err != nil {
				return
			}
			at, text := journalLine(msg.Line)
			if strings.HasPrefix(text, hookName+" answered ") || strings.HasPrefix(text, hookName+" failed: ") {
				return
			}
			fmt.Fprintf(a.stdout, "  %s %s\n", at, text)
		}
	}()
	return done
}

// journalLine splits a line of journalctl's short-iso output into the time, as HH:MM:SS, and the
// message.
func journalLine(line string) (string, string) {
	stamp, rest, _ := strings.Cut(line, " ")
	_, clock, _ := strings.Cut(stamp, "T")
	if len(clock) > 8 {
		clock = clock[:8]
	}
	if _, msg, ok := strings.Cut(rest, "]: "); ok {
		return clock, msg
	}
	return clock, rest
}

// printHookAnswer prints the node, the hook, its result and its message. It adds the delay of a
// retry or the reason of a denial, and the facts of an OK answer as indented JSON. The error of a
// failed hook contains its last log lines.
func (a *app) printHookAnswer(name, hookName string, answer *hookcall.Answer, err error) error {
	var line string
	denied, isDenied := errors.AsType[*hookcall.Denied](err)
	retry, isRetry := errors.AsType[*hookcall.Retry](err)
	switch {
	case isDenied:
		line = fmt.Sprintf("%s  %s  DENIED  %q %s", name, hookName, denied.Message, denied.Reason)
	case isRetry:
		line = fmt.Sprintf("%s  %s  RETRY  %q (retry in %s)", name, hookName, retry.Message, retry.After)
	case err != nil:
		return err
	default:
		line = fmt.Sprintf("%s  %s  OK  %q", name, hookName, answer.Message)
	}
	fmt.Fprintln(a.stdout, line)
	if answer != nil && len(answer.Facts) > 0 {
		data, err := json.MarshalIndent(answer.Facts, "", "  ")
		if err != nil {
			return err
		}
		fmt.Fprintf(a.stdout, "%s\n", data)
	}
	if isDenied {
		return cli.Status(1)
	}
	return nil
}
