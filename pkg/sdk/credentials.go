package sdk

import (
	"crypto/tls"
	"fmt"
	"time"

	"github.com/chalkos-dev/chalkos/pkg/clustersecrets"
	"github.com/chalkos-dev/chalkos/pkg/pki"
)

// AdminValidity is the lifetime of a certificate from AdminCertificate. The certificate serves one
// run of a command or one reconcile and is never stored.
const AdminValidity = time.Hour

// AdminCertificate issues an admin client certificate at now, from the cluster CA of s that
// currently issues. Only nodes of that cluster accept it, including nodes that missed the accept
// phase of a rotation. name identifies the caller in chalkd's logs and errors, for example
// "chalkctl" or the name of a Cluster API provider.
func AdminCertificate(s clustersecrets.Secrets, name string, now time.Time) (*tls.Certificate, error) {
	ck, err := pki.IssueClient(s.CA.Current.CertKey(), name, pki.RoleAdmin, AdminValidity, now)
	if err != nil {
		return nil, fmt.Errorf("issue an admin certificate: %w", err)
	}
	cert, err := tls.X509KeyPair([]byte(ck.Certificate), []byte(ck.Key))
	if err != nil {
		return nil, fmt.Errorf("load the admin certificate: %w", err)
	}
	return &cert, nil
}
