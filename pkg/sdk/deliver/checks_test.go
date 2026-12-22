package deliver_test

import (
	"strings"
	"testing"
	"time"

	"github.com/chalkos-dev/chalkos/pkg/clustersecrets/secretstest"
	"github.com/chalkos-dev/chalkos/pkg/sdk"
	"github.com/chalkos-dev/chalkos/pkg/sdk/deliver"
	"github.com/chalkos-dev/chalkos/pkg/sdk/deliver/delivertest"
	"github.com/chalkos-dev/chalkos/pkg/storage"
)

// TestCheckDeclaredWithoutSecrets proves that no declared material is checked without secrets. With
// secrets, an image whose secrets.json does not parse is refused.
func TestCheckDeclaredWithoutSecrets(t *testing.T) {
	c := delivertest.Cluster(t, "n1")
	if w, err := deliver.CheckDeclared(c, nil, "test-metal", sdk.Contract{Secrets: []byte{}}); w != nil || err != nil {
		t.Errorf("CheckDeclared without secrets = %q, %v", w, err)
	}
	s := secretstest.Cluster(t, "lab", time.Now())
	if _, err := deliver.CheckDeclared(c, &s, "test-metal", sdk.Contract{Secrets: []byte{}}); err == nil || !strings.HasPrefix(err.Error(), "the image test-metal: parse secrets.json: ") {
		t.Errorf("CheckDeclared of an unparsable secrets.json = %v", err)
	}
}

// TestImageLabel proves that the label is the image's name and the first 12 hex digits of its root
// hash.
func TestImageLabel(t *testing.T) {
	if got := deliver.ImageLabel("test-metal", nil); got != "test-metal" {
		t.Errorf("ImageLabel without a root hash = %q", got)
	}
	if got := deliver.ImageLabel("test-metal", []byte{0xab, 0xab, 0xab, 0xab, 0xab, 0xab, 0xab}); !strings.HasPrefix(got, "test-metal@abababababab") {
		t.Errorf("ImageLabel = %q", got)
	}
}

// TestCheckCutoffWithoutSecrets proves that every node passes without secrets, which hold the
// cutoffs.
func TestCheckCutoffWithoutSecrets(t *testing.T) {
	if r, err := deliver.CheckCutoff(t.Context(), nil, nil, "n1", false); r != nil || err != nil {
		t.Errorf("CheckCutoff = %v, %v", r, err)
	}
}

// TestFailedUnitsWarning proves that the warning lists the failed units that a trial does not
// ignore.
func TestFailedUnitsWarning(t *testing.T) {
	if got := deliver.FailedUnitsWarning([]string{"a.service"}, []string{"a.service"}); got != "" {
		t.Errorf("FailedUnitsWarning = %q", got)
	}
	if got := deliver.FailedUnitsWarning([]string{"a.service", "b.service"}, nil); !strings.HasPrefix(got, "units failed already: a.service, b.service; ") {
		t.Errorf("FailedUnitsWarning = %q", got)
	}
}

// TestFallbackNeeded proves that the fallback is enrolled on a new TPM2 volume and on one that a
// reset recreates.
func TestFallbackNeeded(t *testing.T) {
	s := storage.Section{Fallback: storage.FallbackRecoveryKey, Volumes: map[string]storage.Volume{"data": {Encryption: storage.EncryptionTPM2}}}
	if !deliver.FallbackNeeded(s, nil, "") || deliver.FallbackNeeded(s, []string{"data"}, "") || !deliver.FallbackNeeded(s, []string{"data"}, "data") {
		t.Error("FallbackNeeded")
	}
}

// TestRequireSecretsOf proves that secrets of another cluster are refused, and that a cluster
// without a name accepts any.
func TestRequireSecretsOf(t *testing.T) {
	s := secretstest.Cluster(t, "lab", time.Now())
	if err := deliver.RequireSecretsOf(deliver.NewCluster(nil, nil, nil), s); err != nil {
		t.Errorf("RequireSecretsOf of a nameless cluster = %v", err)
	}
	if err := deliver.RequireSecretsOf(delivertest.Cluster(t, "n1"), s); err != nil {
		t.Errorf("RequireSecretsOf of lab = %v", err)
	}
	edge := secretstest.Cluster(t, "edge", time.Now())
	if err := deliver.RequireSecretsOf(delivertest.Cluster(t, "n1"), edge); err == nil || err.Error() != "the secrets file is cluster edge's, not lab's" {
		t.Errorf("RequireSecretsOf of edge's secrets = %v", err)
	}
}

// TestRetiredListed proves that a cluster whose cluster files list a retired name is refused, and
// that the error names the document declaring it. A partial cluster is not checked.
func TestRetiredListed(t *testing.T) {
	c := delivertest.Cluster(t, "n1")
	s := secretstest.Cluster(t, "lab", time.Now())
	if err := deliver.RetiredListed(c, s); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Retire("n1"); err != nil {
		t.Fatal(err)
	}
	err := deliver.RetiredListed(c, s)
	if err == nil || !strings.HasPrefix(err.Error(), "n1 is retired, but MachinePool lab (") || !strings.HasSuffix(err.Error(), " declares it; remove it from the cluster files") {
		t.Errorf("RetiredListed = %v", err)
	}
	if err := deliver.RetiredListed(deliver.NewCluster(nil, nil, nil), s); err != nil {
		t.Errorf("RetiredListed of a partial cluster = %v", err)
	}
}
