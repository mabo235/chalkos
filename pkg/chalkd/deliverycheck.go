package chalkd

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/types/known/structpb"

	hookv1 "github.com/chalkos-dev/chalkos/pkg/api/hook/v1"
	nodev1 "github.com/chalkos-dev/chalkos/pkg/api/node/v1"
	"github.com/chalkos-dev/chalkos/pkg/chalkd/rpc"
	"github.com/chalkos-dev/chalkos/pkg/config"
	"github.com/chalkos-dev/chalkos/pkg/contract"
	"github.com/chalkos-dev/chalkos/pkg/hook"
	"github.com/chalkos-dev/chalkos/pkg/materials"
	"github.com/chalkos-dev/chalkos/pkg/reason"
)

// hookSource is the image whose hooks run. For the running image, store and system are empty. For
// another image, such as a staged one, store is where its store is mounted and system is its NixOS
// system.
type hookSource struct {
	table         *hook.Table
	store, system string
}

// runningHooks returns the running image's hooks.
func (s *Server) runningHooks() hookSource { return hookSource{table: s.HookTable} }

// inPlaceHooks returns the running image's hooks for an install in place. That install runs in
// maintenance mode, where chalkd serves no hooks, so they are read from the image's contract
// directory.
func (s *Server) inPlaceHooks() (hookSource, error) {
	if s.HookTable != nil {
		return s.runningHooks(), nil
	}
	dir := contract.DefaultDir
	if c := s.Loader.Contract; c != nil && c.Dir != "" {
		dir = c.Dir
	}
	data, err := os.ReadFile(filepath.Join(dir, hook.TableFile))
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return hookSource{}, nil
	case err != nil:
		return hookSource{}, err
	}
	table, err := hook.ParseTable(data)
	if err != nil {
		return hookSource{}, fmt.Errorf("the running image's %w", err)
	}
	return hookSource{table: table}, nil
}

// imageHooks returns the hooks of the image in the store st, whose NixOS system is system. An image
// without a hook table has none.
func imageHooks(st imageStore, system string) (hookSource, error) {
	data, err := st.ReadFile(filepath.Join(system, contract.DefaultDir, hook.TableFile))
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return hookSource{}, nil
	case err != nil:
		return hookSource{}, fmt.Errorf("read the image's hooks: %w", err)
	}
	table, err := hook.ParseTable(data)
	if err != nil {
		return hookSource{}, rpc.Errorf(connect.CodeFailedPrecondition, "the image's %w", err)
	}
	return hookSource{table: table, store: st.Dir(), system: system}, nil
}

// checkDelivery runs the delivery check of the image in src, if it has one, and returns its
// warnings. It runs before the delivery d to the node called node changes anything. The caller
// holds s.mu.
//
// The check can refuse the delivery in three ways:
//   - It denies: a failed precondition with the check's reason.
//   - It answers RETRY: the node is busy, with the reason chalkos.dev/DELIVERY_BUSY.
//   - It fails: the reason is chalkos.dev/HOOK_FAILED.
func (s *Server) checkDelivery(ctx context.Context, src hookSource, node string, d hook.Delivery) ([]string, error) {
	name := ""
	if src.table != nil {
		name = src.table.Points.DeliveryCheck
	}
	if name == "" {
		return nil, nil
	}
	entry, schema, _ := src.table.Hook(name)
	d.APIVersion = hook.DeliveryAPIVersion
	args, err := deliveryArgs(d)
	if err != nil {
		return nil, err
	}
	if err := s.checkSchema(src.table, name, "args", schema.Args, args); err != nil {
		return nil, fmt.Errorf("the delivery check %s: its arguments: %w", name, err)
	}
	version := "keep"
	if d.Config != nil {
		version = d.Config.Version
	}
	req := &hookv1.RunRequest{Hook: name, Run: "delivery-" + version, Step: "delivery/" + node + "/" + name, Target: node, Args: args, Attempt: 1}
	c := hookCall{s: s, req: req, table: src.table, entry: entry, schema: schema, store: src.store, system: src.system, id: newCallID(), self: node}
	resp, err := c.run(ctx)
	if notStarted, ok := errors.AsType[*notStartedError](err); ok {
		return nil, notStarted.err
	}
	if err != nil {
		return nil, rpc.ReasonWith(connect.CodeInternal, reason.HookFailed, map[string]string{"hook": name, "callId": c.id}, "the delivery check %s failed: %v", name, err)
	}
	who := src.table.Flavor + "/" + name
	switch resp.Result {
	case hookv1.RunResponse_RESULT_DENIED:
		r := reason.Reason{Domain: resp.GetReason().GetDomain(), Name: resp.GetReason().GetReason()}
		return nil, rpc.ReasonWith(connect.CodeFailedPrecondition, r, resp.GetReason().GetMetadata(), "the delivery was refused by %s: %s: %s; nothing on the node changed", who, r, resp.Message)
	case hookv1.RunResponse_RESULT_RETRY:
		after := resp.GetRetryAfter().AsDuration()
		return nil, rpc.ReasonWith(connect.CodeAborted, reason.DeliveryBusy, map[string]string{"hook": name, "retryAfter": after.String()},
			"%s: %s (retry in %v)", who, resp.Message, after)
	}
	var facts hook.DeliveryFacts
	if f := resp.GetFacts(); f != nil {
		b, err := f.MarshalJSON()
		if err != nil {
			return nil, err
		}
		if err := json.Unmarshal(b, &facts); err != nil {
			return nil, fmt.Errorf("the delivery check %s: its facts: %w", name, err)
		}
	}
	for i, w := range facts.Warnings {
		facts.Warnings[i] = who + ": " + w
	}
	return facts.Warnings, nil
}

// deliveryArgs converts d to a hook's arguments.
func deliveryArgs(d hook.Delivery) (*structpb.Struct, error) {
	b, err := json.Marshal(d)
	if err != nil {
		return nil, err
	}
	var args structpb.Struct
	if err := args.UnmarshalJSON(b); err != nil {
		return nil, err
	}
	return &args, nil
}

// deliveryConfig returns the version and redacted documents that a delivery check gets. It returns
// nil if there are no documents.
func deliveryConfig(version string, docs []config.Document) *hook.DeliveryConfig {
	if docs == nil {
		return nil
	}
	return &hook.DeliveryConfig{Version: version, Documents: config.Redact(docs).Objects()}
}

// deliveryMaterials returns the delivered materials for a delivery check, without keys and secret
// values. It returns nil if there are no materials.
func deliveryMaterials(ms *nodev1.Materials) *hook.DeliveryMaterials {
	if ms == nil {
		return nil
	}
	d := &hook.DeliveryMaterials{Cluster: ms.Cluster, Items: map[string]hook.DeliveryMaterial{}}
	for _, m := range ms.Materials {
		item := hook.DeliveryMaterial{Type: m.Type, Digest: materials.Digest(m)}
		switch m.Type {
		case "x509-ca":
			item.Certificate, item.WithKey = publicPEM(m.Current)
		case "leaf":
			item.Certificate, item.WithKey = publicPEM(m.Leaf)
		case "signing-key":
			_, item.WithKey = publicPEM(m.Current)
		default:
			// A named-symmetric-key and a random value are secrets as a whole, so only their
			// presence is reported.
			item.WithKey = true
		}
		d.Items[m.Name] = item
	}
	return d
}

// publicPEM returns the certificates in the PEM data and whether it also contains a private key.
func publicPEM(data []byte) (certs string, key bool) {
	var b strings.Builder
	for {
		var block *pem.Block
		block, data = pem.Decode(data)
		if block == nil {
			return b.String(), key
		}
		switch {
		case block.Type == "CERTIFICATE":
			b.Write(pem.EncodeToMemory(block))
		case strings.HasSuffix(block.Type, "PRIVATE KEY"):
			key = true
		}
	}
}

// cluster returns the node's cluster after the trust bundle delivered is applied. delivered is nil
// if the delivery has none. The result is empty for a node that trusts no node issuer.
func (s *Server) cluster(delivered *nodev1.TrustBundle) string {
	switch {
	case delivered != nil:
		return delivered.Cluster
	case s.Certificate != nil:
		return s.Certificate.Cluster()
	}
	return ""
}

// heldTrust returns the node's current trust in the form a delivery check gets.
func (s *Server) heldTrust() hook.DeliveryTrust {
	if s.Certificate == nil {
		return hook.DeliveryTrust{}
	}
	return hook.DeliveryTrust{Cluster: s.Certificate.Cluster(), ClusterCA: s.Certificate.ClusterCA()}
}
