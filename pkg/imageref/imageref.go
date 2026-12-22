// Package imageref parses container image references in a config: a repository with its registry,
// and a tag, a digest, or a tag followed by a digest. A tag of the form vX.Y.Z, with an optional
// suffix, is the version of the software in the image.
package imageref

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/google/go-containerregistry/pkg/name"
)

// Reference has the parts of an image reference that Parse returns. The repository is not included.
type Reference struct {
	// Tag is the tag. It is empty if the reference only has a digest.
	Tag string
	// Digest is the digest, such as sha256:…. It is empty if the reference only has a tag.
	Digest string
}

// Parse parses a reference with its registry and a tag, a digest, or both
// (repository:tag@sha256:<digest>). An error contains s and wraps the reason.
func Parse(s string) (Reference, error) {
	// go-containerregistry would accept https: as a registry.
	if strings.Contains(s, "://") {
		return Reference{}, fmt.Errorf("%q is no image reference: %w", s, errors.New("a reference names no URL scheme"))
	}
	base, digest, hasDigest := strings.Cut(s, "@")
	var r Reference
	if hasDigest {
		if _, err := name.NewDigest(s, name.StrictValidation); err != nil {
			return Reference{}, fmt.Errorf("%q is no image reference: %w", s, err)
		}
		r.Digest = digest
		// NewDigest drops the tag, so parse it from the part before the digest.
		if t, err := name.NewTag(base, name.StrictValidation); err == nil {
			r.Tag = t.TagStr()
		} else if _, err := name.NewRepository(base, name.StrictValidation); err != nil {
			return Reference{}, fmt.Errorf("%q is no image reference: %w", s, err)
		}
		return r, nil
	}
	t, err := name.NewTag(s, name.StrictValidation)
	if err != nil {
		return Reference{}, fmt.Errorf("%q is no image reference with a registry and a tag or digest: %w", s, err)
	}
	return Reference{Tag: t.TagStr()}, nil
}

// Version is the version in a tag, v<major>.<minor>.<patch> with an optional suffix such as -rc.1.
type Version struct {
	Major, Minor, Patch int
	// Suffix is the text after the patch, including its leading dash. It may be empty.
	Suffix string
}

func (v Version) String() string {
	return fmt.Sprintf("v%d.%d.%d%s", v.Major, v.Minor, v.Patch, v.Suffix)
}

// MinorString returns the major and minor version, such as 1.37.
func (v Version) MinorString() string { return fmt.Sprintf("%d.%d", v.Major, v.Minor) }

var versionTag = regexp.MustCompile(`^v?(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(-[0-9A-Za-z][0-9A-Za-z.-]*)?$`)

// errNoVersion is the error for a reference whose tag is not a version.
var errNoVersion = errors.New("its tag is no version v<major>.<minor>.<patch>, optionally with a suffix such as -rc.1")

// ParseVersion parses a version with or without a leading v, such as 1.37.1 or v1.38.0-rc.1.
func ParseVersion(s string) (Version, error) {
	m := versionTag.FindStringSubmatch(s)
	if m == nil {
		return Version{}, fmt.Errorf("%q is no version <major>.<minor>.<patch>", s)
	}
	var v Version
	for i, p := range []*int{&v.Major, &v.Minor, &v.Patch} {
		n, err := strconv.Atoi(m[i+1])
		if err != nil {
			return Version{}, fmt.Errorf("%q is no version: %w", s, err)
		}
		*p = n
	}
	v.Suffix = m[4]
	return v, nil
}

// Version returns the version in the reference's tag, which must start with v.
func (r Reference) Version() (Version, error) {
	if !strings.HasPrefix(r.Tag, "v") {
		return Version{}, errNoVersion
	}
	v, err := ParseVersion(r.Tag)
	if err != nil {
		return Version{}, errNoVersion
	}
	return v, nil
}

// Pinned reports whether the reference has a digest. containerd then pulls by the digest.
func (r Reference) Pinned() bool { return r.Digest != "" }

// Release returns the version without the leading v, such as 1.37.1.
func (v Version) Release() string { return strings.TrimPrefix(v.String(), "v") }

// Minors returns how many minor versions v is newer than o. It is negative if v is older. Both must
// have the same major version.
func (v Version) Minors(o Version) int { return v.Minor - o.Minor }

// RegistryHost returns the registry for the host in an image reference, in the form that
// go-containerregistry uses: in lower case, and DockerHub for docker.io.
func RegistryHost(host string) (string, error) {
	r, err := name.NewRegistry(strings.ToLower(host), name.StrictValidation)
	if err != nil {
		return "", err
	}
	return r.RegistryStr(), nil
}

// DockerHub is the registry of Docker Hub in the form that RegistryHost returns.
const DockerHub = "index.docker.io"
