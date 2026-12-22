// Package rotation rotates a cluster's secrets on its nodes, one bounded step per call. chalkctl
// rotate and the rotations of a Cluster API provider use this driver. A Store keeps the secrets and
// the state of the rotation. The caller passes the nodes on every call.
//
// The driver runs the rotations of the cluster CA and the node issuer itself, since every node
// takes part in them. A material or group rotates as the flavor's descriptor declares it, through
// the flavor's hooks. It rotates generically if nothing is declared.
//
// The driver asks the caller's flavors which nodes hold the node issuer. It leaves out nodes that
// the secrets list as revoked or retired. The package does not depend on any particular flavor.
package rotation
