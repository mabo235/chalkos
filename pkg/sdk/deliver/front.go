package deliver

import (
	"cmp"
	"context"
	"fmt"
	"time"

	nodev1 "github.com/chalkos-dev/chalkos/pkg/api/node/v1"
	"github.com/chalkos-dev/chalkos/pkg/client"
	"github.com/chalkos-dev/chalkos/pkg/clustersecrets"
	"github.com/chalkos-dev/chalkos/pkg/config"
	"github.com/chalkos-dev/chalkos/pkg/orchestration"
	"github.com/chalkos-dev/chalkos/pkg/sdk"
	"github.com/chalkos-dev/chalkos/pkg/sdk/engine"
	"github.com/chalkos-dev/chalkos/pkg/sdk/flavor"
	sdkmaterials "github.com/chalkos-dev/chalkos/pkg/sdk/materials"
	"github.com/chalkos-dev/chalkos/pkg/storage"
)

// Options control a delivery. They correspond to the flags of chalkctl config apply.
type Options struct {
	// Staged delivers the config to the image staged in the inactive slot. That is the image the
	// cluster files give the node, and it checks the config again. Without a staged image, the node
	// keeps the config pending for the next upgrade.
	Staged bool
	// Diff shows what the delivery would change and builds no request. DryRun makes the node check
	// the config like a delivery without keeping anything, so it carries no materials.
	Diff, DryRun bool
	// Materials delivers the node's materials, with fresh leaves, even if the node already has
	// them.
	Materials bool
	// IgnoreRevoked delivers to a node even if its name's cutoff revokes its certificate.
	// IgnoreReadiness turns the node's failed runtime readiness checks into warnings.
	IgnoreRevoked, IgnoreReadiness bool
	// Try is how long the config is on trial; zero applies it for good. IgnoreUnits are the units
	// that the trial's health check ignores.
	Try         time.Duration
	IgnoreUnits []string
	// Ordered is set when the run changes versions that the cluster orders its nodes by. Patches
	// returns the merge patches of the stage a node is in. Both come from the engine's plan:
	// Engine.Ordered and Engine.Patches.
	Ordered bool
	Patches func(node string) []orchestration.StagePatch
}

// stagePatches returns the merge patches that the run's stage gives the node, if any.
func (o Options) stagePatches(node string) []orchestration.StagePatch {
	if o.Patches == nil {
		return nil
	}
	return o.Patches(node)
}

// Output receives what a front end reports. A command prints it and a controller records it. Every
// callback is optional.
type Output struct {
	// Checked receives each local report, including on failure. A run can check
	// the same node several times. This does not signal observed readiness.
	Checked func(node string, report sdk.CheckReport)
	// Say receives a progress line and Warn a warning, like those of engine.Engine.
	Say, Warn func(format string, args ...any)
	// WarnOnce receives a warning that several nodes may cause but that should be shown only once,
	// for example from the materials preflight.
	WarnOnce func(warning string)
	// Diff receives the whole diff of a node's config, for Options.Diff, Options.DryRun and
	// Upgrade.Diff.
	Diff func(node string, changes Changes)
	// Applied receives the node's answer to a delivery, which says what changed.
	Applied func(node string, resp *nodev1.ApplyConfigResponse)
}

func (o Output) say(format string, args ...any) {
	if o.Say != nil {
		o.Say(format, args...)
	}
}

func (o Output) warn(format string, args ...any) {
	if o.Warn != nil {
		o.Warn(format, args...)
	}
}

func (o Output) warnOnce(warning string) {
	if o.WarnOnce != nil {
		o.WarnOnce(warning)
	}
}

func (o Output) diff(node string, changes Changes) {
	if o.Diff != nil {
		o.Diff(node, changes)
	}
}

func (o Output) applied(node string, resp *nodev1.ApplyConfigResponse) {
	if o.Applied != nil {
		o.Applied(node, resp)
	}
}

// Fallback returns the secret for the fallback keyslot of a node's new encrypted volumes. fallback
// is the storage fallback in the config, storage.FallbackRecoveryKey or storage.FallbackPassword.
type Fallback func(ctx context.Context, node, fallback string) (string, error)

// fallbackOf returns the fallback secret that a delivery enrolls on the node, or "" if it enrolls
// none. That depends on the volumes in the node's status st and on the storage section of its
// config. The secret comes from give.
func fallbackOf(ctx context.Context, give Fallback, st *nodev1.StatusResponse, node string, section storage.Section) (string, error) {
	var existing []string
	for _, v := range st.Volumes {
		existing = append(existing, v.Name)
	}
	if !FallbackNeeded(section, existing, "") {
		return "", nil
	}
	if give == nil {
		return "", fmt.Errorf("%s enrolls the fallback secret of a new encrypted volume, and nothing gives it", node)
	}
	return give(ctx, node, section.Fallback)
}

// Front is the front end for delivering the cluster files' config through the engine, as chalkctl
// config apply does. It checks each node's config against its image and its rules and reports what
// changes. It cuts the node's materials when they changed, and builds the request. Set its fields
// before the run, and Options.Ordered and Options.Patches once the engine has planned it.
type Front struct {
	Cluster *Cluster
	// Secrets is the cluster's secrets store. It is nil with credentials that contain none, such as
	// a client file. Then no materials are cut, and no cutoff or declared material is checked.
	Secrets  *clustersecrets.Secrets
	Options  Options
	Output   Output
	Fallback Fallback
	// One is set for a new delivery to a single node. Options.Try then refuses a node that already
	// runs the config. It is not set for a resumed run, whose node may run the config from its own
	// trial.
	One bool
}

var (
	_ engine.FrontEnd  = (*Front)(nil)
	_ engine.Refresher = (*Front)(nil)
)

// Prepared is a delivery that Front prepared for a node. It holds the request, the config it
// delivers and the node's status before the delivery.
type Prepared struct {
	Request  *nodev1.ApplyConfigRequest
	Delivery sdk.Delivery
	Status   *nodev1.StatusResponse
}

func (*Front) BeforeStage(context.Context, *client.Conn, string) error { return nil }
func (*Front) Progress(string, uint64) func(uint64)                    { return nil }

// Version returns the version of the cluster files' config for the node, after checking it against
// the node's image.
func (f *Front) Version(ctx context.Context, conn *client.Conn, name string) (string, error) {
	ct, err := sdk.NodeContract(ctx, conn, f.Cluster.Flavors(), name)
	if err != nil {
		return "", err
	}
	d, _, err := f.Cluster.stageDelivery(ctx, f.Output, conn, name, ct, f.Options.stagePatches(name))
	return d.Version, err
}

// check refuses a node that is not in the cluster, and secrets that belong to another cluster.
func (f *Front) check(name string) error {
	if err := f.Cluster.Node(name); err != nil {
		return err
	}
	if f.Secrets != nil {
		return RequireSecretsOf(f.Cluster, *f.Secrets)
	}
	return nil
}

// Refresh reports whether a node that already runs the config still needs its materials. This is
// the case when Options.Materials asks for them, or when the node does not hold its current ones.
func (f *Front) Refresh(ctx context.Context, conn *client.Conn, name string) (bool, error) {
	if err := f.check(name); err != nil || f.Options.Diff || f.Options.DryRun {
		return false, err
	}
	ct, err := sdk.NodeContract(ctx, conn, f.Cluster.Flavors(), name)
	if err != nil {
		return false, err
	}
	st, err := conn.Status(ctx, &nodev1.StatusRequest{})
	if err != nil {
		return false, err
	}
	// The engine only asks about a node that already runs the config. A trial of one node needs a
	// config that changes something.
	if f.Options.Try > 0 && f.One {
		return false, &flavor.NodeError{Node: name, Err: fmt.Errorf("%s runs config %s already; --try needs a config that changes it", name, st.ConfigVersion), Named: true}
	}
	docs, err := f.Cluster.Documents(name)
	if err != nil {
		return false, err
	}
	ms, err := f.materials(name, ct, st, docs)
	return ms != nil, err
}

// Delivery prepares the node's delivery with a trial of length try.
func (f *Front) Delivery(ctx context.Context, conn *client.Conn, name string, try time.Duration) (*nodev1.ApplyConfigRequest, engine.DeliveredConfig, error) {
	if err := f.check(name); err != nil {
		return nil, engine.DeliveredConfig{}, err
	}
	g := *f
	g.Options.Try = try
	p, err := g.Prepare(ctx, conn, name)
	if err != nil {
		return nil, engine.DeliveredConfig{}, err
	}
	return p.Request, engine.DeliveredConfig{Version: p.Delivery.Version, Running: p.Status.ConfigVersion}, nil
}

// Applied passes on the node's answer to a delivery.
func (f *Front) Applied(name string, resp *nodev1.ApplyConfigResponse) { f.Output.applied(name, resp) }

// Finish returns err unchanged.
func (*Front) Finish(_ context.Context, _ string, err error) error { return err }

// Prepare prepares the delivery of the cluster files' config to the node behind conn. It checks the
// config against the node's image and its rules, reports what changes and gets the fallback secret.
// It adds the node's materials when they changed or Options.Materials asks for them, and builds the
// request. A node whose certificate is revoked by a cutoff is refused unless Options.IgnoreRevoked
// is set. With Options.Diff, Prepare shows the diff and returns nil.
func (f *Front) Prepare(ctx context.Context, conn *client.Conn, name string) (*Prepared, error) {
	o := f.Options
	// The staged image is the image the cluster files give the node, and the node checks the config
	// against it again. Without a staged image, the node keeps the config pending for the next
	// upgrade's image.
	var (
		c   sdk.Contract
		err error
	)
	if o.Staged {
		c, err = f.Cluster.ImageContract(name)
	} else {
		c, err = sdk.NodeContract(ctx, conn, f.Cluster.Flavors(), name)
	}
	if err != nil {
		return nil, err
	}
	d, _, err := f.Cluster.stageDelivery(ctx, f.Output, conn, name, c, o.stagePatches(name))
	if err != nil {
		return nil, err
	}
	for _, w := range d.Unpinned {
		f.Output.warn("%s: %s", name, w)
	}
	st, err := conn.Status(ctx, &nodev1.StatusRequest{})
	if err != nil {
		return nil, err
	}
	// A revoked node gets nothing, not even a dry run, which would send it the config and the
	// fallback secret. A diff sends nothing, so it is allowed.
	if !o.Diff {
		if _, err := CheckCutoff(ctx, conn, f.Secrets, name, o.IgnoreRevoked); err != nil {
			return nil, err
		}
	}
	// A node gets nothing if its image declares a material missing from the secrets. A dry run and
	// a diff deliver no materials, so they are not checked.
	if !o.Diff && !o.DryRun {
		// With Staged, the messages name the staged image, which is not the one the node runs.
		image, rootHash := cmp.Or(c.Name, name+"'s image"), st.GetBoot().GetRunning().GetRootHash()
		if o.Staged {
			image, rootHash = name+"'s staged image", st.GetBoot().GetStaged().GetRootHash()
			if !f.Cluster.Partial() {
				if p := f.Cluster.Fleet().Pool(name); p != nil {
					image = p.Spec.ImageName
				}
			}
		}
		warnings, err := CheckDeclared(f.Cluster, f.Secrets, ImageLabel(image, rootHash), c)
		if err != nil {
			return nil, err
		}
		for _, w := range warnings {
			f.Output.warnOnce(w)
		}
	}
	// The node refuses every delivery while a config is on trial. A diff changes nothing, so it is
	// allowed.
	if !o.Diff {
		if err := engine.TrialOpen(name, st); err != nil {
			return nil, err
		}
	}
	if o.Try > 0 && st.ConfigVersion == d.Version {
		return nil, &flavor.NodeError{Node: name, Err: fmt.Errorf("%s runs config %s already; --try needs a config that changes it", name, d.Version), Named: true}
	}
	// A unit that failed before the trial prevents its confirmation, even a later explicit one,
	// unless the unit recovers or is ignored.
	if o.Try > 0 {
		if w := FailedUnitsWarning(st.FailedUnits, o.IgnoreUnits); w != "" {
			f.Output.warn("%s: %s", name, w)
		}
	}
	// Without a staged image, the config is kept pending for the next upgrade. The diff then
	// compares with the pending config, or with the running one if there is none.
	pending := o.Staged && st.Boot.GetStaged() == nil
	nodeDocs, err := sdk.SlotConfig(ctx, conn, o.Staged)
	if err == nil && pending && nodeDocs.Len() == 0 {
		nodeDocs, err = sdk.SlotConfig(ctx, conn, false)
	}
	if err != nil {
		return nil, flavor.Named(name, err)
	}
	changes := Compare(nodeDocs, config.Redact(d.Documents))
	f.Output.say("%s: %s", name, changes.Summary())
	if o.Diff || o.DryRun {
		f.Output.diff(name, changes)
	}
	if o.Diff {
		return nil, nil
	}
	// The change rules compare with the config of the running slot, as the node does on delivery,
	// even when the delivery is for the staged image.
	baseline := nodeDocs
	if o.Staged {
		if baseline, err = sdk.SlotConfig(ctx, conn, false); err != nil {
			return nil, flavor.Named(name, err)
		}
	}
	if err := sdk.CheckRules(c, d.Redacted, baseline, name); err != nil {
		return nil, &flavor.NodeError{Node: name, Err: err, Refused: true}
	}
	// Some fields must be the same on every node of a cluster, as marked by this node's image or
	// another's. Compare them with the values the cluster files give every other node.
	warnings, err := f.Cluster.FixedAcross(c, name, f.Cluster.NodeNames())
	for _, w := range warnings {
		f.Output.warn("%s: %s", name, w)
	}
	if err != nil {
		return nil, &flavor.NodeError{Node: name, Err: err, Refused: true}
	}
	// A pending config carries no fallback secret. The upgrade that adds an encrypted volume brings
	// it. If the staged image has disappeared by now, the node keeps the config pending and refuses
	// the secret. Running the delivery again then succeeds.
	var fallback string
	if !pending {
		if fallback, err = fallbackOf(ctx, f.Fallback, st, name, d.Identity.Storage); err != nil {
			return nil, err
		}
	}
	docs, err := f.Cluster.Documents(name)
	if err != nil {
		return nil, err
	}
	ms, err := f.materials(name, c, st, docs)
	if err != nil {
		return nil, err
	}
	// A dry run sends no materials, but the checks above still ran.
	if o.DryRun {
		ms = nil
	}
	req := &nodev1.ApplyConfigRequest{
		Config: d.Text, FallbackSecret: fallback, Materials: ms,
		Staged: o.Staged, DryRun: o.DryRun, IgnoreReadiness: o.IgnoreReadiness,
	}
	if o.Try > 0 {
		req.IgnoreUnits = o.IgnoreUnits
	}
	return &Prepared{Request: req, Delivery: d, Status: st}, nil
}

// materials returns the materials that a delivery to the node carries, or nil. c is the contract
// the node reports and st its status. The materials are sent in these cases:
//
//   - Options.Materials asks for them.
//   - The node does not hold its current materials.
//   - The node reports granted units as pending. The delivery restarts them.
//   - A leaf on the node is due. The delivery issues it anew.
//
// The materials are cut by the declarations of the image that the cluster files give the node. The
// front end reads them itself, so a node never chooses what it receives. A staged config carries no
// materials, and without secrets there is nothing to cut.
func (f *Front) materials(name string, c sdk.Contract, st *nodev1.StatusResponse, docs []config.Document) (*nodev1.Materials, error) {
	o := f.Options
	if o.Staged || f.Secrets == nil {
		if o.Materials {
			return nil, fmt.Errorf("%s: --materials needs the secrets file", name)
		}
		return nil, nil
	}
	d, err := NodeDeclarations(f.Cluster, name, c, "cluster files that name the node's image")
	if err != nil {
		return nil, err
	}
	var comp *orchestration.Compiled
	if d != nil {
		if comp, err = f.Cluster.Descriptor(name); err != nil {
			return nil, flavor.Named(name, err)
		}
	}
	s := *f.Secrets
	now := time.Now()
	cut, err := sdkmaterials.For(f.Cluster.Flavors(), comp, s, d, name, docs, now)
	switch {
	case err != nil:
		return nil, flavor.Named(name, err)
	case cut == nil && o.Materials:
		return nil, fmt.Errorf("%s: its image declares no materials", name)
	case cut == nil:
		return nil, nil
	}
	if held := st.GetMaterials(); held != nil && held.GetCluster() == cut.GetCluster() && held.GetStoreVersion() > cut.GetStoreVersion() {
		return nil, fmt.Errorf("%s holds materials of store version %d, newer than the secrets file's %d; use the current secrets file", name, held.GetStoreVersion(), cut.GetStoreVersion())
	}
	held := sdkmaterials.Held(st.GetMaterials(), cut)
	current := sdkmaterials.Current(st.GetMaterials(), cut, d, now)
	pending := len(st.GetMaterials().GetPendingUnits()) > 0
	switch {
	case o.Materials:
	case current && !pending:
		return nil, nil
	case held && (o.Try > 0 || o.IgnoreReadiness):
		// The node has its materials. Only pending units or a due leaf are left, and a later
		// delivery restarts or renews them. A trial delivers only config.
		return nil, nil
	case held:
		// Delivering the materials restarts the granted units that still use the old files and
		// issues a due leaf anew.
		return cut, nil
	}
	// A trial delivers only config, because a rollback would not remove the materials. A run that
	// changes ordered versions puts the coordinators on trial and refuses --materials. Their
	// materials must therefore be delivered first, from cluster files that change none of those
	// versions.
	switch {
	case o.Try > 0 && o.Ordered:
		return nil, fmt.Errorf("%s does not hold its current materials, and the config changes versions the cluster orders its nodes by, which it gets on trial; deliver its materials first with chalkctl config apply %s --materials from cluster files that keep the versions the nodes run", name, name)
	case o.Try > 0:
		return nil, fmt.Errorf("%s does not hold its current materials; deliver them first with chalkctl config apply %s --materials", name, name)
	}
	if o.IgnoreReadiness {
		return nil, fmt.Errorf("%s does not hold its current materials, and --ignore-readiness delivers config alone; deliver them first with chalkctl config apply %s --materials", name, name)
	}
	return cut, nil
}

func (o Output) check(ctx context.Context, ct sdk.Contract, node string, docs []config.Document) (sdk.Delivery, error) {
	if o.Checked == nil {
		return sdk.Check(ctx, ct, node, docs)
	}
	d, r, err := sdk.CheckWithReport(ctx, ct, node, docs)
	o.Checked(node, r)
	return d, err
}
