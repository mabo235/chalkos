package chalkbuild

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	v1 "github.com/google/go-containerregistry/pkg/v1"

	"github.com/chalkos-dev/chalkos/pkg/cli/clitest"
	"github.com/chalkos-dev/chalkos/pkg/image/imagetest"
	"github.com/chalkos-dev/chalkos/pkg/ociimage"
	"github.com/chalkos-dev/chalkos/pkg/ociimage/ocitest"
)

func TestMain(m *testing.M) {
	ocitest.RunStream()
	os.Exit(m.Run())
}

// run runs chalkbuild with the arguments and returns its exit status and output.
func run(args ...string) (status int, stdout, stderr string) {
	root := NewCommand()
	var out, errOut bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&errOut)
	root.SetArgs(args)
	status = Execute(context.Background(), root)
	return status, out.String(), errOut.String()
}

// Every command has the descriptions that its help and the reference pages need.
func TestCommandsDescribed(t *testing.T) {
	clitest.CheckDescribed(t, NewCommand())
}

// TestSign signs a copy of an image directory and checks that each signed disk image is printed.
// The parent of the output directory need not exist.
func TestSign(t *testing.T) {
	dir := t.TempDir()
	key, cert, _ := imagetest.Signer(t, dir, "db")
	in := filepath.Join(dir, "in")
	imagetest.Write(t, in, imagetest.Image{Name: "node-metal", Platform: "metal", Seed: "1"})
	out := filepath.Join(dir, "signed", "node-metal")
	status, stdout, stderr := run("sign", "--key", key, "--cert", cert, in, out)
	if status != 0 || stdout != "signed "+filepath.Join(out, "chalkos.raw")+"\n" {
		t.Errorf("sign = %d, stdout %q, stderr %q", status, stdout, stderr)
	}
}

// TestSignNeedsCert checks that sign without --cert is a usage error.
func TestSignNeedsCert(t *testing.T) {
	if status, _, stderr := run("sign", "--key", "db.key", "in", "out"); status != 2 || !strings.Contains(stderr, `required flag(s) "cert" not set`) {
		t.Errorf("sign without --cert = %d, %q", status, stderr)
	}
}

// TestOCISignAndPush writes the layout of an image directory, signs it into a new layout and pushes
// that. push prints the reference of the pushed manifest by digest.
func TestOCISignAndPush(t *testing.T) {
	dir := t.TempDir()
	key, cert, _ := imagetest.Signer(t, dir, "db")
	in := filepath.Join(dir, "in")
	img := imagetest.Image{Name: "node-metal", Platform: "metal", Seed: "1"}
	imagetest.WriteDir(t, in, img)
	layout := filepath.Join(dir, "oci", "node-metal")
	if status, stdout, stderr := run("oci", in, layout); status != 0 || !strings.HasPrefix(stdout, "wrote "+layout+", manifest sha256:") {
		t.Fatalf("oci = %d, stdout %q, stderr %q", status, stdout, stderr)
	}
	signed := filepath.Join(dir, "signed", "node-metal")
	if status, stdout, stderr := run("sign", "--key", key, "--cert", cert, layout, signed); status != 0 || !strings.HasPrefix(stdout, "signed "+signed+", manifest sha256:") {
		t.Fatalf("sign = %d, stdout %q, stderr %q", status, stdout, stderr)
	}
	signedImg := ocitest.ReadLayout(t, signed).Root
	// The manifest carries metadata.json's annotations, and signing keeps them.
	want := map[string]string{"org.opencontainers.image.revision": "abc123", "org.opencontainers.image.version": "v1"}
	for name, dir := range map[string]string{"oci": layout, "sign": signed} {
		img := ocitest.ReadLayout(t, dir).Root
		m, err := img.Manifest()
		if err != nil {
			t.Fatal(err)
		}
		if !maps.Equal(m.Annotations, want) {
			t.Errorf("the annotations of %s's manifest = %v, want %v", name, m.Annotations, want)
		}
	}
	d, _ := signedImg.Digest()
	host := ocitest.Registry(t)
	if status, stdout, stderr := run("push", signed, host+"/chalkos/node-metal:v1"); status != 0 || stdout != host+"/chalkos/node-metal@"+d.String()+"\n" {
		t.Errorf("push = %d, stdout %q, stderr %q", status, stdout, stderr)
	}
}

// Pulling a container image whose contract is missing from the registry prints a hint on how to
// push it.
func TestPullHintsAtTheContract(t *testing.T) {
	ms := ocitest.ContainerImage(t, strings.Repeat("cd", 32))
	ref := ocitest.Registry(t) + "/x/lab-container:v1"
	ocitest.PushImages(t, ref, ms.Root)
	var stderr bytes.Buffer
	root := NewCommand()
	root.SetArgs([]string{"pull", ref, filepath.Join(t.TempDir(), "lab-container")})
	root.SetOut(io.Discard)
	root.SetErr(&stderr)
	if status := Execute(context.Background(), root); status != 1 || !strings.Contains(stderr.String(), "no chalkos referrer") ||
		!strings.HasSuffix(stderr.String(), "chalkbuild: push the container image's OCI layout with chalkbuild push, which pushes its contract with it\n") {
		t.Errorf("pull = %d, stderr %q", status, stderr.String())
	}
}

// For a container build, chalkbuild oci writes the layout and prints the digests of the runnable
// image and the contract. Without --stream it says what is missing and how to pass it.
func TestOCIOfAContainerBuild(t *testing.T) {
	b := ocitest.ContainerBuild(t, strings.Repeat("ab", 32))
	out := filepath.Join(t.TempDir(), "oci")
	status, stdout, stderr := run("oci", "--stream", ocitest.Stream(b), b.Dir, out)
	if status != 0 || !strings.HasPrefix(stdout, "wrote "+out+", manifest sha256:") || !strings.Contains(stdout, ", referrer sha256:") {
		t.Fatalf("oci = %d, stdout %q, stderr %q", status, stdout, stderr)
	}
	ms := ocitest.ReadLayout(t, out)
	descs, err := ms.Descriptors()
	if err != nil {
		t.Fatal(err)
	}
	if want := "wrote " + out + ", manifest " + descs[0].Digest.String() + ", referrer " + descs[1].Digest.String() + "\n"; stdout != want {
		t.Errorf("oci printed %q, want %q", stdout, want)
	}
	status, _, stderr = run("oci", b.Dir, filepath.Join(t.TempDir(), "oci"))
	if status != 1 || !strings.Contains(stderr, "the container format's build needs its stream") ||
		!strings.HasSuffix(stderr, "chalkbuild: pass the build's stream, the file stream of its output, with --stream\n") {
		t.Errorf("oci without --stream = %d, %q", status, stderr)
	}
}

// containerLayout writes the layout of a container build with chalkbuild oci and returns its path.
func containerLayout(t *testing.T) string {
	t.Helper()
	b := ocitest.ContainerBuild(t, strings.Repeat("ab", 32))
	out := filepath.Join(t.TempDir(), "oci")
	if status, _, stderr := run("oci", "--stream", ocitest.Stream(b), b.Dir, out); status != 0 {
		t.Fatal(stderr)
	}
	return out
}

// Pushing a container layout prints the runnable image's reference and reports the contract on
// stderr, with and without the referrers API. Read then finds the contract by the tag. A pushed and
// pulled image keeps its digests: a pulled layout has the same manifests, and a pulled directory
// the same contract layer.
func TestPushContainerLayout(t *testing.T) {
	layout := containerLayout(t)
	built := ocitest.ReadLayout(t, layout)
	want, err := built.Descriptors()
	if err != nil {
		t.Fatal(err)
	}
	for kind, host := range ocitest.Registries(t) {
		t.Run(kind, func(t *testing.T) {
			ref := host + "/x/lab-container:v1"
			status, stdout, stderr := run("push", layout, ref)
			if status != 0 || stdout != host+"/x/lab-container@"+want[0].Digest.String()+"\n" ||
				stderr != "attached "+want[1].Digest.String()+" (lab-container on container, root hash abababababab)\n" {
				t.Fatalf("push = %d, stdout %q, stderr %q", status, stdout, stderr)
			}
			a, err := ociimage.Read(context.Background(), ref, nil)
			if err != nil || a.Reference+"\n" != stdout || a.Format != ociimage.ContainerFormat ||
				a.ContractReference != host+"/x/lab-container@"+want[1].Digest.String() {
				t.Errorf("Read = %+v, %v", a, err)
			}
			pulled := filepath.Join(t.TempDir(), "pulled")
			if status, _, stderr := run("pull", "--layout", ref, pulled); status != 0 {
				t.Fatalf("pull --layout: %s", stderr)
			}
			got, err := ocitest.ReadLayout(t, pulled).Descriptors()
			if err != nil || !slices.EqualFunc(got, want, func(a, b v1.Descriptor) bool { return a.Digest == b.Digest }) {
				t.Errorf("the pulled layout names %v, %v; want %v", got, err, want)
			}
			dir := filepath.Join(t.TempDir(), "dir")
			if status, _, stderr := run("pull", ref, dir); status != 0 {
				t.Fatalf("pull: %s", stderr)
			}
			c, err := ociimage.ReadContractDir(dir)
			if err != nil {
				t.Fatal(err)
			}
			if data, err := c.Tar(); err != nil || ociimage.BytesBlob(ociimage.ContractType, data).Digest != built.ContractDigest {
				t.Errorf("the pulled directory's contract is not the contract the image pins: %v", err)
			}
		})
	}
}

// sign refuses the layout and the image directory of a container image, and names the format.
func TestSignRefusesAContainerImage(t *testing.T) {
	dir := t.TempDir()
	key, cert, _ := imagetest.Signer(t, dir, "db")
	layout := containerLayout(t)
	for _, in := range []string{layout, ocitest.ContainerBuild(t, strings.Repeat("cd", 32)).Dir} {
		status, _, stderr := run("sign", "--key", key, "--cert", cert, in, filepath.Join(t.TempDir(), "signed"))
		if status != 1 || !strings.Contains(stderr, in+" holds an image of the container format: an image of that format has no UKI or boot loader that Secure Boot checks") ||
			!strings.HasSuffix(stderr, "chalkbuild: push its layout unsigned: chalkbuild sign signs images that boot under Secure Boot, such as node images\n") {
			t.Errorf("sign %s = %d, %q", in, status, stderr)
		}
	}
}

// inspect reports a layout as JSON for scripts and as text.
func TestInspect(t *testing.T) {
	disk := filepath.Join(t.TempDir(), "oci")
	ocitest.Layout(t, builtImage(t), disk)
	for name, layout := range map[string]string{"disk": disk, "container": containerLayout(t)} {
		t.Run(name, func(t *testing.T) {
			ms := ocitest.ReadLayout(t, layout)
			descs, err := ms.Descriptors()
			if err != nil {
				t.Fatal(err)
			}
			status, stdout, stderr := run("inspect", "--json", layout)
			if status != 0 {
				t.Fatalf("inspect --json = %d, %q", status, stderr)
			}
			var got struct {
				ImageID         string           `json:"imageId"`
				Name            string           `json:"name"`
				Platform        string           `json:"platform"`
				Architecture    string           `json:"architecture"`
				RootHash        string           `json:"rootHash"`
				ContractDigest  string           `json:"contractDigest"`
				MetadataVersion *int             `json:"metadataVersion"`
				Provenance      provenanceReport `json:"provenance"`
				Capable         *bool            `json:"secureBootCapable"`
				Verification    string           `json:"signatureVerification"`
				Trust           string           `json:"machineTrust"`
				Format          string           `json:"format"`
				Manifest        string           `json:"manifest"`
				SecureBoot      bool             `json:"secureBoot"`
				Referrers       []struct {
					Digest       string `json:"digest"`
					ArtifactType string `json:"artifactType"`
				} `json:"referrers"`
			}
			if err := json.Unmarshal([]byte(stdout), &got); err != nil {
				t.Fatal(err)
			}
			h := ms.Header
			evidence := "unknown"
			if name == "container" {
				evidence = "notApplicable"
			}
			if got.ImageID != h.ImageID || got.Name != ms.Metadata.Name || got.Platform != h.Platform || got.Architecture != h.Architecture ||
				got.RootHash != h.RootHash || got.ContractDigest != ms.ContractDigest.String() || got.MetadataVersion == nil || *got.MetadataVersion != ms.Metadata.SchemaVersion ||
				got.Provenance.Revision != h.Revision || got.Provenance.Tag != h.Tag || got.Capable == nil || *got.Capable != got.SecureBoot || got.Verification != evidence || got.Trust != evidence {
				t.Errorf("wrong identity or evidence: %s", stdout)
			}
			if got.Format != name || got.Manifest != descs[0].Digest.String() || got.SecureBoot != (name == "disk") ||
				len(got.Referrers) != len(descs)-1 || !strings.Contains(stdout, `"referrers":[`) {
				t.Errorf("inspect --json = %s", stdout)
			}
			for i, r := range got.Referrers {
				if r.Digest != descs[i+1].Digest.String() || r.ArtifactType != descs[i+1].ArtifactType {
					t.Errorf("referrer %d = %+v, want %+v", i, r, descs[i+1])
				}
			}
			status, stdout, _ = run("inspect", layout)
			for _, field := range []string{got.ImageID, got.Name, got.Platform, got.Architecture, got.RootHash, got.ContractDigest, "metadata v0", h.Revision, h.Tag} {
				if !strings.Contains(stdout, field) {
					t.Errorf("missing %q in %s", field, stdout)
				}
			}
			if strings.Contains(stdout, "boots under Secure Boot") {
				t.Errorf("overstated trust: %s", stdout)
			}
			if want := layout + ": an image of the " + name + " format, manifest " + descs[0].Digest.String(); status != 0 || !strings.HasPrefix(stdout, want) {
				t.Errorf("inspect = %d, %q, want %q", status, stdout, want)
			}
		})
	}
	if status, _, stderr := run("inspect", t.TempDir()); status != 1 || !strings.Contains(stderr, "index.json") {
		t.Errorf("inspect of no layout = %d, %q", status, stderr)
	}
}

// failingWriter fails every write.
type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errors.New("disk full") }

// inspect fails when it cannot write its report, as text or as JSON.
func TestInspectWriteError(t *testing.T) {
	layout := containerLayout(t)
	for _, asJSON := range []bool{false, true} {
		if err := inspect(context.Background(), failingWriter{}, layout, "", asJSON); err == nil || !strings.Contains(err.Error(), "disk full") {
			t.Errorf("inspect (json %v) to a failing writer = %v", asJSON, err)
		}
	}
}

func TestOCIContractFiles(t *testing.T) {
	dir := t.TempDir()
	in, out := filepath.Join(dir, "in"), filepath.Join(dir, "layout")
	imagetest.WriteDir(t, in, imagetest.Image{Name: "node-metal", Platform: "metal", Seed: "1"})
	for _, tc := range []struct {
		flags []string
		code  int
		want  string
	}{
		{[]string{"--contract-file", "hooks.json"}, 2, "name=path"},
		{[]string{"--contract-file", "hooks.json=a", "--contract-file", "hooks.json=b"}, 2, "twice"},
		{[]string{"--contract-file", "hooks.json=missing", "--contract-file", "secrets.json=other"}, 1, `chalkos.imageDirectory.contractFiles."hooks.json"`},
	} {
		args := append([]string{"oci"}, tc.flags...)
		status, _, stderr := run(append(args, in, out)...)
		if status != tc.code || !strings.Contains(stderr, tc.want) {
			t.Errorf("%v = %d, %q, want %d containing %q", args, status, stderr, tc.code, tc.want)
		}
		if _, err := os.Stat(out); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("output after refusal: %v", err)
		}
	}
}

func TestInspectSecureBoot(t *testing.T) {
	dir := t.TempDir()
	key, cert, _ := imagetest.Signer(t, dir, "db")
	_, other, _ := imagetest.Signer(t, dir, "other")
	disk, signed := filepath.Join(dir, "disk"), filepath.Join(dir, "signed")
	ocitest.Layout(t, builtImage(t), disk)
	if status, _, stderr := run("sign", "--key", key, "--cert", cert, disk, signed); status != 0 {
		t.Fatal(stderr)
	}
	for _, tc := range []struct {
		name, layout, cert, verification string
		status                           int
	}{
		{"unsigned", disk, "", "unknown", 0},
		{"signed unchecked", signed, "", "unknown", 0},
		{"signed checked", signed, cert, "verified", 0},
		{"unsigned checked", disk, cert, "failed", 1},
		{"other signer", signed, other, "failed", 1},
		{"missing certificate", signed, filepath.Join(dir, "missing"), "unknown", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := []string{"inspect", tc.layout}
			if tc.cert != "" {
				args = append(args, "--cert", tc.cert)
			}
			status, out, stderr := run(append(args, "--json")...)
			var r layoutReport
			if err := json.Unmarshal([]byte(out), &r); err != nil || status != tc.status || r.SignatureVerification != tc.verification || r.MachineTrust != "unknown" || !r.SecureBootCapable {
				t.Fatalf("inspect --json = %d, %s, %s (%v)", status, out, stderr, err)
			}
			status, out, stderr = run(args...)
			if status != tc.status || !strings.Contains(out, "signature verification "+tc.verification+", machine trust unknown") || !strings.Contains(out, r.Manifest) {
				t.Errorf("inspect = %d, %s, %s", status, out, stderr)
			}
		})
	}
	for _, args := range [][]string{{"inspect", "--cert=", disk}, {"inspect", "--cert", cert, containerLayout(t)}} {
		if code, _, _ := run(args...); code == 0 {
			t.Errorf("%v unexpectedly succeeded", args)
		}
	}
}
