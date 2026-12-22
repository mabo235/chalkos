// Package deliver is the front end for config deliveries and upgrades, shared by chalkctl and the
// chalkos controller.
//
// It reads the config and the image contract of each node from the cluster files, once per node. It
// compares that config with the one the node runs and runs the preflight checks. Then it prepares
// each node's request for the engine: Front for a delivery of config, and Upgrade for an upgrade to
// the cluster files' images.
//
// ClusterDeclarations reads the materials that a cluster's images declare. The cluster's secrets
// are generated from them.
//
// Progress is reported through callbacks, so a command can print it and a controller can record it.
package deliver
