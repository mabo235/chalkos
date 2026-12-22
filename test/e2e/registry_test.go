package e2e

import (
	"bytes"
	"context"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/remote"
)

// authorized reports whether the request has the user e2e and the password.
func authorized(req *http.Request, password string) bool {
	user, pass, ok := req.BasicAuth()
	return ok && user == "e2e" && pass == password
}

// unauthorized refuses a request without the right credentials like a registry with Basic
// authentication does.
func unauthorized(w http.ResponseWriter) {
	w.Header().Set("WWW-Authenticate", `Basic realm="e2e"`)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusUnauthorized)
	io.WriteString(w, `{"errors": [{"code": "UNAUTHORIZED", "message": "authentication required"}]}`)
}

// registryGuest is the address at which a node reaches a registry on the host.
const registryGuest = "10.0.2.100:5000"

// imageRegistry is a registry on the host that keeps its blobs in a directory. Like a private
// registry, it only answers requests with the user e2e and the password.
type imageRegistry struct {
	host, password string
	blobs          registry.BlobPutHandler
	// served has the digests of the blobs that were pulled.
	served sync.Map
}

// startImageRegistry starts an imageRegistry with its blobs in dir, which it creates.
func startImageRegistry(t *testing.T, dir, password string) *imageRegistry {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	blobs := registry.NewDiskBlobHandler(dir)
	r := &imageRegistry{password: password, blobs: blobs.(registry.BlobPutHandler)}
	reg := registry.New(registry.WithBlobHandler(blobs), registry.Logger(log.New(io.Discard, "", 0)))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if !authorized(req, password) {
			unauthorized(w)
			return
		}
		if _, digest, ok := strings.Cut(req.URL.Path, "/blobs/"); ok && req.Method == http.MethodGet {
			r.served.Store(digest, true)
		}
		reg.ServeHTTP(w, req)
	}))
	t.Cleanup(srv.Close)
	r.host = strings.TrimPrefix(srv.URL, "http://")
	return r
}

// push puts img's manifest into the registry as repo:tag. It writes the blobs directly to the
// registry's directory, because the registry would keep an uploaded blob in memory.
func (r *imageRegistry) push(t *testing.T, img v1.Image, repo, tag string) {
	t.Helper()
	ctx := context.Background()
	layers, err := img.Layers()
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range layers {
		d, err := l.Digest()
		if err != nil {
			t.Fatal(err)
		}
		rc, err := l.Compressed()
		if err != nil {
			t.Fatal(err)
		}
		err = r.blobs.Put(ctx, repo, d, rc)
		rc.Close()
		if err != nil {
			t.Fatal(err)
		}
	}
	config, err := img.RawConfigFile()
	if err != nil {
		t.Fatal(err)
	}
	cd, err := img.ConfigName()
	if err != nil {
		t.Fatal(err)
	}
	if err := r.blobs.Put(ctx, repo, cd, io.NopCloser(bytes.NewReader(config))); err != nil {
		t.Fatal(err)
	}
	ref, err := name.NewTag(r.host + "/" + repo + ":" + tag)
	if err != nil {
		t.Fatal(err)
	}
	if err := remote.Put(ref, img, remote.WithAuth(&authn.Basic{Username: "e2e", Password: r.password})); err != nil {
		t.Fatal(err)
	}
}
