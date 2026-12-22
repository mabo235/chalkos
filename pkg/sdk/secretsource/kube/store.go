package kube

import (
	"context"
	"errors"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/chalkos-dev/chalkos/pkg/clustersecrets"
	v1 "github.com/chalkos-dev/chalkos/pkg/fleet/v1alpha1"
)

const (
	// StoreKey is the key of the Secret under which the cluster's plaintext secrets file is stored.
	StoreKey = "secrets.json"
	// StoreType is the type of the Secrets that this package creates for clusters.
	StoreType corev1.SecretType = "fleet.chalkos.dev/secrets"
)

// Errors of the store. They say which Secret is wrong and why, and never include a value from it.
var (
	// ErrStoreNotFound is returned by LoadStore if the Secret does not exist.
	ErrStoreNotFound = errors.New("the cluster's secrets store does not exist")
	// ErrStoreInvalid is returned by LoadStore if the Secret lacks the key, or if its secrets file
	// is unreadable or belongs to another cluster. It is also returned for a managed store that
	// this package did not create for the cluster.
	ErrStoreInvalid = errors.New("the Secret holds no secrets file of the cluster chalkos reads")
	// ErrStoreConflict is returned by a write if the Secret changed since it was read, by
	// CreateStore if the Secret exists, and by Unchanged if the store has another version.
	ErrStoreConflict = errors.New("the cluster's secrets store changed since it was read")
)

// Managed reports whether the cluster's Secret is created by CreateStore. That is the case if the
// Cluster does not refer to one.
func Managed(c *v1.Cluster) bool { return c.Spec.Secrets == nil || c.Spec.Secrets.SecretRef == nil }

// StoreName returns the name of the cluster's Secret: the one in spec.secrets.secretRef, or else
// <cluster>-secrets.
func StoreName(c *v1.Cluster) string {
	if !Managed(c) {
		return c.Spec.Secrets.SecretRef.Name
	}
	return c.Name + "-secrets"
}

// Store is a cluster's secrets store as it was read. It has the secrets and their Secret, whose
// resourceVersion lets Save detect a conflict.
type Store struct {
	Secrets clustersecrets.Secrets
	secret  *corev1.Secret
}

// Name returns the name of the store's Secret.
func (st *Store) Name() string { return st.secret.Name }

// LoadStore reads the cluster's store through r. r must not use a cache, so pass a manager's API
// reader, for example. Errors other than ErrStoreNotFound and ErrStoreInvalid come from the API
// server.
func LoadStore(ctx context.Context, r client.Reader, c *v1.Cluster) (*Store, error) {
	key := client.ObjectKey{Namespace: c.Namespace, Name: StoreName(c)}
	var sec corev1.Secret
	switch err := r.Get(ctx, key, &sec); {
	case apierrors.IsNotFound(err):
		return nil, fmt.Errorf("Secret %s/%s: %w", key.Namespace, key.Name, ErrStoreNotFound)
	case err != nil:
		return nil, fmt.Errorf("read the secrets store %s/%s: %w", key.Namespace, key.Name, err)
	}
	// Neither read nor overwrite a Secret that has a managed store's name but was created by
	// someone else.
	if Managed(c) && (sec.Type != StoreType || sec.Labels[v1.LabelCluster] != c.Name) {
		return nil, fmt.Errorf("the Secret %s/%s is not of the type %s with the label %s=%s: it was not created for the Cluster %s: %w",
			key.Namespace, key.Name, StoreType, v1.LabelCluster, c.Name, c.Name, ErrStoreInvalid)
	}
	data, ok := sec.Data[StoreKey]
	if !ok {
		return nil, fmt.Errorf("the Secret %s/%s holds no key %s: %w", key.Namespace, key.Name, StoreKey, ErrStoreInvalid)
	}
	s, err := clustersecrets.ReadJSON(data)
	if err == nil {
		err = s.CheckCluster(c.Name)
	}
	if err != nil {
		return nil, fmt.Errorf("the Secret %s/%s: %w: %w", key.Namespace, key.Name, ErrStoreInvalid, err)
	}
	return &Store{Secrets: s, secret: &sec}, nil
}

// CreateStore creates the cluster's managed store with the secrets s, at store version 1. The
// Secret has no owner, so deleting the Cluster keeps the CA that its installed nodes trust. If the
// Secret exists, CreateStore fails with ErrStoreConflict.
func CreateStore(ctx context.Context, c client.Client, cl *v1.Cluster, s clustersecrets.Secrets) (*Store, error) {
	if err := s.CheckCluster(cl.Name); err != nil {
		return nil, err
	}
	s.StoreVersion = 1
	return createStore(ctx, c, cl, s)
}

// ImportStore creates the cluster's Secret (see StoreName) from s, the secrets file that chalkctl
// cluster import reads. It keeps the store version of s. The Secret has the type StoreType and the
// cluster label. If the Secret exists, ImportStore fails with ErrStoreConflict.
func ImportStore(ctx context.Context, c client.Client, cl *v1.Cluster, s clustersecrets.Secrets) (*Store, error) {
	if err := s.CheckCluster(cl.Name); err != nil {
		return nil, err
	}
	return createStore(ctx, c, cl, s)
}

// ImportSecret returns the Secret that ImportStore would create. chalkctl cluster import --out
// writes it to a file.
func ImportSecret(cl *v1.Cluster, s clustersecrets.Secrets) (*corev1.Secret, error) {
	if err := s.CheckCluster(cl.Name); err != nil {
		return nil, err
	}
	return storeSecret(cl, s)
}

// storeSecret returns the Secret of the cluster's store with s unchanged.
func storeSecret(cl *v1.Cluster, s clustersecrets.Secrets) (*corev1.Secret, error) {
	data, err := s.Encode()
	if err != nil {
		return nil, err
	}
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: StoreName(cl), Namespace: cl.Namespace, Labels: map[string]string{v1.LabelCluster: cl.Name}},
		Type:       StoreType,
		Data:       map[string][]byte{StoreKey: data},
	}, nil
}

// createStore creates the Secret of the cluster's store with s unchanged.
func createStore(ctx context.Context, c client.Client, cl *v1.Cluster, s clustersecrets.Secrets) (*Store, error) {
	sec, err := storeSecret(cl, s)
	if err != nil {
		return nil, err
	}
	switch err := c.Create(ctx, sec); {
	case apierrors.IsAlreadyExists(err):
		return nil, fmt.Errorf("create the secrets store %s/%s: %w", sec.Namespace, sec.Name, ErrStoreConflict)
	case err != nil:
		return nil, fmt.Errorf("create the secrets store %s/%s: %w", sec.Namespace, sec.Name, err)
	}
	return &Store{Secrets: s, secret: sec}, nil
}

// Save replaces the store's secrets with next, at the next store version. Other keys of the Secret
// are kept. If the Secret changed since it was read, the error wraps ErrStoreConflict and st does
// not change.
func (st *Store) Save(ctx context.Context, c client.Client, next clustersecrets.Secrets) error {
	next.StoreVersion = st.Secrets.StoreVersion + 1
	data, err := next.Encode()
	if err != nil {
		return err
	}
	sec := st.secret.DeepCopy()
	sec.Data[StoreKey] = data
	switch err := c.Update(ctx, sec); {
	case apierrors.IsConflict(err):
		return fmt.Errorf("save the secrets store %s/%s: %w", sec.Namespace, sec.Name, ErrStoreConflict)
	case err != nil:
		return fmt.Errorf("save the secrets store %s/%s: %w", sec.Namespace, sec.Name, err)
	}
	st.Secrets, st.secret = next, sec
	return nil
}

// Unchanged reads the cluster's store again through r. If its store version changed since st was
// read, for example through a sync or a rotation, it fails with ErrStoreConflict. Material taken
// from st would then be out of date.
func (st *Store) Unchanged(ctx context.Context, r client.Reader, c *v1.Cluster) error {
	now, err := LoadStore(ctx, r, c)
	if err != nil {
		return err
	}
	if now.Secrets.StoreVersion != st.Secrets.StoreVersion {
		return fmt.Errorf("the secrets store %s moved on from store version %d to %d: %w", st.Name(), st.Secrets.StoreVersion, now.Secrets.StoreVersion, ErrStoreConflict)
	}
	return nil
}
