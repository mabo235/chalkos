package client

// The names of the certificates and trusted values in chalkd's status, in CertificateStatus.name
// and TrustStatus.name. Clients look entries up by these names. Each flavor chooses the names for
// its own certificates.
const (
	// NameNode is the node's own certificate, which chalkd serves.
	NameNode = "node"
	// NameClusterCA is a CA of the node's cluster, which issues the node issuers and client
	// certificates.
	NameClusterCA = "cluster CA"
	// NameNodeIssuer is a CA of the cluster that issues node certificates. Control planes use it to
	// renew them.
	NameNodeIssuer = "node issuer"
)
