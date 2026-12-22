package chalkctl

import (
	"cmp"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/spf13/cobra"

	nodev1 "github.com/chalkos-dev/chalkos/pkg/api/node/v1"
	"github.com/chalkos-dev/chalkos/pkg/chalkctl/flavor"
	"github.com/chalkos-dev/chalkos/pkg/cli"
	"github.com/chalkos-dev/chalkos/pkg/client"
	"github.com/chalkos-dev/chalkos/pkg/clustersecrets"
	"github.com/chalkos-dev/chalkos/pkg/hook/display"
	"github.com/chalkos-dev/chalkos/pkg/materials"
	"github.com/chalkos-dev/chalkos/pkg/pki"
	"github.com/chalkos-dev/chalkos/pkg/sdk"
	"github.com/chalkos-dev/chalkos/pkg/sdk/deliver"
	"github.com/chalkos-dev/chalkos/pkg/sdk/engine"
	"github.com/chalkos-dev/chalkos/pkg/sdk/hookcall"
	"github.com/chalkos-dev/chalkos/pkg/statusview"
)

type statusFlags struct {
	node   nodeFlags
	output flavor.Output
	// endpoints checks the cluster's Endpoints instead of reading the nodes' status.
	endpoints bool
}

func (a *app) statusCommand() *cobra.Command {
	var f statusFlags
	cmd := a.command(&cobra.Command{
		Use:         "status [<node>]",
		Short:       "Show an installed node's status, or a line for each node of the cluster",
		Long:        statusLong,
		Example:     statusExample,
		Args:        cli.RangeArgs(0, 1),
		Annotations: flavor.Meta{Credentials: flavor.Reader}.Annotations(),
	}, func(a *app, ctx context.Context, pos []string) error { return a.status(ctx, f, pos) })
	f.node.RegisterClient(cmd.Flags())
	f.node.RegisterRuns(cmd.Flags())
	f.output.Register(cmd.Flags())
	cmd.Flags().BoolVar(&f.endpoints, "endpoints", false, "check TCP and TLS on every port of every address of the cluster's Endpoints instead")
	return cmd
}

func (a *app) status(ctx context.Context, f statusFlags, pos []string) error {
	if f.endpoints {
		if len(pos) > 0 {
			return errors.New("--endpoints checks the cluster's Endpoints, not a node; name no node")
		}
		return a.statusEndpoints(ctx, f)
	}
	if len(pos) == 0 {
		return a.clusterStatus(ctx, f)
	}
	t, err := a.clientTarget(ctx, f.node, pos[0])
	if err != nil {
		return err
	}
	var r *statusRead
	if err := callNode(t, func(conn *client.Conn) error {
		r, err = a.readStatus(ctx, t, conn)
		return err
	}); err != nil {
		return err
	}
	if f.output.JSON() {
		s, err := r.json()
		if err != nil {
			return err
		}
		return flavor.WriteJSON(a.stdout, s)
	}
	fmt.Fprintln(a.stdout, statusview.SummaryLine(t.name, r.problems))
	return statusview.Write(a.stdout, r.status, r.options)
}

// statusRead is what the status command read from a node: its Status and Info, the options for
// printing them with statusview, including the flavor's section, and the problems found.
type statusRead struct {
	name     string
	status   *nodev1.StatusResponse
	info     *nodev1.InfoResponse
	options  statusview.Options
	problems []string
	// compared is set if there are cluster files to compare the node with.
	compared bool
}

// readStatus reads the status of the node t over conn, including the section of the flavor in the
// node's Info.
func (a *app) readStatus(ctx context.Context, t *target, conn *client.Conn) (*statusRead, error) {
	st, err := conn.Status(ctx, &nodev1.StatusRequest{})
	if err != nil {
		return nil, err
	}
	info, err := conn.Info(ctx, &nodev1.InfoRequest{})
	if err != nil {
		return nil, err
	}
	r := &statusRead{name: t.name, status: st, info: info, compared: !t.cluster.Partial()}
	r.options = statusview.Options{
		Node:         t.name,
		Fleet:        nodeFleet{c: t.cluster, name: t.name},
		ModulePolicy: info.ModulePolicy,
		Flavor:       readFlavor(ctx, t, conn, info.GetFlavor()),
	}
	r.problems = statusview.Problems(st, r.options)
	// A node with a retired name gets no new certificate and has to be removed from the cluster
	// files.
	if t.creds.secrets != nil && !t.cluster.Partial() && t.secrets.IsRetired(t.name) {
		r.problems = append(r.problems, "retired")
	}
	return r, nil
}

// readFlavor reads the section of the node's flavor from the status hooks in its image's
// descriptor. It calls status.hook, and also status.admin if chalkctl has the admin role. It
// returns nil for an image without a status hook.
//
// If the node cannot answer a hook, reading stops. The error is shown after the blocks read before
// it, as for chalkd's own sections.
func readFlavor(ctx context.Context, t *target, conn *client.Conn, name string) *statusview.Flavor {
	if name == "" {
		return nil
	}
	f := &statusview.Flavor{Name: name}
	c, err := conn.Contract(ctx, &nodev1.ContractRequest{})
	if err != nil {
		f.Err = client.Describe(err, t.hints())
		return f
	}
	hooks, err := display.HooksOf(c.GetOrchestration())
	switch {
	case err != nil:
		f.Err = err
		return f
	case hooks.Hook == "":
		return nil
	}
	names := []string{hooks.Hook}
	if hooks.Admin != "" && t.creds.role().Allows(pki.RoleAdmin) {
		names = append(names, hooks.Admin)
	}
	for _, h := range names {
		answer, err := hookcall.Call(ctx, conn, hookcall.Request{Hook: h, Run: "chalkctl-status", Step: "status/" + t.name + "/" + h, Target: t.name})
		if err != nil {
			f.Err = client.Describe(err, t.hints())
			return f
		}
		s, err := display.Decode(answer.Facts)
		if err != nil {
			f.Err = fmt.Errorf("%s: %w", h, err)
			return f
		}
		f.Blocks = append(f.Blocks, s.Blocks...)
	}
	return f
}

// statusJSON is a node's status in the output of status -o json.
type statusJSON struct {
	// Cluster is the node's cluster. It is set only by status without a node.
	Cluster string `json:"cluster,omitempty"`
	// Node is the node's name in the cluster files.
	Node string `json:"node"`
	// Error says why the node could not be read. It is set only by status without a node, and the
	// fields after Problems are then left out.
	Error string `json:"error,omitempty"`
	// Healthy is set if the node was read and has no problems.
	Healthy bool `json:"healthy"`
	// Problems describes each problem in the node's status in a few words, as in the summary line.
	// The wording may change between releases, but the number of entries changes only if the
	// problems do.
	Problems []string `json:"problems"`
	// Fleet compares the node with the cluster files. It is left out if there are none.
	Fleet *statusview.Comparison `json:"fleet,omitempty"`
	// Info and Status are the node API's Info and Status responses in protojson.
	Info   json.RawMessage `json:"info,omitempty"`
	Status json.RawMessage `json:"status,omitempty"`
	// FlavorStatus is the section of the node's flavor, which is given in Info. It contains the
	// blocks from the status hooks, in the display schema status.chalkos.dev/v1. It is left out for
	// an image without a status hook.
	FlavorStatus *display.Status `json:"flavorStatus,omitempty"`
	// FlavorError says why a status hook could not be read. FlavorStatus then contains the blocks
	// read before it.
	FlavorError string `json:"flavorError,omitempty"`
}

// json converts the node's status to the output of status -o json.
func (r *statusRead) json() (statusJSON, error) {
	s := statusJSON{Node: r.name, Healthy: len(r.problems) == 0, Problems: r.problems}
	if s.Problems == nil {
		s.Problems = []string{}
	}
	if r.compared {
		c := r.options.Fleet.Compare(r.status)
		s.Fleet = &c
	}
	var err error
	if s.Info, err = flavor.ProtoJSON(r.info); err != nil {
		return statusJSON{}, err
	}
	if s.Status, err = flavor.ProtoJSON(r.status); err != nil {
		return statusJSON{}, err
	}
	if f := r.options.Flavor; f != nil {
		s.FlavorStatus = &display.Status{Blocks: f.Blocks}
		if s.FlavorStatus.Blocks == nil {
			s.FlavorStatus.Blocks = []display.Block{}
		}
		if f.Err != nil {
			s.FlavorError = f.Err.Error()
		}
	}
	return s, nil
}

// clusterStatusTimeout limits how long status without a node waits for each node. A node that does
// not answer is then reported as unreachable, and the others are still shown.
const clusterStatusTimeout = 15 * time.Second

// clusterRead is the result of status without a node. For each node it has the status or the error
// from reading it. run is the line about the cluster's unfinished run, or empty if there is none.
type clusterRead struct {
	name, flavor string
	names        []string
	reads        []*statusRead
	errs         []error
	run          string
	// rotations are the lines about running and due rotations, taken from the secrets file.
	rotations []string
}

// clusterStatus reads the status of all nodes of the cluster concurrently. It prints a table with a
// line for each node, including its fencing token, followed by the cluster's unfinished run. With
// -o json it prints each node's status. A node that cannot be read is shown as unreachable and does
// not affect the others.
func (a *app) clusterStatus(ctx context.Context, f statusFlags) error {
	c, err := a.readCluster(ctx, f)
	if err != nil {
		return err
	}
	if f.output.JSON() {
		out := struct {
			Nodes []statusJSON `json:"nodes"`
		}{Nodes: []statusJSON{}}
		for i, name := range c.names {
			if c.errs[i] != nil {
				out.Nodes = append(out.Nodes, statusJSON{Cluster: c.name, Node: name, Error: flavor.Unnamed(name, c.errs[i]).Error(), Problems: []string{}})
				continue
			}
			s, err := c.reads[i].json()
			if err != nil {
				return err
			}
			s.Cluster = c.name
			out.Nodes = append(out.Nodes, s)
		}
		return flavor.WriteJSON(a.stdout, out)
	}
	w := a.table()
	fmt.Fprintln(w, "CLUSTER\tFLAVOR\tNODE\tIMAGE\tBOOT\tCONFIG\tFENCE\tPROBLEMS")
	for i, name := range c.names {
		if c.errs[i] != nil {
			fmt.Fprintf(w, "%s\t%s\t%s\t-\tunreachable\t-\t-\t-\n", c.name, c.flavor, name)
			continue
		}
		r := c.reads[i]
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%d\n", c.name, c.flavor, name, statusview.BootImageName(r.status.GetBoot().GetRunning()), bootState(r.status.GetBoot()), r.configState(), fenceOf(r.status), len(r.problems))
	}
	if err := w.Flush(); err != nil {
		return err
	}
	if c.run != "" {
		resume := "--resume"
		if f.node.Cluster != "" {
			resume += " --cluster " + c.name
		}
		fmt.Fprintf(a.stdout, "%s; resume with %s\n", c.run, resume)
	}
	for _, line := range c.rotations {
		fmt.Fprintln(a.stdout, line)
	}
	for i, err := range c.errs {
		if err != nil {
			fmt.Fprintf(a.stderr, "chalkctl: %s is unreachable: %v\n", c.names[i], flavor.Unnamed(c.names[i], err))
		}
	}
	return nil
}

// readCluster concurrently reads the status of all nodes of the cluster selected by f.
func (a *app) readCluster(ctx context.Context, f statusFlags) (clusterRead, error) {
	s, err := a.reach(ctx, f.node, "", true)
	if err != nil {
		return clusterRead{}, err
	}
	if err := s.cluster.RequireNodes("status without a node"); err != nil {
		return clusterRead{}, err
	}
	names := s.cluster.NodeNames()
	c := clusterRead{name: s.cluster.name, flavor: cmp.Or(s.cluster.Fleet().Spec.Flavor, "-"), names: names, reads: make([]*statusRead, len(names)), errs: make([]error, len(names))}
	var wg sync.WaitGroup
	for i, name := range names {
		wg.Go(func() {
			ctx, cancel := context.WithTimeout(ctx, clusterStatusTimeout)
			defer cancel()
			t, err := s.target(name)
			if err != nil {
				c.errs[i] = err
				return
			}
			c.errs[i] = callNode(t, func(conn *client.Conn) error {
				c.reads[i], err = a.readStatus(ctx, t, conn)
				return err
			})
		})
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return clusterRead{}, err
	}
	if rec, _, err := a.readRecord(f.node.NodeFlags, runsName(s.cluster)); err == nil && rec != nil && unfinished(rec) {
		c.run = fmt.Sprintf("run %s (%s, fence %s): %s", rec.ID, rec.Executor, rec.Fence, standing(rec))
	}
	if secrets := s.creds.secrets; secrets != nil {
		c.rotations = rotationLines(*secrets, s.cluster, time.Now())
	}
	return c, nil
}

// rotationLines returns the lines about the cluster's rotations, based on the secrets file: first
// the running one, then each one that is due. A rotation is due once two thirds of the lifetime of
// the CA it replaces have passed. A line also says if the cluster's rotationPolicy lets the
// controller rotate the CA by itself. With a client file there are no such lines, because it does
// not contain the secrets.
func rotationLines(s clustersecrets.Secrets, c *cluster, now time.Time) []string {
	var lines []string
	r := s.Rotation
	if r != nil {
		applied := ""
		if r.Applied {
			applied = " (applied)"
		}
		lines = append(lines, fmt.Sprintf("rotation running: %s, phase %s%s", s.RotationTarget(), r.Phase, applied))
	}
	var d *materials.Declarations
	if !c.Partial() {
		if declared, _, err := deliver.ClusterDeclarations(c.Fleet(), true); err == nil {
			d = declared
		}
	}
	expiries, err := sdk.Expiries(s, d)
	if err != nil {
		return lines
	}
	for _, e := range expiries {
		// The running rotation is already listed above.
		if !e.Due(now) || r != nil && r.Target == e.Target.Name {
			continue
		}
		line := fmt.Sprintf("rotation due: %s expires %s (renewal window since %s); ", e.Target, e.NotAfter.UTC().Format(time.DateOnly), e.RenewAt.UTC().Format(time.DateOnly))
		if !c.Partial() && c.Fleet().RotationPolicy().Auto {
			line += "rotationPolicy auto applies under the controller; "
		}
		lines = append(lines, line+"run chalkctl rotate "+e.Target.String())
	}
	return lines
}

// fenceOf returns the FENCE column for a node with the status st: its fencing token, or - if it has
// none.
func fenceOf(st *nodev1.StatusResponse) string {
	if f := st.GetFence(); f != nil {
		return engine.RecordFence{Cluster: f.GetCluster(), Generation: f.GetGeneration()}.String()
	}
	return "-"
}

// bootState returns the BOOT column for a node with the boot status b.
func bootState(b *nodev1.BootStatus) string {
	switch {
	case b.GetError() != "":
		return "unknown"
	case b.GetBlessed():
		return "healthy"
	}
	return "not healthy"
}

// configState returns the CONFIG column for the node. This is the deadline of an open trial, or
// else how the node's config compares with the cluster files.
func (r *statusRead) configState() string {
	if tr := r.status.GetTrial(); tr != nil {
		return "on trial until " + statusview.DeadlineOf(tr)
	}
	if !r.compared {
		return statusview.Unknown
	}
	switch c := r.options.Fleet.Compare(r.status).Config; {
	case c == statusview.Same:
		return "cluster files'"
	case c == statusview.Unknown && r.encryptedSources() && !r.configUnreadable():
		return notComparedEncrypted
	default:
		return c
	}
}

// notComparedEncrypted is the CONFIG column for a node whose config takes Secret values from sops
// or age sources. status does not decrypt them, so it cannot compute the version to compare with.
const notComparedEncrypted = "not compared (secrets not read)"

// configUnreadable reports whether the node could not read its own config section. The config's
// state is then unknown, whatever sources the cluster files use.
func (r *statusRead) configUnreadable() bool {
	return slices.ContainsFunc(r.status.GetErrors(), func(e *nodev1.SectionError) bool { return e.GetSection() == "config" })
}

// encryptedSources reports whether the node's config has values from encrypted files that status does
// not decrypt.
func (r *statusRead) encryptedSources() bool {
	f, ok := r.options.Fleet.(nodeFleet)
	if !ok {
		return false
	}
	_, err := f.c.version(f.name)
	return errors.Is(err, errEncryptedSources)
}

// nodeFleet compares the node called name with the cluster files of c, for statusview.
type nodeFleet struct {
	c    *cluster
	name string
}

// PlatformLine returns the status line for the node's platform, compared with the platform of its
// configured image.
func (i nodeFleet) PlatformLine(reported string) string {
	c, name := i.c, i.name
	if c.Partial() {
		return "platform " + reported
	}
	nc, md, err := c.Image(name)
	switch {
	case err != nil:
		return fmt.Sprintf("platform %s; the platform of its config's image is unknown: %v", reported, err)
	case reported != md.Platform:
		return fmt.Sprintf("platform %s, but its image %s is built for %s; changing a node's platform is a reinstall", reported, nc.ImageName, md.Platform)
	}
	return fmt.Sprintf("platform %s (the cluster files')", reported)
}

// ConfigState describes whether the running image's slot contains the config from the cluster
// files. If it does not, runningAdvice says how to deliver it.
func (i nodeFleet) ConfigState(s *nodev1.StatusResponse) string {
	name, img := i.name, i.imageOf(s.Boot)
	return i.slotState(s.ConfigVersion, "chalkctl config apply --diff "+name, func(want string) string { return runningAdvice(name, want, img, s) })
}

// StagedConfigState describes whether the staged image's slot contains the config from the cluster
// files. If it does not, stagedAdvice says how to deliver it.
func (i nodeFleet) StagedConfigState(s *nodev1.StatusResponse) string {
	name, img := i.name, i.imageOf(s.Boot)
	return i.slotState(s.StagedConfigVersion, "chalkctl config apply --staged --diff "+name, func(want string) string { return stagedAdvice(name, want, img, s) })
}

// slotState describes whether a slot with the config version matches the cluster files. If it does
// not, it adds the result of advice, which gets the cluster files' version. diff is the command the
// user can run to compare the configs if status cannot.
func (i nodeFleet) slotState(version, diff string, advice func(want string) string) string {
	c, name := i.c, i.name
	if c.Partial() {
		return "no cluster files to compare it with"
	}
	want, err := c.version(name)
	switch {
	case errors.Is(err, errEncryptedSources):
		// status does not decrypt anything, so it cannot compute the config's version.
		return "not compared with the cluster files', which take Secret values from sops or age sources that status does not decrypt; " + diff + " compares them"
	case err != nil:
		return "cannot read the config the cluster files give it: " + err.Error()
	case want != version:
		return "not the cluster files'; " + advice(want)
	}
	return "the cluster files'"
}

// trialAdvice says what blocks every delivery to the node, based on engine.TrialHold. It returns ""
// if nothing does. want is the version of the cluster files' config. If that config is on trial,
// confirming it also writes the staged slot.
func trialAdvice(name, want string, s *nodev1.StatusResponse) string {
	tr, unreadable := engine.TrialHold(s)
	switch {
	case unreadable:
		return "the node takes no delivery until chalkctl config rollback " + name + " removes the record of a config's trial that cannot be read"
	case tr == nil:
		return ""
	case tr.Version == want:
		return "the confirmation of its trial writes it: chalkctl config confirm " + name
	}
	return "the node takes no delivery until the trial of config " + tr.Version + " ends"
}

// runningAdvice says how to get want, the cluster files' config, into the running image's slot.
//
// config apply checks the config against the image the node runs, which may not accept a config
// made for another image. If the node runs a different image from the one in the cluster files, the
// config therefore has to come with that image. A known-good image boots with the config it last
// ran, so the config can only be delivered after that boot.
func runningAdvice(name, want string, img imageMatch, s *nodev1.StatusResponse) string {
	if a := trialAdvice(name, want, s); a != "" {
		return a
	}
	switch {
	case img.runs:
		return "chalkctl config apply " + name + " delivers it" + img.otherChecks()
	case img.stages:
		return "it comes with the image " + img.name + " in the inactive slot"
	case img.knownGood:
		return "the node boots the image " + img.name + " next with the config it last ran; once it runs it, chalkctl config apply " + name + " delivers it"
	}
	return "chalkctl upgrade " + name + " delivers it with the image " + img.name
}

// stagedAdvice says how to get want, the cluster files' config, into the staged image's slot:
//
//   - The known-good image of a rollback keeps its config until the current boot is found healthy.
//   - A trial blocks every delivery except its own confirmation.
//   - If neither slot has the cluster files' image, an upgrade delivers the config with it.
//   - config apply --staged writes only the staged slot and checks the config against the cluster
//     files' image. It is used if the running image already has the config. It is also used if only
//     the staged image is the cluster files', because the running one might refuse the config.
//   - Otherwise a plain config apply writes both slots.
func stagedAdvice(name, want string, img imageMatch, s *nodev1.StatusResponse) string {
	b := s.Boot
	if b.GetStagedKnownGood() {
		return "the rollback image keeps the config it last ran while the boot of " + b.GetEntry() + " is not found healthy"
	}
	if a := trialAdvice(name, want, s); a != "" {
		return a
	}
	switch {
	case !img.runs && !img.stages:
		return "chalkctl upgrade " + name + " delivers it with the image " + img.name
	case s.ConfigVersion == want || !img.runs:
		return "chalkctl config apply --staged " + name + " delivers it" + img.otherChecks()
	}
	return "chalkctl config apply " + name + " delivers it" + img.otherChecks()
}

// imageMatch describes how a node's images compare with the image the cluster files give it.
type imageMatch struct {
	// name is the image's name in the cluster files, and rootHash is its root hash.
	name, rootHash string
	// runs is set if the node runs the image. It is also set if status cannot compare the images.
	runs bool
	// stages is set if the image is in the inactive slot and will boot with the config that
	// deliveries write there. knownGood is set if it is there as the known-good image, which keeps
	// the config it last ran.
	stages, knownGood bool
	// other is the name of a different image in the inactive slot while the node runs the cluster
	// files' image. Deliveries write the config for that image too, so it also has to accept the
	// config. It is "" if there is none.
	other string
	// err is the error from reading the cluster files' image directory.
	err error
}

// otherChecks returns an addition to the advice for a different image in the inactive slot. That
// image may refuse the cluster files' config, and no chalkctl command removes it.
func (m imageMatch) otherChecks() string {
	if m.other == "" {
		return ""
	}
	return " if the image " + m.other + " in the inactive slot, which is not the cluster files', accepts it too"
}

// imageOf compares the images in boot with the image the cluster files give the node.
func (i nodeFleet) imageOf(boot *nodev1.BootStatus) imageMatch {
	running := boot.GetRunning().GetRootHash()
	if i.c.Partial() || len(running) == 0 {
		return imageMatch{runs: true}
	}
	nc, md, err := i.c.Image(i.name)
	switch {
	case nc == nil:
		return imageMatch{runs: true}
	case err != nil:
		return imageMatch{name: nc.ImageName, runs: true, err: err}
	}
	m := imageMatch{name: nc.ImageName, rootHash: md.RootHash, runs: hex.EncodeToString(running) == md.RootHash}
	staged := boot.GetStaged()
	switch {
	case staged == nil:
	case hex.EncodeToString(staged.GetRootHash()) != md.RootHash:
		if m.runs && !boot.GetStagedKnownGood() {
			m.other = statusview.BootImageName(staged)
		}
	case boot.GetStagedKnownGood():
		m.knownGood = true
	default:
		m.stages = true
	}
	return m
}

// ImageLine returns the status line for a node that runs a different image from the one in the
// cluster files, or whose image directory cannot be read. It returns "" if the images match, or if
// the node or its config is unknown. The config line reports the latter.
func (i nodeFleet) ImageLine(boot *nodev1.BootStatus) string {
	img := i.imageOf(boot)
	switch {
	case img.err != nil:
		return fmt.Sprintf("its store is not compared with its image in the cluster files: %v", img.err)
	case img.runs:
		return ""
	}
	line := fmt.Sprintf("its store's root hash is %x, not that of the image %s the cluster files name, %s", boot.GetRunning().GetRootHash(), img.name, img.rootHash)
	staged := statusview.BootImageName(boot.GetStaged())
	// After upgrade --until stage the image still has to be activated, and after --until activate
	// it boots next. After a rollback from an unhealthy boot, the known-good image boots next.
	switch {
	case img.stages && boot.GetStagedState() == nodev1.SlotState_SLOT_STATE_STAGED:
		return fmt.Sprintf("%s; it has %s staged: chalkctl node activate %s makes it boot next", line, staged, i.name)
	case img.stages:
		return fmt.Sprintf("%s; it has %s active, which it boots with its next reboot: chalkctl node reboot %s", line, staged, i.name)
	case img.knownGood:
		return fmt.Sprintf("%s; it has %s active as its known-good image, which it boots with the config it last ran at its next reboot: chalkctl node reboot %s", line, staged, i.name)
	}
	return fmt.Sprintf("%s; chalkctl upgrade %s installs that image", line, i.name)
}

// Compare compares the node with the cluster files for status -o json. A slot's config is unknown
// if the node could not read it.
func (i nodeFleet) Compare(s *nodev1.StatusResponse) statusview.Comparison {
	slotMatch := func(section, version string) string {
		if slices.ContainsFunc(s.GetErrors(), func(e *nodev1.SectionError) bool { return e.GetSection() == section }) {
			return statusview.Unknown
		}
		return i.configMatch(version)
	}
	c := statusview.Comparison{Config: slotMatch("config", s.ConfigVersion), Image: statusview.Unknown, Platform: statusview.Unknown}
	if s.GetBoot().GetStaged() != nil {
		c.StagedConfig = slotMatch("staged config", s.StagedConfigVersion)
	}
	if i.c.Partial() {
		return c
	}
	_, md, err := i.c.Image(i.name)
	if err != nil {
		return c
	}
	c.Platform = match(s.Platform == md.Platform)
	if running := s.GetBoot().GetRunning().GetRootHash(); len(running) > 0 {
		c.Image = match(hex.EncodeToString(running) == md.RootHash)
	}
	return c
}

// configMatch compares the config version of a node's slot with the version of the cluster files'
// config.
func (i nodeFleet) configMatch(version string) string {
	if i.c.Partial() {
		return statusview.Unknown
	}
	want, err := i.c.version(i.name)
	if err != nil {
		return statusview.Unknown
	}
	return match(version == want)
}

// match returns statusview.Same or statusview.Differs.
func match(same bool) string {
	if same {
		return statusview.Same
	}
	return statusview.Differs
}
