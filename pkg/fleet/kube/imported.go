package kube

import (
	"cmp"
	"fmt"
	"maps"
	"slices"

	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	v1 "github.com/chalkos-dev/chalkos/pkg/fleet/v1alpha1"
)

// Names written by the chalkos controller that chalkctl cluster import reads while it waits.
const (
	conditionSecretsReady = "SecretsReady"
	// DriftConfig and DriftImage are values of NodeRead.Drift. They mean that the node runs a
	// config or an image other than the one its objects give it, according to the Machine's
	// UpToDate condition.
	DriftConfig = "ConfigDrift"
	DriftImage  = "ImageDrift"
	// DriftNewerTrust is a value of NodeRead.Drift. It means that the node holds a newer trust
	// generation than the store chalkctl imports.
	DriftNewerTrust = "NewerTrust"
)

// NodeRead is what the controller has read from a node of an imported cluster.
type NodeRead struct {
	Name string
	// Image and Config are what the node runs. DesiredImage and DesiredConfig are what its objects
	// give it.
	Image, DesiredImage, Config, DesiredConfig string
	Trust                                      int64
	// Waiting describes what is still missing for the node; empty once it is read and up to date.
	Waiting string
	// Drift is DriftConfig, DriftImage or DriftNewerTrust; empty otherwise.
	Drift string
}

// Imported reports how far the controller has read a cluster that chalkctl cluster import created
// paused. It returns a row for each node in nodes, in their order, and what is still missing. A
// node with a trust generation older than trust, the imported store's, does not count as missing:
// the controller's first run brings it up to date.
func (o Objects) Imported(nodes []string, trust uint64) (rows []NodeRead, waiting []string) {
	c := o.Cluster
	switch {
	case c.Status.ObservedGeneration != c.Generation:
		waiting = append(waiting, "the controller to read the Cluster")
	case !apimeta.IsStatusConditionTrue(c.Status.Conditions, conditionSecretsReady):
		waiting = append(waiting, "the secrets store read: "+message(c.Status.Conditions, conditionSecretsReady))
	case !apimeta.IsStatusConditionTrue(c.Status.Conditions, v1.ConditionInitialized):
		waiting = append(waiting, "the bootstrap recorded: "+message(c.Status.Conditions, v1.ConditionInitialized))
	}
	for _, name := range slices.Sorted(maps.Keys(c.Spec.Images)) {
		if c.Status.Images[name].Digest == "" {
			waiting = append(waiting, "the image "+name+" pinned")
		}
	}
	for _, n := range nodes {
		r := NodeRead{Name: n}
		i := slices.IndexFunc(o.Machines, func(m v1.Machine) bool { return m.Name == n })
		if i < 0 {
			r.Waiting = "no Machine yet"
			rows = append(rows, r)
			waiting = append(waiting, n+": "+r.Waiting)
			continue
		}
		m := o.Machines[i]
		if os := m.Status.OS; os != nil {
			r.Image, r.DesiredImage, r.Trust = os.RootHash, os.DesiredRootHash, os.TrustGeneration
		}
		if cv := m.Status.Config; cv != nil {
			r.Config, r.DesiredConfig = cv.Running, cv.Desired
		}
		up := apimeta.FindStatusCondition(m.Status.Conditions, v1.ConditionUpToDate)
		switch {
		case up != nil && up.Status == metav1.ConditionFalse && (up.Reason == DriftConfig || up.Reason == DriftImage):
			r.Drift = up.Reason
		case r.Trust > int64(trust):
			r.Drift = DriftNewerTrust
		case m.Status.ObservedGeneration != m.Generation:
			r.Waiting = "the controller to read the Machine"
		case m.Status.Phase != v1.MachineRunning:
			why := "not read yet"
			if ready := apimeta.FindStatusCondition(m.Status.Conditions, v1.ConditionReady); ready != nil && ready.Message != "" {
				why = ready.Message
			}
			r.Waiting = cmp.Or(string(m.Status.Phase), string(v1.MachinePending)) + ": " + why
		case r.Image == "" || r.Image != r.DesiredImage || r.Config == "" || r.Config != r.DesiredConfig || up == nil || up.Status != metav1.ConditionTrue:
			r.Waiting = "the node's image and config compared"
		}
		if r.Waiting != "" {
			waiting = append(waiting, n+": "+r.Waiting)
		}
		rows = append(rows, r)
	}
	return rows, waiting
}

// message returns the reason and message of the condition with the given type.
func message(conds []metav1.Condition, typ string) string {
	c := apimeta.FindStatusCondition(conds, typ)
	if c == nil {
		return "not written yet"
	}
	return fmt.Sprintf("%s: %s", c.Reason, c.Message)
}
