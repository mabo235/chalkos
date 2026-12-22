// Package statusview writes a node's status as text for chalkctl status and the console, and the
// list of disks for chalkctl disks.
package statusview

import (
	"bytes"
	"cmp"
	"encoding/hex"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"
	"time"

	nodev1 "github.com/chalkos-dev/chalkos/pkg/api/node/v1"
	"github.com/chalkos-dev/chalkos/pkg/hook/display"
)

// Fleet compares what a node reports with the cluster files. Only chalkctl implements it, because
// the console has no cluster files.
type Fleet interface {
	// ConfigState says whether the slot of the node's running image has the config that chalkctl
	// delivers.
	ConfigState(s *nodev1.StatusResponse) string
	// StagedConfigState says the same for the slot of the staged image.
	StagedConfigState(s *nodev1.StatusResponse) string
	// PlatformLine returns the status line for the platform the node reports.
	PlatformLine(reported string) string
	// ImageLine returns the status line for a store that is not the image in the cluster files. It
	// is empty if there is nothing to say.
	ImageLine(boot *nodev1.BootStatus) string
	// Compare compares the node with status s with the cluster files.
	Compare(s *nodev1.StatusResponse) Comparison
}

// Options are what Write adds to a node's status.
type Options struct {
	// Node is the node's name. It replaces <node> in the commands that a certificate's problem
	// recommends.
	Node string
	// Fleet compares the node with the cluster files. If it is nil, nothing is compared.
	Fleet Fleet
	// Flavor is the section of the image's flavor, written after the outputs. If it is nil, there
	// is no section.
	Flavor *Flavor
	// ModulePolicy is the state of the module policy as reported by Info. If it is nil, there is no
	// line for it, as on the console, where the header shows it.
	ModulePolicy *nodev1.ModulePolicyStatus
}

// Flavor is a flavor's section of a node's status. It has the blocks that the flavor's status hooks
// returned.
type Flavor struct {
	// Name is the name of the flavor in the node's Info.
	Name   string
	Blocks []display.Block
	// Err says why a status hook could not be read. It is nil if all were read.
	Err error
}

// WriteBlocks writes the blocks of a status hook's facts. The table of a block is indented below
// its line.
func WriteBlocks(w io.Writer, blocks []display.Block) error {
	for _, b := range blocks {
		fmt.Fprintln(w, b.Line)
		if b.Table == nil {
			continue
		}
		t := Table(w)
		fmt.Fprintln(t, "  "+strings.Join(b.Table.Columns, "\t"))
		for _, row := range b.Table.Rows {
			fmt.Fprintln(t, "  "+strings.Join(row, "\t"))
		}
		if err := t.Flush(); err != nil {
			return err
		}
	}
	return nil
}

// BlockProblem returns a problem block's line for the summary of the status. It removes the colon
// at the end of a line that has a table below it.
func BlockProblem(b display.Block) string {
	return strings.TrimSuffix(b.Line, ":")
}

// Table returns a writer that aligns columns separated by tabs, as in all tables of chalkctl. It
// writes to w when it is flushed.
func Table(w io.Writer) *tabwriter.Writer {
	return tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
}

// Write writes s in the form that chalkctl status prints.
func Write(w io.Writer, s *nodev1.StatusResponse, o Options) error {
	unread := sectionErrors(s)
	// unknown reports whether the node could not read the section. If so, it writes a line that
	// says why in place of the section.
	unknown := func(section string) bool {
		msg, ok := unread[section]
		if ok {
			fmt.Fprintln(w, SectionErrorLine(section, msg))
			delete(unread, section)
		}
		return ok
	}
	if !unknown("config") {
		// A node installed before config documents existed has no config version, only an identity.
		config := "config " + cmp.Or(s.ConfigVersion, "none")
		if o.Fleet != nil {
			config += " (" + o.Fleet.ConfigState(s) + ")"
		}
		fmt.Fprintln(w, config)
	}
	if activation := s.GetConfigActivation(); activation != nil {
		writeActivation(w, activation)
	}
	if s.Trial != nil {
		fmt.Fprintln(w, TrialLine(s.Trial))
	}
	if s.TrialError != "" {
		fmt.Fprintf(w, "the record of a config's trial cannot be read: %s; other changes are refused until config rollback restores the previous config\n", s.TrialError)
	}
	if s.PreviousConfigVersion != "" {
		fmt.Fprintf(w, "previous config %s (config rollback restores it)\n", s.PreviousConfigVersion)
	}
	unknown("previous config")
	if s.Boot.GetStaged() != nil && !unknown("staged config") {
		staged := "staged config " + cmp.Or(s.StagedConfigVersion, "none")
		if o.Fleet != nil {
			staged += " (" + o.Fleet.StagedConfigState(s) + ")"
		}
		fmt.Fprintln(w, staged)
	}
	if p := s.PendingConfig; p != nil {
		fmt.Fprintln(w, PendingLine(p))
	}
	unknown("pending config")
	if o.Fleet != nil {
		fmt.Fprintln(w, o.Fleet.PlatformLine(s.Platform))
	} else {
		fmt.Fprintln(w, "platform "+s.Platform)
	}
	for _, line := range BootLines(s.Boot) {
		fmt.Fprintln(w, line)
	}
	if o.Fleet != nil {
		if line := o.Fleet.ImageLine(s.Boot); line != "" {
			fmt.Fprintln(w, line)
		}
	}
	if o.ModulePolicy != nil {
		fmt.Fprintln(w, ModulePolicyLine(o.ModulePolicy))
	}
	if !unknown("volumes") && len(s.Volumes) > 0 {
		t := Table(w)
		fmt.Fprintln(t, "VOLUME\tDISK\tMOUNT POINT\tSTATE")
		for _, v := range s.Volumes {
			fmt.Fprintf(t, "%s\t%s\t%s\t%s\n", v.Name, v.Disk, v.MountPoint, VolumeState(v))
		}
		if err := t.Flush(); err != nil {
			return err
		}
	}
	unknown("disks")
	for _, d := range s.Disks {
		if d.Error != "" {
			fmt.Fprintf(w, "disk %s: %s\n", d.Name, d.Error)
		}
	}
	if len(s.Outputs) > 0 {
		t := Table(w)
		fmt.Fprintln(t, "OUTPUT\tHASH\tSTATE")
		for _, out := range s.Outputs {
			fmt.Fprintln(t, OutputLine(out))
		}
		if err := t.Flush(); err != nil {
			return err
		}
	}
	if f := o.Flavor; f != nil {
		if err := WriteBlocks(w, f.Blocks); err != nil {
			return err
		}
		if f.Err != nil {
			fmt.Fprintln(w, SectionErrorLine(f.Name, f.Err.Error()))
		}
	}
	if len(s.Certificates) > 0 {
		fmt.Fprintln(w, "certificates:")
		t := Table(w)
		for _, c := range s.Certificates {
			fmt.Fprintln(t, CertificateLine(c, o.Node))
		}
		if err := t.Flush(); err != nil {
			return err
		}
	}
	if len(s.Trust) > 0 {
		fmt.Fprintln(w, "trust:")
		t := Table(w)
		for _, tr := range s.Trust {
			fmt.Fprintln(t, TrustLine(tr))
		}
		if err := t.Flush(); err != nil {
			return err
		}
	}
	if m := s.Materials; m != nil {
		fmt.Fprintln(w, MaterialsLine(m))
	}
	unknown("materials")
	if s.Time != nil {
		fmt.Fprintln(w, TimeLine(s.Time))
	}
	for _, u := range s.FailedUnits {
		fmt.Fprintf(w, "failed unit %s\n", u)
	}
	unknown("failed units")
	// A newer node may report errors for sections that this program does not know.
	for _, e := range s.Errors {
		unknown(e.Section)
	}
	return nil
}

// sectionErrors returns the errors of the sections that the node could not read, by section.
func sectionErrors(s *nodev1.StatusResponse) map[string]string {
	errs := map[string]string{}
	for _, e := range s.Errors {
		errs[e.Section] = e.Message
	}
	return errs
}

// SectionErrorLine returns the status line for a section that the node could not read.
func SectionErrorLine(section, message string) string {
	return section + " unknown: " + message
}

func writeActivation(w io.Writer, activation *nodev1.ConfigActivation) {
	if version := activation.GetCompletedVersion(); version != "" {
		earlier := ""
		if activation.GetFromEarlierBoot() {
			earlier = " (earlier boot)"
		}
		fmt.Fprintf(w, "activated config %s%s\n", version, earlier)
	} else {
		fmt.Fprintln(w, "activated config unrecorded")
	}
	attempt := "activation of " + activation.GetTargetVersion()
	if activation.GetAttemptFromEarlierBoot() {
		attempt += " (earlier boot)"
	}
	switch activation.GetState() {
	case nodev1.ActivationState_ACTIVATION_STATE_IN_PROGRESS:
		if activation.GetTargetVersion() == "" {
			fmt.Fprintln(w, "an activation is in progress")
			break
		}
		fmt.Fprintf(w, "%s in progress: %s\n", attempt, activation.GetStep())
	case nodev1.ActivationState_ACTIVATION_STATE_FAILED:
		fmt.Fprintf(w, "%s failed: %s\n", attempt, activation.GetFailedStep())
	case nodev1.ActivationState_ACTIVATION_STATE_INTERRUPTED:
		fmt.Fprintf(w, "%s interrupted: %s\n", attempt, activation.GetStep())
	case nodev1.ActivationState_ACTIVATION_STATE_UNKNOWN:
		fmt.Fprintln(w, "the config activation record could not be read")
	}
	if activation.GetUnwritten() {
		fmt.Fprintln(w, "the config activation record could not be written, so it may be out of date; the journal says why")
	}
}

// VolumeState returns a volume's state as shown in the volume table.
func VolumeState(v *nodev1.VolumeStatus) string {
	switch {
	case !v.Present:
		return "missing"
	case v.Mounted:
		return "mounted"
	case v.MountPoint != "":
		return "not mounted"
	}
	return "present"
}

// TrialLine returns the status line for a config on trial.
func TrialLine(tr *nodev1.ConfigTrial) string {
	line := fmt.Sprintf("config %s on trial until %s: it rolls back to config %s unless config confirm confirms it", tr.Version, DeadlineOf(tr), tr.PreviousVersion)
	if len(tr.IgnoreUnits) > 0 {
		line += "; its health check leaves out " + strings.Join(tr.IgnoreUnits, ", ")
	}
	switch {
	case tr.Error != "" && tr.RollbackChanged:
		line += "; an attempt to roll the config back failed after it changed the node and is tried again each minute: " + tr.Error +
			"; config confirm no longer keeps the config, and config rollback finishes the rollback now"
	case tr.Error != "":
		line += "; an attempt to roll the config back failed and is tried again each minute: " + tr.Error
	}
	return line
}

// DeadlineOf returns the deadline of a config's trial in UTC.
func DeadlineOf(tr *nodev1.ConfigTrial) string {
	return tr.Deadline.AsTime().UTC().Format(time.RFC3339)
}

// PendingLine returns the status line for a config that waits on the node for its next upgrade.
// Such a config has not been checked yet.
func PendingLine(p *nodev1.PendingConfig) string {
	return fmt.Sprintf("pending config %s (unchecked, since %s; the next upgrade checks it against its image)", p.GetVersion(), p.GetSince().AsTime().UTC().Format(time.RFC3339))
}

// BootLines returns the status lines for the node's boot: the running image, an upgrade that boots
// next, the image that a rollback boots, and an upgrade that failed. The last lines that the failed
// image logged follow it.
func BootLines(b *nodev1.BootStatus) []string {
	if b == nil {
		return nil
	}
	running := BootImageName(b.Running)
	if b.Error != "" {
		return []string{fmt.Sprintf("image %s; its boot is unknown: %s", running, b.Error)}
	}
	line := "image " + running
	// A container starts its image without a boot entry.
	if b.Entry != "" {
		line += ", booted from " + b.Entry
	}
	if !b.Blessed {
		line += ", not found healthy yet"
	}
	lines := []string{line}
	switch {
	case b.Staged != nil && bytes.Equal(b.GetRollback().GetRootHash(), b.Staged.GetRootHash()):
		lines = append(lines, fmt.Sprintf("rollback to %s staged; it boots next", BootImageName(b.Staged)))
	case b.Staged != nil && b.StagedState == nodev1.SlotState_SLOT_STATE_STAGED:
		lines = append(lines, fmt.Sprintf("upgrade to %s staged; node activate makes it boot next", BootImageName(b.Staged)))
	case b.Staged != nil:
		lines = append(lines, fmt.Sprintf("upgrade to %s active; it boots next", BootImageName(b.Staged)))
	}
	if b.Previous != nil {
		lines = append(lines, fmt.Sprintf("previous image %s (upgrade --rollback boots it)", BootImageName(b.Previous)))
	}
	if b.Failed != nil {
		lines = append(lines, fmt.Sprintf("upgrade to %s failed: rolled back to %s", BootImageName(b.Failed), running))
		for _, l := range b.Journal {
			lines = append(lines, "  "+l)
		}
	}
	return lines
}

// CertificateLine returns the status line for a certificate, with tabs between its columns.
func CertificateLine(c *nodev1.CertificateStatus, node string) string {
	line := fmt.Sprintf("  %s\texpires %s", c.Name, c.NotAfter.AsTime().UTC().Format(time.DateOnly))
	if c.NotAfter == nil {
		line = fmt.Sprintf("  %s\texpiry unknown", c.Name)
	}
	if c.Problem != "" {
		line += "\t" + strings.ReplaceAll(c.Problem, "<node>", node)
	}
	return line
}

// TrustLine returns a line of the status's trust section. It has the name of what is trusted and
// the first 16 hex digits of each fingerprint, and marks the one that issues.
func TrustLine(t *nodev1.TrustStatus) string {
	var fps []string
	for _, fp := range t.Fingerprints {
		short := fp[:min(16, len(fp))]
		if fp == t.Issuing {
			short += " (issues)"
		}
		fps = append(fps, short)
	}
	return fmt.Sprintf("  %s\t%s", t.Name, strings.Join(fps, ", "))
}

// ModulePolicyLine returns the status line for the module policy, which makes the kernel load
// modules only from the running image.
func ModulePolicyLine(m *nodev1.ModulePolicyStatus) string {
	switch m.GetState() {
	case nodev1.ModulePolicyState_MODULE_POLICY_STATE_ENFORCED:
		return "module policy: enforced (version " + m.GetVersion() + ")"
	case nodev1.ModulePolicyState_MODULE_POLICY_STATE_NOT_ENFORCED:
		return "module policy: not enforced (no Secure Boot): " + m.GetDetail()
	case nodev1.ModulePolicyState_MODULE_POLICY_STATE_FAILED:
		return "module policy: failed: " + m.GetDetail()
	case nodev1.ModulePolicyState_MODULE_POLICY_STATE_TAMPERED:
		return "module policy: tampered: " + m.GetDetail() + "; the node's journal holds the audit records"
	case nodev1.ModulePolicyState_MODULE_POLICY_STATE_OFF:
		return "module policy: off (the image leaves it out)"
	case nodev1.ModulePolicyState_MODULE_POLICY_STATE_NOT_APPLICABLE:
		return "module policy: not applicable (the node runs on its container host's kernel)"
	}
	return "module policy: unknown"
}

// MaterialsLine returns the status line for the materials a node has. It lists the granted units
// that do not run with the current materials.
func MaterialsLine(m *nodev1.MaterialsStatus) string {
	line := fmt.Sprintf("materials: cluster %s, store version %d", m.Cluster, m.StoreVersion)
	if len(m.PendingUnits) > 0 {
		line += "; pending units " + strings.Join(m.PendingUnits, ", ") + " (failed, or not restarted since their files changed)"
	}
	return line
}

// TimeLine returns the status line for the node's clock.
func TimeLine(t *nodev1.TimeStatus) string {
	switch {
	case t.HostClock:
		return "time: the host's clock"
	case t.Error != "":
		return "time: unknown: " + t.Error
	case !t.Synchronised:
		return "time: not synchronised; certificates are checked against this clock"
	}
	return fmt.Sprintf("time: synchronised to %s, offset %+.6f s", t.Source, t.OffsetSeconds)
}

// OutputLine returns the status line for an output. It has the start of the hash of the files the
// node serves. It also says whether the last render passed, why it failed, or that there was none
// yet.
func OutputLine(o *nodev1.OutputStatus) string {
	hash := "none"
	if len(o.Hash) >= 12 {
		hash = o.Hash[:12]
	}
	state := "rendered"
	switch {
	case o.Error != "":
		state = "failed: " + o.Error
	case o.Hash == "":
		state = "not rendered yet"
	}
	return o.Name + "\t" + hash + "\t" + state
}

// shortHash is how many hex digits of a root hash or git revision are shown for an image.
const shortHash = 12

// ImageName returns a name for an image, such as 3fa9c1e2b7d0 (v1.5.0, a1b2c3d4e5f6). It starts
// with the root hash of the image's store, which identifies the image. The tag and revision it was
// built from follow if they are known.
func ImageName(rootHash []byte, revision, tag string) string {
	name := hex.EncodeToString(rootHash)
	name = name[:min(len(name), shortHash)]
	if name == "" {
		name = "unknown"
	}
	var about []string
	if tag != "" {
		about = append(about, tag)
	}
	if revision != "" {
		// Keep the -dirty suffix of a flake's dirty revision when the digits are cut.
		r, dirty := strings.CutSuffix(revision, "-dirty")
		r = r[:min(len(r), shortHash)]
		if dirty {
			r += "-dirty"
		}
		about = append(about, r)
	}
	if len(about) > 0 {
		name += " (" + strings.Join(about, ", ") + ")"
	}
	return name
}

// BootImageName returns the ImageName of an image that a node reports.
func BootImageName(b *nodev1.BootImage) string {
	return ImageName(b.GetRootHash(), b.GetRevision(), b.GetTag())
}

// WriteDisks writes the table of a node's disks, each followed by its partitions.
func WriteDisks(w io.Writer, disks []*nodev1.Disk) error {
	t := Table(w)
	fmt.Fprintln(t, "DEVICE\tSIZE\tTYPE\tMODEL\tSERIAL\tWWN\tUSE")
	for _, d := range disks {
		fmt.Fprintf(t, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", d.Device, Size(d.Size), d.Type, d.Model, d.Serial, d.Wwn, d.Usage)
		for _, part := range d.Partitions {
			fmt.Fprintf(t, "  %s\t%s\t%s\t%s\t\t\t\n", part.Device, Size(part.Size), part.Label, part.Content)
		}
	}
	return t.Flush()
}

// Size formats a number of bytes in binary units with at most one decimal, such as 1.5G.
func Size(n uint64) string {
	units := []string{"B", "K", "M", "G", "T", "P"}
	v := float64(n)
	i := 0
	for v >= 1024 && i < len(units)-1 {
		v /= 1024
		i++
	}
	return strings.TrimSuffix(fmt.Sprintf("%.1f", v), ".0") + units[i]
}
