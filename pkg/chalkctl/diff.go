package chalkctl

import (
	"context"
	"io"

	nodev1 "github.com/chalkos-dev/chalkos/pkg/api/node/v1"
	"github.com/chalkos-dev/chalkos/pkg/client"
	"github.com/chalkos-dev/chalkos/pkg/config"
	"github.com/chalkos-dev/chalkos/pkg/sdk"
	"github.com/chalkos-dev/chalkos/pkg/sdk/deliver"
)

// configDiff gives deliver.Changes the method names that chalkctl's rollback and tests use.
type configDiff struct{ deliver.Changes }

// diffConfig compares node, the documents of a slot, with want.
func diffConfig(node, want config.Redacted) configDiff {
	return configDiff{deliver.Compare(node, want)}
}

func (c configDiff) summary() string                          { return c.Summary() }
func (c configDiff) write(w io.Writer)                        { c.Write(w) }
func (c configDiff) writeRemoved(w io.Writer, removed string) { c.WriteRemoved(w, removed) }

// slotConfig asks a node for the config of its running or staged slot.
func slotConfig(ctx context.Context, conn *client.Conn, staged bool) (config.Redacted, error) {
	return sdk.SlotConfig(ctx, conn, staged)
}

// getConfig asks a node for the documents that the request selects.
func getConfig(ctx context.Context, conn *client.Conn, req *nodev1.GetConfigRequest) (config.Redacted, error) {
	return sdk.GetConfig(ctx, conn, req)
}
