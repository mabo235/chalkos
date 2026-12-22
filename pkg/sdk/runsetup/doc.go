// Package runsetup prepares a run on a cluster's nodes, for chalkctl and the chalkos controller. It
// calls nodes with errors that include the node's name, takes the run's token and reports what that
// found. It also runs pending revocations, pushes the trust bundle, and renews node certificates.
// What it finds goes to callbacks.
package runsetup
