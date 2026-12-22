// Package kube keeps a cluster's runs in Kubernetes. The chalkos controller uses it, as can any
// other executor that shares the cluster with it.
//
//   - RunStore keeps the run record, with its fencing token, in the Cluster's status.run.
//   - Lease is the cluster's Lease of coordination.k8s.io, chalkos-cluster-<cluster> in the
//     Cluster's namespace. It decides who may run.
//
// chalkctl does not take the Lease yet.
package kube
