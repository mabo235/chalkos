package kube_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	v1 "github.com/chalkos-dev/chalkos/pkg/fleet/v1alpha1"
	"github.com/chalkos-dev/chalkos/pkg/sdk/secretsource"
	"github.com/chalkos-dev/chalkos/pkg/sdk/secretsource/kube"
)

var _ secretsource.Resolver = (*kube.Resolver)(nil)

// reader returns a client with the Secret bgp in the namespace fleet and the Secret other in
// another namespace. The namespace fleet also has the Clusters site and lab with their secrets
// stores and bootstrap clients. The client counts its Gets.
func reader(t *testing.T, gets *int) client.Reader {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := v1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	secret := func(name string, typ corev1.SecretType) *corev1.Secret {
		return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "fleet"}, Type: typ,
			Data: map[string][]byte{"secrets.json": []byte("{}"), "tls.key": []byte("key")}}
	}
	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "bgp", Namespace: "fleet"},
			Data:       map[string][]byte{"password": []byte("s3cret"), "binary": {0xff, 0xfe}},
		},
		&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "other", Namespace: "elsewhere"},
			Data:       map[string][]byte{"password": []byte("no")},
		},
		// The Cluster site refers to the Secret of its store and has a bootstrap client.
		&v1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "site", Namespace: "fleet"}, Spec: v1.ClusterSpec{
			Secrets:          &v1.SecretsSource{SecretRef: &v1.LocalRef{Name: "site-store"}},
			BootstrapClients: []v1.BootstrapClient{{SecretRef: &v1.LocalRef{Name: "site-bootstrap"}}},
		}},
		secret("site-store", corev1.SecretTypeOpaque),
		secret("site-bootstrap", corev1.SecretTypeTLS),
		// The Cluster lab uses the store that the controller creates.
		&v1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "lab", Namespace: "fleet"}},
		secret("lab-secrets", kube.StoreType),
		// This store belongs to a Cluster that does not exist yet.
		secret("copied", kube.StoreType),
	).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			*gets++
			return c.Get(ctx, key, obj, opts...)
		},
	}).Build()
}

// TestValueReadsTheKey reads keys of a Secret in the fleet's namespace. The Secret itself is read
// only once.
func TestValueReadsTheKey(t *testing.T) {
	var gets int
	r := kube.New(t.Context(), reader(t, &gets), "fleet")
	for range 2 {
		got, err := r.Value("kubernetes://bgp/password", "MachineConfig/a")
		if err != nil || got != "s3cret" {
			t.Fatalf("Value = %q, %v", got, err)
		}
	}
	if gets != 1 {
		t.Errorf("read the Secret %d times, want once", gets)
	}
}

// TestValueRefusesClusterKeys checks that Value refuses every Secret with a cluster's keys: a
// secrets store, recognised by its type or by its Cluster, and a bootstrap client. Secrets that a
// Cluster refers to are not even read.
func TestValueRefusesClusterKeys(t *testing.T) {
	for uri, want := range map[string]string{
		"kubernetes://site-store/secrets.json":  "the Secret fleet/site-store is the secrets store of the Cluster site",
		"kubernetes://site-bootstrap/tls.key":   "the Secret fleet/site-bootstrap is a bootstrap client of the Cluster site",
		"kubernetes://lab-secrets/secrets.json": "the Secret fleet/lab-secrets is the secrets store of the Cluster lab",
		"kubernetes://copied/secrets.json":      "the Secret fleet/copied is a cluster's secrets store, of the type fleet.chalkos.dev/secrets",
	} {
		t.Run(uri, func(t *testing.T) {
			var gets int
			r := kube.New(t.Context(), reader(t, &gets), "fleet")
			got, err := r.Value(uri, "")
			if !errors.Is(err, kube.ErrClusterKeys) {
				t.Fatalf("Value = %q, %v; want ErrClusterKeys", got, err)
			}
			if !strings.HasPrefix(err.Error(), want+": ") {
				t.Errorf("Value = %v, want the error to start %q", err, want)
			}
			if uri != "kubernetes://copied/secrets.json" && gets != 0 {
				t.Errorf("read the Secret %d times, want never", gets)
			}
		})
	}
}

// TestValueErrors checks that a source without a value is refused with an error that says why.
func TestValueErrors(t *testing.T) {
	for name, tc := range map[string]struct {
		uri  string
		want string
		is   func(error) bool
	}{
		"a missing Secret": {
			uri: "kubernetes://none/password", want: `read Secret fleet/none: secrets "none" not found`,
			is: apierrors.IsNotFound,
		},
		"a Secret of another namespace": {
			uri: "kubernetes://other/password", want: `read Secret fleet/other: secrets "other" not found`,
			is: apierrors.IsNotFound,
		},
		"a missing key": {
			uri: "kubernetes://bgp/none", want: `Secret fleet/bgp has no key "none"`,
			is: func(err error) bool { return errors.Is(err, kube.ErrNoKey) },
		},
		"a value not UTF-8": {
			uri: "kubernetes://bgp/binary", want: `the value of key "binary" of Secret fleet/bgp is not UTF-8 text`,
		},
		"another provider": {uri: "file://a.txt", want: `unknown secrets provider "file"`},
		"no provider URI": {
			uri: "password", want: "a Secret source must use a provider URI such as kubernetes://<secret>/<key>",
		},
		"a path with ://": {
			uri: "a/b://c", want: "a Secret source must use a provider URI such as kubernetes://<secret>/<key>",
		},
		"no key":       {uri: "kubernetes://bgp", want: "a kubernetes:// source names a Secret and its key: kubernetes://<secret>/<key>"},
		"an empty key": {uri: "kubernetes://bgp/", want: "a kubernetes:// source names a Secret and its key: kubernetes://<secret>/<key>"},
		"no Secret":    {uri: "kubernetes:///password", want: "a kubernetes:// source names a Secret and its key: kubernetes://<secret>/<key>"},
		"a path":       {uri: "kubernetes://bgp/a/b", want: "a kubernetes:// source names a Secret and its key: kubernetes://<secret>/<key>"},
		"a fragment":   {uri: "kubernetes://bgp/password#/x", want: "a kubernetes:// source names a Secret and its key: kubernetes://<secret>/<key>"},
		"a query":      {uri: "kubernetes://bgp/password?x", want: "a kubernetes:// source names a Secret and its key: kubernetes://<secret>/<key>"},
	} {
		t.Run(name, func(t *testing.T) {
			var gets int
			r := kube.New(t.Context(), reader(t, &gets), "fleet")
			got, err := r.Value(tc.uri, "")
			if err == nil || err.Error() != tc.want {
				t.Fatalf("Value = %q, %v; want the error %q", got, err, tc.want)
			}
			if tc.is != nil && !tc.is(err) {
				t.Errorf("the error %v does not wrap its cause", err)
			}
		})
	}
}

// TestValueTakesTheSchemeInAnyCase checks that KUBERNETES:// works like kubernetes://, as with
// chalkctl's providers.
func TestValueTakesTheSchemeInAnyCase(t *testing.T) {
	var gets int
	r := kube.New(t.Context(), reader(t, &gets), "fleet")
	if got, err := r.Value("Kubernetes://bgp/password", ""); err != nil || got != "s3cret" {
		t.Fatalf("Value = %q, %v", got, err)
	}
}

// TestValueEndsWithTheContext checks that nothing is read once the resolver's context has ended.
func TestValueEndsWithTheContext(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(ctx context.Context, _ client.WithWatch, _ client.ObjectKey, _ client.Object, _ ...client.GetOption) error {
			return ctx.Err()
		},
		List: func(ctx context.Context, _ client.WithWatch, _ client.ObjectList, _ ...client.ListOption) error {
			return ctx.Err()
		},
	}).Build()
	r := kube.New(ctx, c, "fleet")
	cancel()
	if _, err := r.Value("kubernetes://bgp/password", ""); !errors.Is(err, context.Canceled) {
		t.Fatalf("Value = %v, want context.Canceled", err)
	}
}

// TestPlaceholder checks that no source becomes a placeholder. A validation reads Kubernetes
// Secrets just like a delivery.
func TestPlaceholder(t *testing.T) {
	var gets int
	r := kube.New(t.Context(), reader(t, &gets), "fleet")
	for _, uri := range []string{"kubernetes://bgp/password", "sops://a.yaml", "x"} {
		if r.Placeholder(uri) {
			t.Errorf("Placeholder(%q) = true", uri)
		}
	}
}
