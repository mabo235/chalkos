package sdk

import (
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"fmt"
	"strings"
	"time"

	"github.com/chalkos-dev/chalkos/pkg/pki"
	"github.com/chalkos-dev/chalkos/pkg/schema"
)

// CheckImageBootstrapCA refuses an image whose Bootstrap CA would not accept any of the client
// certificates as an admin, by the same check chalkd makes. A node that boots the image in
// maintenance mode accepts only clients of that CA. This also applies after an install that
// activated the image and then failed. The error wraps ErrBootstrapRefused and names the image's
// CAs. An image without a Bootstrap CA accepts any client in maintenance mode and passes.
func CheckImageBootstrapCA(md schema.Metadata, clients []tls.Certificate) error {
	if md.BootstrapCA == "" {
		return nil
	}
	cas, err := pki.ParseCABundle(md.BootstrapCA)
	if err != nil {
		return fmt.Errorf("the image's Bootstrap CA: %w", err)
	}
	pool := x509.NewCertPool()
	for _, ca := range cas {
		pool.AddCert(ca)
	}
	now := time.Now()
	for _, c := range clients {
		if acceptsAsAdmin(c, pool, now) {
			return nil
		}
	}
	return fmt.Errorf("%w: the image accepts installers of %s alone in maintenance mode, and none of the client certificates comes from it",
		ErrBootstrapRefused, describeCAs(cas))
}

// acceptsAsAdmin reports whether a node that verifies clients against pool accepts c as an admin.
// It decides as chalkd does. The certificate must verify, together with the intermediates it
// presents, and pki.ClientRole must be admin. That role needs a certificate issued directly by a CA
// in the pool.
func acceptsAsAdmin(c tls.Certificate, pool *x509.CertPool, now time.Time) bool {
	presented := make([]*x509.Certificate, 0, len(c.Certificate))
	for _, der := range c.Certificate {
		cert, err := x509.ParseCertificate(der)
		if err != nil {
			return false
		}
		presented = append(presented, cert)
	}
	chains, err := pki.VerifyClient(presented, pool, now)
	if err != nil {
		return false
	}
	role, ok := pki.ClientRole(chains)
	return ok && role == pki.RoleAdmin
}

// describeCAs lists CA certificates by common name and the start of their fingerprint, for example
// "the Bootstrap CA acme bootstrap 2027 (ab12cd34)".
func describeCAs(cas []*x509.Certificate) string {
	names := make([]string, len(cas))
	for i, ca := range cas {
		names[i] = fmt.Sprintf("%s (%s)", ca.Subject.CommonName, pki.Fingerprint(ca.Raw)[:8])
	}
	return bootstrapCAs(names)
}

// bootstrapCAs formats the names of Bootstrap CAs for an error message.
func bootstrapCAs(names []string) string {
	if len(names) == 1 {
		return "the Bootstrap CA " + names[0]
	}
	return "the Bootstrap CAs " + strings.Join(names, ", ")
}

// describeAcceptableCAs lists the CAs of a TLS certificate request by common name, for example "the
// Bootstrap CA acme bootstrap 2027". The subjects are DER; one that does not decode is shown in
// hex.
func describeAcceptableCAs(subjects [][]byte) string {
	names := make([]string, len(subjects))
	for i, der := range subjects {
		var rdn pkix.RDNSequence
		if _, err := asn1.Unmarshal(der, &rdn); err != nil {
			names[i] = fmt.Sprintf("%x", der)
			continue
		}
		var n pkix.Name
		n.FillFromRDNSequence(&rdn)
		names[i] = n.CommonName
		if names[i] == "" {
			names[i] = n.String()
		}
	}
	return bootstrapCAs(names)
}
