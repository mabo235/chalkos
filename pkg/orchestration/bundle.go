package orchestration

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"regexp"

	"github.com/chalkos-dev/chalkos/pkg/hook"
)

// Bundle is the orchestration data of an image: its descriptor, which may be nil, and its hook
// table. Digest covers both, so it differs between images whose orchestration differs.
type Bundle struct {
	Descriptor *Descriptor
	Hooks      *hook.Table
	Digest     string
	// PolicyDigest is a digest of the bundle without what differs between the architectures of one
	// image version. It leaves out the hooks' programs and the hashes of Nix store paths. Two
	// bundles with the same PolicyDigest orchestrate a run in the same way.
	PolicyDigest string
}

// storeHash matches the hash in a Nix store path.
var storeHash = regexp.MustCompile(`/nix/store/[0-9a-z]{32}-`)

// policyDigest returns the PolicyDigest of a bundle with the descriptor and the hook table.
func policyDigest(orchestration []byte, hooks *hook.Table) (string, error) {
	t := *hooks
	t.Hooks = maps.Clone(hooks.Hooks)
	for name, h := range t.Hooks {
		h.Program = nil
		t.Hooks[name] = h
	}
	table, err := json.Marshal(t)
	if err != nil {
		return "", err
	}
	return Digest(orchestration, storeHash.ReplaceAll(table, []byte("/nix/store/"))), nil
}

// Load reads an image's orchestration.json and hooks.json. Either may be empty; if both are, the
// bundle is nil. A descriptor needs a hook table of the same flavor.
func Load(orchestration, hooks []byte) (*Bundle, error) {
	if len(orchestration) == 0 && len(hooks) == 0 {
		return nil, nil
	}
	b := &Bundle{Digest: Digest(orchestration, hooks)}
	if len(hooks) > 0 {
		t, err := hook.ParseTable(hooks)
		if err != nil {
			return nil, err
		}
		b.Hooks = t
		if b.PolicyDigest, err = policyDigest(orchestration, t); err != nil {
			return nil, err
		}
	}
	if len(orchestration) > 0 {
		d, err := Decode(orchestration)
		if err != nil {
			return nil, err
		}
		if b.Hooks == nil {
			return nil, fmt.Errorf("%s comes without %s", File, hook.TableFile)
		}
		if d.Flavor != b.Hooks.Flavor {
			return nil, fmt.Errorf("%s is of flavor %s, %s of %s", File, d.Flavor, hook.TableFile, b.Hooks.Flavor)
		}
		b.Descriptor = d
	}
	return b, nil
}

// Digest returns "sha256:" and the hex SHA-256 of orchestration.json followed by hooks.json. It is
// empty if both are.
func Digest(orchestration, hooks []byte) string {
	if len(orchestration) == 0 && len(hooks) == 0 {
		return ""
	}
	h := sha256.New()
	h.Write(orchestration)
	h.Write(hooks)
	return "sha256:" + hex.EncodeToString(h.Sum(nil))
}

// NodeHealth returns the descriptor's node health hooks, which chalkd runs in the health check of a
// boot. A nil bundle has none.
func (b *Bundle) NodeHealth() []Step {
	if b == nil || b.Descriptor == nil || b.Descriptor.Health == nil {
		return nil
	}
	return b.Descriptor.Health.Node
}
