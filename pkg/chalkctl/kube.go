package chalkctl

import (
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/chalkos-dev/chalkos/pkg/fleet/kube"
)

// kubeClient returns a client for the location's Kubernetes cluster. It comes from a.kube if a test
// set that, or else from the kubeconfig.
func (a *app) kubeClient(l kube.Location) (client.Client, error) {
	if a.kube != nil {
		return a.kube(l)
	}
	return l.Client()
}
