// Package constants has the values that chalkos's Go code shares with its Nix library. They come
// from constants.json, which lib/kinds/api.nix reads too. They are the API groups of chalkos's
// kinds and their version, the groups reserved for the project's flavors, networkd's kinds, the
// patterns of names, the normalisers of uniqueness declarations, and the format of a change rule's
// reason.
package constants

import (
	_ "embed"
	"regexp"
	"strings"

	"github.com/chalkos-dev/chalkos/pkg/jsonfile"
)

//go:embed constants.json
var data []byte

type file struct {
	Version       string            `json:"version"`
	Groups        map[string]string `json:"groups"`
	NetworkdKinds []string          `json:"networkdKinds"`
	DocumentName  string            `json:"documentName"`
	PlainName     string            `json:"plainName"`
	Normalisers   []string          `json:"normalisers"`
	Reason        string            `json:"reason"`
	ReasonForm    string            `json:"reasonForm"`
}

var shared = parse(data)

func parse(data []byte) file {
	var f file
	if err := jsonfile.DecodeStrict(data, &f); err != nil {
		panic("constants.json: " + err.Error())
	}
	return f
}

var (
	// Version is the version of chalkos's API groups.
	Version = shared.Version
	// Groups are chalkos's API groups by a short name, such as core for chalkos.dev.
	Groups = shared.Groups
	// NetworkdKinds are networkd's kinds. Their schemas come from the image's systemd.
	NetworkdKinds = shared.NetworkdKinds
	// DocumentName is the pattern for a document's metadata.name. Every kind's schema enforces it.
	DocumentName = anchored(shared.DocumentName)
	// PlainName is the pattern for the name of an output or a validator: lower-case letters, digits
	// and dashes. These names are used for files and directories on the node and in commands.
	PlainName = anchored(shared.PlainName)
	// Normalisers are the names of the normalisers that a uniqueness declaration can apply to its
	// values before comparing them. pkg/config implements them.
	Normalisers = shared.Normalisers
	// Reason is the pattern for a change rule's reason, NAME or domain/NAME. The domain has the
	// form of DocumentName. The second group is the domain and the last group is NAME.
	Reason = anchored(shared.Reason)
	// ReasonForm explains the expected format, for the error about an invalid reason.
	ReasonForm = shared.ReasonForm
)

// ContainerPlatform is the platform of images that run as OCI containers on the kernel of their
// host.
const ContainerPlatform = "container"

// APIVersion returns the apiVersion for one of the groups in Groups, such as chalkos.dev/v1alpha1
// for core. It panics if Groups does not have the name.
func APIVersion(group string) string {
	g, ok := Groups[group]
	if !ok {
		panic("constants.json names no group " + group)
	}
	return g + "/" + Version
}

// CoreGroup reports whether group is reserved for chalkos's own kinds, so that an image's
// extensions may not declare kinds in it. This is true for the groups in Groups and their
// subdomains. The exception is chalkos.dev, whose other subdomains are open to extensions.
func CoreGroup(group string) bool {
	for _, g := range Groups {
		if group == g || g != Groups["core"] && strings.HasSuffix(group, "."+g) {
			return true
		}
	}
	return false
}

// anchored compiles pattern so that it must match the whole string, like Nix's builtins.match.
func anchored(pattern string) *regexp.Regexp {
	return regexp.MustCompile(`^(?:` + pattern + `)$`)
}
