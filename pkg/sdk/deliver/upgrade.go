package deliver

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect/v2"

	nodev1 "github.com/chalkos-dev/chalkos/pkg/api/node/v1"
	"github.com/chalkos-dev/chalkos/pkg/client"
	"github.com/chalkos-dev/chalkos/pkg/config"
	"github.com/chalkos-dev/chalkos/pkg/pki"
	"github.com/chalkos-dev/chalkos/pkg/sdk"
	"github.com/chalkos-dev/chalkos/pkg/sdk/engine"
	"github.com/chalkos-dev/chalkos/pkg/sdk/flavor"
	"github.com/chalkos-dev/chalkos/pkg/storage"
)

// Upgrade is the front end for upgrading a cluster's nodes through the engine, as chalkctl upgrade
// does. It chooses the nodes and the image each one gets, and decides whether the run delivers
// config. It also gets the fallback secrets, and reports what the config changes when the engine
// stages a node's image. Set its fields before Find. Engine is the engine that uses this front end.
type Upgrade struct {
	// Live delivers only config, for the image a node already runs, when a stage of the run's plan
	// asks for it.
	Live    *Front
	Cluster *Cluster
	Engine  *engine.Engine
	// Resume is the upgrade whose live config stage Find may encounter
	// on trial. Pass the same record as Request.Resume when planning.
	Resume *engine.Record
	// Nodes reaches the cluster's nodes.
	Nodes  flavor.Nodes
	Output Output
	// Sent returns a callback that receives how much of an image the engine has sent to a node. It
	// may be nil.
	Sent func(node string, total uint64) func(sent uint64)
	// Fallback returns the fallback secret of a node whose config adds an encrypted volume.
	Fallback Fallback
	// Role is the role of the run's credentials. Below admin, a node accepts no config with an
	// upgrade, so the run withholds it. Each node then gives the new image its pending config, or
	// else its current one.
	Role pki.Role
	// Recovery recovers the named nodes without the cluster's rollout checks or flavor
	// coordination.
	Recovery bool
	// Given is the image for every node. If nil, each node gets its pool's image. Pools, keyed by
	// pool, holds images that replace Given for the nodes of a pool.
	Given Given
	Pools map[string]Given
	// CheckGiven refuses Given if it does not fit the cluster, for example an image of another
	// flavor. It may be nil.
	CheckGiven func(img Given) error
	// Open opens the image directory dir of the cluster files for node's pool. It refuses a
	// directory that contains another build than its name says. If nil, image directories are
	// refused; a controller does not read them.
	Open func(ctx context.Context, node, dir string) (Image, error)

	// images holds each node's image. groups holds the same nodes grouped by image.
	images map[string]Image
	groups []*Group
	// diffing is set while Diff runs, which changes nothing.
	diffing bool
}

var _ engine.FrontEnd = (*Upgrade)(nil)

// Group is the nodes that get the same image. The image is Given, one of Pools, or the one the
// cluster files give their pool.
type Group struct {
	Name, Platform string
	Nodes          []string
	Image          Image
	// key distinguishes groups. It is the image directory, the reference of a registry image, the
	// pool for an image of Pools, or empty for Given. dir is the image directory that Open opens.
	key, dir string
}

// BeforeStage reports what the node's config changes.
func (u *Upgrade) BeforeStage(ctx context.Context, conn *client.Conn, name string) error {
	_, err := u.configChanges(ctx, conn, name)
	return err
}

// Version calls Live. A stage of the run's plan can deliver only config, for the image a node
// already runs. Version, Delivery, Applied and Finish pass such a delivery on to Live.
func (u *Upgrade) Version(ctx context.Context, conn *client.Conn, name string) (string, error) {
	return u.Live.Version(ctx, conn, name)
}

func (u *Upgrade) Delivery(ctx context.Context, conn *client.Conn, name string, try time.Duration) (*nodev1.ApplyConfigRequest, engine.DeliveredConfig, error) {
	return u.Live.Delivery(ctx, conn, name, try)
}

func (u *Upgrade) Applied(name string, resp *nodev1.ApplyConfigResponse) { u.Live.Applied(name, resp) }

func (u *Upgrade) Finish(ctx context.Context, name string, err error) error {
	return u.Live.Finish(ctx, name, err)
}

// Progress reports through Sent how much of an image the engine has sent.
func (u *Upgrade) Progress(name string, total uint64) func(uint64) {
	if u.Sent == nil {
		return nil
	}
	return u.Sent(name, total)
}

// Images returns the image that Find chose for each node.
func (u *Upgrade) Images() map[string]Image { return u.images }

// Groups returns the nodes that Find chose, grouped by image and in key order.
func (u *Upgrade) Groups() []*Group { return u.groups }

// Close closes the images that Find opened from image directories.
func (u *Upgrade) Close() {
	for _, g := range u.groups {
		if g.dir != "" && g.Image != nil {
			g.Image.Close()
		}
	}
}

// Find chooses the nodes to upgrade and groups them by the image they get. candidates are the named
// nodes, or every node that may be upgraded if none is named. Find asks every candidate what it
// runs before anything is sent to a node.
//
//   - With Given and no named node, it chooses only the nodes that run an image of Given's name,
//     and the nodes of the pools in Pools.
//   - A node of a pool in Pools gets that image. Without Given, every other node gets its pool's
//     image. A node whose platform differs from its pool's image stops the run.
//   - With Given, a node on another platform or of another architecture is skipped and reported. It
//     stops the run if it was named.
//   - A node may get an image with another name than the one it runs. Find reports this. The node
//     checks its config against the image before the image becomes the next boot.
//
// Find opens each group's image directory with Open. It returns the nodes to upgrade and what it
// read from every node it asked. A second call closes the images opened before and chooses again
// from the start.
func (u *Upgrade) Find(ctx context.Context, named, candidates []string) (nodes []string, observed map[string]engine.Observation, err error) {
	c := u.Cluster
	if u.Resume != nil && (u.Resume.Kind != engine.KindUpgrade || u.Resume.Cluster != c.Name()) {
		return nil, nil, errors.New("resume needs an upgrade of this cluster")
	}
	if len(candidates) == 0 && c.Partial() {
		return nil, nil, errors.New("without cluster files, give each node's address with --address NODE=ADDR")
	}
	// A second Find starts over, so close what the last one opened.
	u.Close()
	u.images, u.groups = map[string]Image{}, nil
	groups := map[string]*Group{}
	// skipped lists the skipped nodes by what their image was built for: the platform or the
	// architecture of Given or, without Given, of the image in Pools.
	skipped := map[string][]string{}
	skip := func(name, has, needs string) error {
		if len(named) > 0 {
			return fmt.Errorf("%s runs on %s; the image is built for %s", name, has, needs)
		}
		skipped[needs] = append(skipped[needs], fmt.Sprintf("%s (%s)", name, has))
		return nil
	}
	// Only the nodes themselves can tell which of them are coordinators in a partial cluster.
	observed = map[string]engine.Observation{}
	for _, name := range candidates {
		if err := c.Node(name); err != nil {
			return nil, nil, err
		}
		o, err := u.Engine.Observe(ctx, name, !u.Recovery)
		if err != nil {
			return nil, nil, err
		}
		info, st := o.Info, o.Status
		observed[name] = o
		// Without Given, a node gets its pool's image, which must be built for the node's platform.
		if u.Given == nil {
			if err := c.SamePlatform(name, info.Platform); err != nil {
				return nil, nil, err
			}
		}
		img, pool := u.imageOf(name)
		if img != nil && len(named) == 0 && pool == "" && info.Image != img.ImageName() {
			continue
		}
		if img != nil && info.Platform != img.Platform() {
			if err := skip(name, info.Platform, img.Platform()); err != nil {
				return nil, nil, err
			}
			continue
		}
		if img != nil {
			has, needs := info.GetArchitecture(), img.Header().GetArchitecture()
			if has != "" && needs != "" && has != needs {
				if err := skip(name, has, needs); err != nil {
					return nil, nil, err
				}
				continue
			}
		}
		g, err := u.groupOf(name, img, pool)
		if err != nil {
			return nil, nil, err
		}
		if groups[g.key] == nil {
			groups[g.key] = g
		}
		g = groups[g.key]
		// A staged upgrade may have sent config before its reboot stage.
		// Resume settles that trial before any image can be changed.
		if err := u.Resume.CheckTrial(name, st); err != nil {
			return nil, nil, err
		}
		nodes = append(nodes, name)
		if info.Image != "" && info.Image != g.Name {
			u.Output.say("%s runs the image %s; it gets %s", name, info.Image, g.Name)
		}
		g.Nodes = append(g.Nodes, name)
	}
	for _, built := range slices.Sorted(maps.Keys(skipped)) {
		u.Output.say("skipping %s: the image is built for %s", strings.Join(skipped[built], ", "), built)
	}
	if len(nodes) == 0 {
		if u.Given != nil {
			return nil, nil, fmt.Errorf("the cluster has no node running the image %s", u.Given.ImageName())
		}
		return nil, nil, errors.New("the cluster has no node to upgrade")
	}
	for _, key := range slices.Sorted(maps.Keys(groups)) {
		u.groups = append(u.groups, groups[key])
	}
	for _, g := range u.groups {
		if g.Image == nil {
			if u.Open == nil {
				return nil, nil, fmt.Errorf("the image %s of %s is the directory %s, which only chalkctl reads; push it to a registry", g.Name, g.Nodes[0], g.dir)
			}
			if g.Image, err = u.Open(ctx, g.Nodes[0], g.dir); err != nil {
				return nil, nil, err
			}
		}
		for _, name := range g.Nodes {
			u.images[name] = g.Image
		}
	}
	return nodes, observed, nil
}

// imageOf returns the image chosen for the node by the caller, or nil if it gets its pool's. An
// image from Pools is returned with the pool's name, and Given without one.
func (u *Upgrade) imageOf(name string) (Given, string) {
	if u.Cluster.Partial() {
		return u.Given, ""
	}
	if p := u.Cluster.Fleet().Pool(name); p != nil && u.Pools[p.Name] != nil {
		return u.Pools[p.Name], p.Name
	}
	return u.Given, ""
}

// groupOf returns the group for the image a node gets. If img is set, it is the image chosen by the
// caller, and pool is set if it came from Pools. Otherwise it is the image of the node's pool, from
// a directory or from a registry.
func (u *Upgrade) groupOf(name string, img Given, pool string) (*Group, error) {
	if img != nil {
		// An image in Pools was already checked when it was opened.
		if pool == "" && u.CheckGiven != nil {
			if err := u.CheckGiven(img); err != nil {
				return nil, err
			}
		}
		return &Group{key: pool, Name: img.ImageName(), Platform: img.Platform(), Image: img}, nil
	}
	nc, md, err := u.Cluster.Image(name)
	if err != nil {
		return nil, err
	}
	if err := u.Cluster.SameFlavor(nc, md); err != nil {
		return nil, err
	}
	if nc.ImageOCI != "" {
		img, err := OpenRegistryImage(u.Cluster.Flavors(), nc, false)
		if err != nil {
			return nil, err
		}
		return &Group{key: img.reference, Name: md.Name, Platform: md.Platform, Image: img}, nil
	}
	return &Group{key: nc.ImageDir, dir: nc.ImageDir, Name: md.Name, Platform: md.Platform}, nil
}

// ChooseConfig decides whether the run delivers the cluster files' config with the images. This
// needs the admin role, and so does a diff. If the run delivers config, ChooseConfig checks it
// against the images before any node is drained.
func (u *Upgrade) ChooseConfig(ctx context.Context, diff bool) error {
	switch {
	case !u.Role.Allows(pki.RoleAdmin) && diff:
		return fmt.Errorf("upgrade --diff compares the config an upgrade delivers, which needs the admin role; the %s role cannot deliver config, so each node gives the image its pending config, else carries its own over", RoleLabel(u.Role))
	case !u.Role.Allows(pki.RoleAdmin):
		// A partial cluster has no config to withhold. Each node then reports what it gives the
		// image.
		if !u.Cluster.Partial() {
			u.Engine.Withhold("config not delivered: the %s role cannot deliver config; each node gives the image its pending config, else carries its own over", RoleLabel(u.Role))
		}
		return nil
	}
	return u.checkConfig(ctx)
}

// withholdDenied withholds the run's config after the node refused to show its config. The
// credentials looked like admin ones, but such a node would refuse config with the upgrade too.
func (u *Upgrade) withholdDenied(name string) {
	u.Engine.Withhold("%s refuses to show its config to these credentials; config not delivered, each node gives the image its pending config, else carries its own over", name)
}

// ShowsConfig asks the first node that gets the image for its config. This happens before any
// password is asked for and before any node is drained. If the node refuses although the
// credentials look like admin ones, the run withholds config from the start. If a later node
// refuses, configChanges withholds it from then on.
func (u *Upgrade) ShowsConfig(ctx context.Context) error {
	if u.Engine.Withheld() {
		return nil
	}
	for _, name := range u.Engine.Order() {
		if u.Engine.Delivery(name) == nil {
			continue
		}
		var asked, denied bool
		if err := u.Nodes.Call(ctx, name, func(conn *client.Conn) error {
			st, err := conn.Status(ctx, &nodev1.StatusRequest{})
			if err != nil {
				return err
			}
			if !u.Engine.Sends(name, st) {
				return nil
			}
			asked = true
			_, err = sdk.SlotConfig(ctx, conn, false)
			if connect.CodeOf(err) == connect.CodePermissionDenied {
				denied = true
				return nil
			}
			return err
		}); err != nil {
			return err
		}
		if denied {
			u.withholdDenied(name)
		}
		if asked {
			return nil
		}
	}
	return nil
}

// RoleLabel returns the role's name for messages of the form "the ... role".
func RoleLabel(role pki.Role) string {
	if role == "" {
		return "client file's"
	}
	return string(role)
}

// Diff shows, for every node to upgrade, how its new config differs from the running image's. It
// changes nothing.
func (u *Upgrade) Diff(ctx context.Context) error {
	u.diffing = true
	for _, name := range slices.Sorted(maps.Keys(u.images)) {
		var denied bool
		if err := u.Nodes.Call(ctx, name, func(conn *client.Conn) error {
			changes, err := u.configChanges(ctx, conn, name)
			if connect.CodeOf(err) == connect.CodePermissionDenied {
				denied = true
				return nil
			}
			if err != nil || changes == nil {
				return err
			}
			u.Output.diff(name, changes)
			return nil
		}); err != nil {
			return err
		}
		// The credentials have the admin role, so it is the node that refused.
		if denied {
			return fmt.Errorf("%s refuses to show its config to these credentials; upgrade --diff has nothing to compare the cluster files' config with", name)
		}
	}
	return nil
}

// configChanges reports how the node's new config differs from the running image's, and returns the
// changes. It returns none for a partial cluster or when the run withholds config. If a node
// refuses to show its config, the run withholds config from then on. During Diff this is an error
// instead.
func (u *Upgrade) configChanges(ctx context.Context, conn *client.Conn, name string) (Changes, error) {
	if u.Engine.Withheld() {
		return nil, nil
	}
	d := u.Engine.Delivery(name)
	if d == nil {
		u.Output.say("%s: no cluster files to compare the config with; the node gives the image its pending config, else carries its own over", name)
		return nil, nil
	}
	nodeDocs, err := sdk.SlotConfig(ctx, conn, false)
	if connect.CodeOf(err) == connect.CodePermissionDenied && !u.diffing {
		u.withholdDenied(name)
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	changes := Compare(nodeDocs, config.Redact(d.Documents))
	u.Output.say("%s: %s", name, changes.Summary())
	return changes, nil
}

// checkConfig checks each node's config in the cluster files against its new image and keeps it for
// delivery. This happens before any node is drained or sent an image, and includes nodes that
// already run the image. Each node checks the config again. On a partial cluster that is the only
// check.
func (u *Upgrade) checkConfig(ctx context.Context) error {
	if u.Cluster.Partial() {
		return nil
	}
	for _, name := range slices.Sorted(maps.Keys(u.images)) {
		ct := u.images[name].Contract()
		nc, err := u.Cluster.DesiredConfig(name)
		if err != nil {
			return err
		}
		d, err := u.Output.check(ctx, ct, nc.Name, nc.Documents)
		if err != nil {
			return fmt.Errorf("the config of %s: %w", name, err)
		}
		for _, w := range d.Unpinned {
			u.Output.warn("%s: %s", name, w)
		}
		if err := u.Engine.SetDelivery(name, &d, ""); err != nil {
			return err
		}
	}
	return nil
}

// Fallbacks gets the fallback secrets before any node is drained. A node needs one if its config
// adds an encrypted volume and it gets that config, with or without an image. The nodes are handled
// one after the other, so that password prompts do not overlap.
func (u *Upgrade) Fallbacks(ctx context.Context) error {
	for _, name := range slices.Sorted(maps.Keys(u.images)) {
		d := u.Engine.Delivery(name)
		if d == nil || d.Identity.Storage.Fallback == storage.FallbackNone {
			continue
		}
		if err := u.Nodes.Call(ctx, name, func(conn *client.Conn) error {
			st, err := conn.Status(ctx, &nodev1.StatusRequest{})
			if err != nil {
				return err
			}
			// A node that gets only its config needs the secret too.
			if !u.Engine.Sends(name, st) && !u.Engine.DeliversLive(name, st) {
				return nil
			}
			secret, err := fallbackOf(ctx, u.Fallback, st, name, d.Identity.Storage)
			if err != nil {
				return err
			}
			return u.Engine.SetDelivery(name, d, secret)
		}); err != nil {
			return err
		}
	}
	return nil
}

// CheckChanges refuses an upgrade whose config changes something that a flavor's constraint limits,
// compared with the config the node runs. Such a change must be made by a config delivery, which
// orders the nodes as the constraint needs. An upgrade does not. A run that withholds config is not
// checked, and a node that refuses to show its config makes the run withhold it.
func (u *Upgrade) CheckChanges(ctx context.Context) error {
	if u.Recovery || !u.Engine.Constrained() {
		return nil
	}
	for _, name := range slices.Sorted(maps.Keys(u.images)) {
		if u.Engine.Delivery(name) == nil {
			continue
		}
		var running config.Redacted
		denied := false
		if err := u.Nodes.Call(ctx, name, func(conn *client.Conn) error {
			var err error
			running, err = sdk.SlotConfig(ctx, conn, false)
			if connect.CodeOf(err) == connect.CodePermissionDenied {
				denied = true
				return nil
			}
			return err
		}); err != nil {
			return err
		}
		if denied {
			u.withholdDenied(name)
			return nil
		}
		change, err := u.Engine.ConfigChanges(name, running)
		if err != nil {
			return err
		}
		if change != "" {
			return fmt.Errorf("%s: the cluster files' config changes %s, which an upgrade does not deliver; deliver the config with chalkctl config apply first, which orders the nodes for it, then upgrade", name, change)
		}
	}
	return nil
}
