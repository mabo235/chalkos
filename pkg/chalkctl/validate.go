package chalkctl

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"github.com/chalkos-dev/chalkos/pkg/chalkctl/flavor"
	"github.com/chalkos-dev/chalkos/pkg/cli"
	"github.com/chalkos-dev/chalkos/pkg/sdk"
	sdkflavor "github.com/chalkos-dev/chalkos/pkg/sdk/flavor"
	"github.com/chalkos-dev/chalkos/pkg/storage"
	"github.com/chalkos-dev/chalkos/pkg/strs"
)

type validateFlags struct {
	cluster flavor.ClusterFlags
	output  flavor.Output
}

func (a *app) validateCommand() *cobra.Command {
	var f validateFlags
	cmd := a.command(&cobra.Command{
		Use:         "validate [<node>...]",
		Short:       "Check nodes' config against the schemas of their images",
		Long:        validateLong,
		Example:     validateExample,
		Args:        cobra.ArbitraryArgs,
		Annotations: flavor.Meta{Credentials: flavor.NoCredentials}.Annotations(),
	}, func(a *app, ctx context.Context, pos []string) error { return a.validate(ctx, f, pos) })
	f.cluster.Register(cmd.Flags())
	f.output.Register(cmd.Flags())
	return cmd
}

// validate checks the config of the given nodes, or of every node of the cluster, and reports each
// invalid one. Like every command that loads the cluster files, it first lets the flavors check the
// cluster's nodes together.
//
// It warns if a config leaves the node's secrets unencrypted, and prints the flavors' own warnings
// about the cluster. Some fields must be the same on every node of a cluster, as marked by the
// nodes' images. If two nodes disagree on such a field, validate fails even if each config is valid
// on its own. It reports each pair of nodes once.
func (a *app) validate(ctx context.Context, f validateFlags, names []string) error {
	out, failed, err := a.validateCluster(ctx, f, names)
	if err != nil {
		return err
	}
	if f.output.JSON() {
		if err := flavor.WriteJSON(a.stdout, out); err != nil {
			return err
		}
	}
	if failed != "" {
		return errors.New(failed)
	}
	return nil
}

// validateCluster validates the given nodes of the cluster selected by f, or all of them. Unless -o
// json is set, it prints each valid node and the warnings.
//
// It returns the results and a message listing the invalid nodes and the disagreements. The error
// is for problems that stop validate itself.
func (a *app) validateCluster(ctx context.Context, f validateFlags, names []string) (validation, string, error) {
	out := validation{Nodes: []nodeValidation{}, Warnings: []string{}, Disagreements: []string{}}
	docs, err := a.loadDocuments(ctx, f.cluster)
	if err != nil {
		return out, "", err
	}
	if docs == nil {
		return out, "", errors.New("validate needs cluster files, which give the cluster's nodes and their config; pass --file")
	}
	fc, err := chooseCluster(docs, f.cluster, names)
	if err != nil {
		return out, "", err
	}
	a.warnHandover(flavor.NodeFlags{ClusterFlags: f.cluster}, fc.Name())
	// Load the cluster without checking it. The check runs below, once the nodes are known.
	c := a.clusterOf(ctx, docs, fc)
	file := docs.Display(fc.Path)
	// Check a node that was given twice only once. An unknown node is a usage error, reported
	// before any node is checked.
	var nodes []string
	for _, name := range names {
		if fc.Pool(name) == nil {
			return out, "", cli.Usagef("the cluster %s of %s has no node %s; its nodes are %s", fc.Name(), file, name, strings.Join(fc.NodeNames(), ", "))
		}
		if !slices.Contains(nodes, name) {
			nodes = append(nodes, name)
		}
	}
	if len(nodes) == 0 {
		if nodes = fc.NodeNames(); len(nodes) == 0 {
			return out, "", fmt.Errorf("the cluster %s of %s has no node", fc.Name(), file)
		}
	}
	if err := c.check(); err != nil {
		return out, "", fmt.Errorf("%s: %w", file, err)
	}
	var failed failures
	contracts := map[string]sdk.Contract{}
	invalid := map[string]bool{}
	for _, name := range nodes {
		v, ct, err := validateNode(ctx, c, name)
		v.Cluster = fc.Name()
		if err != nil {
			failed.add(name, err)
			invalid[name] = true
			v.Node, v.Error, v.Warnings = name, err.Error(), []string{}
			out.Nodes = append(out.Nodes, v)
			continue
		}
		contracts[name] = ct
		out.Nodes = append(out.Nodes, v)
		if f.output.JSON() {
			continue
		}
		fmt.Fprintf(a.stdout, "Offline check. Run %s with the same cluster files. Add --staged for a staged image. Its outputs, effects and readiness require boot.\n", v.Preflight)
		fmt.Fprintln(a.stdout, v.line())
		for _, w := range v.Warnings {
			fmt.Fprintln(a.stderr, "warning: "+w)
		}
	}
	out.Disagreements, out.Warnings = disagreements(c, nodes, contracts, invalid)
	for _, cc := range sdkflavor.Hooks[sdkflavor.ClusterChecks](c.flavors) {
		out.Warnings = append(out.Warnings, cc.ClusterWarnings(c)...)
	}
	if !f.output.JSON() {
		for _, w := range out.Warnings {
			fmt.Fprintln(a.stderr, "warning: "+w)
		}
	}
	var msgs []string
	if failed.nodes > 0 {
		msgs = append(msgs, "the config of "+strs.Count(failed.nodes, "node")+" is invalid:\n"+failed.String())
	}
	msgs = append(msgs, out.Disagreements...)
	return out, strings.Join(msgs, "\n"), nil
}

// disagreements compares fields that must be the same on every node of a cluster, and returns an
// error message for each pair of nodes that disagree. It compares each valid node in nodes, using
// its contract, with every other node of the cluster. Invalid nodes are skipped, because validate
// already reports their errors.
//
// The warnings are those of FixedAcross about compared nodes whose image cannot be read. This only
// concerns nodes that are not in nodes, because otherwise they are already invalid.
func disagreements(c *cluster, nodes []string, contracts map[string]sdk.Contract, invalid map[string]bool) (msgs, warnings []string) {
	msgs, warnings = []string{}, []string{}
	compared := map[[2]string]bool{}
	for _, name := range nodes {
		ct, ok := contracts[name]
		if !ok {
			continue
		}
		for _, other := range c.NodeNames() {
			if invalid[other] || compared[[2]string{other, name}] {
				continue
			}
			compared[[2]string{name, other}] = true
			ws, err := c.FixedAcross(ct, name, []string{other})
			for _, w := range ws {
				warnings = append(warnings, "node "+name+": "+w)
			}
			if err != nil {
				msgs = append(msgs, err.Error())
			}
		}
	}
	return msgs, warnings
}

// failures collects the errors of invalid nodes in the order they first occurred. Nodes with the
// same error share an entry, so a broken file used by several nodes is reported once.
type failures struct {
	nodes  int
	errors []*failure
}

// failure is an error and the nodes that have it. prefixed is set if one of the original errors
// began with "node <name>: ". That prefix is removed from msg and added again when the error is
// printed.
type failure struct {
	msg      string
	nodes    []string
	prefixed bool
}

// add records the error of a node's config.
func (f *failures) add(name string, err error) {
	f.nodes++
	msg, prefixed := strings.CutPrefix(err.Error(), "node "+name+": ")
	i := slices.IndexFunc(f.errors, func(e *failure) bool { return e.msg == msg })
	if i < 0 {
		i = len(f.errors)
		f.errors = append(f.errors, &failure{msg: msg})
	}
	f.errors[i].nodes = append(f.errors[i].nodes, name)
	f.errors[i].prefixed = f.errors[i].prefixed || prefixed
}

// String returns one line for each error. The line starts with "nodes n1, n2: " if several nodes
// have the error. For a single node it starts with "node n1: " only if the original error did.
func (f failures) String() string {
	lines := make([]string, len(f.errors))
	for i, e := range f.errors {
		switch {
		case len(e.nodes) > 1:
			lines[i] = "nodes " + strings.Join(e.nodes, ", ") + ": " + e.msg
		case e.prefixed:
			lines[i] = "node " + e.nodes[0] + ": " + e.msg
		default:
			lines[i] = e.msg
		}
	}
	return strings.Join(lines, "\n")
}

// validation is the output of validate -o json.
type validation struct {
	// Nodes are the checked nodes, in the order they were checked.
	Nodes []nodeValidation `json:"nodes"`
	// Warnings are the flavors' warnings about the cluster, and those about compared nodes whose
	// image cannot be read.
	Warnings []string `json:"warnings"`
	// Disagreements are the errors about pairs of nodes that differ in a field that must be the
	// same on every node of a cluster. The checks of the single nodes do not find these.
	Disagreements []string `json:"disagreements"`
}

// nodeValidation is the result of checking one node's config, as printed by validate -o json.
type nodeValidation struct {
	// Cluster is the node's cluster in the cluster files.
	Cluster string `json:"cluster"`
	Node    string `json:"node"`
	// Valid is set if the node's config passed its own checks.
	Valid bool `json:"valid"`
	// Report is set once the offline SDK checks have started, even if they fail.
	Report          *sdk.CheckReport `json:"report,omitempty"`
	Preflight       string           `json:"preflight,omitempty"`
	StagedPreflight string           `json:"stagedPreflight,omitempty"`
	// Error says why validation failed.
	Error string `json:"error,omitempty"`
	// Image is the image's name in the cluster files. ImageReference is set for an image from a
	// registry, and refers to its manifest by digest. ImageName, Platform and RootHash come from
	// the image's metadata.
	Image          string `json:"image,omitempty"`
	ImageReference string `json:"imageReference,omitempty"`
	ImageName      string `json:"imageName,omitempty"`
	Platform       string `json:"platform,omitempty"`
	RootHash       string `json:"rootHash,omitempty"`
	// ConfigVersion is the config's version, as shown by status. It is left out if validate cannot
	// compute it because Secret values come from encrypted sources.
	ConfigVersion string `json:"configVersion,omitempty"`
	// Warnings are about things in a valid config that the user should look at.
	Warnings []string `json:"warnings"`
}

// line returns the line validate prints for a node with a valid config.
func (v nodeValidation) line() string {
	image := v.Image
	if v.ImageReference != "" {
		// A tag can move, so print the manifest that the config was checked against.
		image += " at " + v.ImageReference
	}
	version := "config " + v.ConfigVersion
	if v.ConfigVersion == "" {
		version = "config version unknown"
	}
	return fmt.Sprintf("%s: valid for the image %s (%s on %s, root hash %.12s), %s", v.Node, image, v.ImageName, v.Platform, v.RootHash, version)
}

// validateNode checks a node's config against its image in the cluster files, as the node would. It
// also returns the contract of that image. The result includes warnings for a valid config. Errors
// and warnings contain the node's name.
func validateNode(ctx context.Context, cl *cluster, name string) (nodeValidation, sdk.Contract, error) {
	_, md, err := cl.Image(name)
	if err != nil {
		return nodeValidation{}, sdk.Contract{}, err
	}
	nc, encrypted, err := cl.CheckedConfig(name)
	if err != nil {
		return nodeValidation{}, sdk.Contract{}, err
	}
	c, err := cl.ImageContract(name)
	if err != nil {
		return nodeValidation{}, sdk.Contract{}, fmt.Errorf("node %s: %w", name, err)
	}
	d, report, err := sdk.CheckWithReport(ctx, c, nc.Name, nc.Documents)
	if len(encrypted) > 0 {
		report.Checks = append(report.Checks, sdk.CheckResult{Check: "secretSources", Status: "unavailable", Reason: "ENCRYPTED_SOURCE"})
	}
	if err != nil {
		return nodeValidation{Report: &report}, sdk.Contract{}, fmt.Errorf("node %s: %w", name, err)
	}
	preflight := "chalkctl config apply " + name + " --cluster " + cl.Name() + " --dry-run"
	v := nodeValidation{
		Report:          &report,
		Preflight:       preflight,
		StagedPreflight: preflight + " --staged",
		Node:            name, Valid: true, Image: nc.ImageName, ImageName: md.Name, Platform: md.Platform, RootHash: md.RootHash,
		ConfigVersion: d.Version, Warnings: []string{},
	}
	for _, w := range d.Unpinned {
		v.Warnings = append(v.Warnings, fmt.Sprintf("node %s: %s", name, w))
	}
	// STATE uses the SystemDisk's encryption mode and contains the node's keys and secrets.
	if d.Identity.Storage.Encryption == storage.EncryptionNone {
		v.Warnings = append(v.Warnings, fmt.Sprintf("node %s: its SystemDisk's encryption.mode is none, so STATE, which holds the node's keys and secrets, is not encrypted", name))
	}
	if nc.ImageOCI != "" {
		a, err := nc.Artifact()
		if err != nil {
			return nodeValidation{}, sdk.Contract{}, err
		}
		v.ImageReference = a.Reference
	}
	if len(encrypted) > 0 {
		// The version is a hash that includes the Secret values, which validate does not decrypt.
		v.ConfigVersion = ""
		v.Warnings = append(v.Warnings, fmt.Sprintf("node %s: used placeholders for %s, as validate decrypts no sops or age source; chalkctl config apply --dry-run %s reads their sources", name, strs.And(encrypted), name))
	}
	return v, c, nil
}
