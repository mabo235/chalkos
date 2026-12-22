package orchestration

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"
)

func TestLoad(t *testing.T) {
	orch, hooks := descriptorJSON(t), tableOf(t, acmeHandlers())
	b, err := Load(orch, hooks)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(append(append([]byte{}, orch...), hooks...))
	if b.Digest != "sha256:"+hex.EncodeToString(sum[:]) {
		t.Errorf("digest %s", b.Digest)
	}
	if b.Descriptor.Flavor != "acmedb" || b.Hooks.Flavor != "acmedb" {
		t.Errorf("bundle %+v", b)
	}

	b, err = Load(nil, hooks)
	if err != nil || b.Descriptor != nil || b.Hooks == nil {
		t.Errorf("hooks alone: %+v %v", b, err)
	}
	if b, err := Load(nil, nil); b != nil || err != nil {
		t.Errorf("neither: %+v %v", b, err)
	}
	if _, err := Load(orch, nil); err == nil || !strings.Contains(err.Error(), "orchestration.json comes without hooks.json") {
		t.Errorf("descriptor alone: %v", err)
	}
	if Digest(nil, nil) != "" {
		t.Error("an empty bundle has a digest")
	}
}

// TestPolicyDigest ignores the hooks' programs and the hashes of store paths, and nothing else.
func TestPolicyDigest(t *testing.T) {
	const x86, arm64 = "/nix/store/0123456789abcdfghijklmnpqrsvwxyz-", "/nix/store/zyxwvsrqpnmlkjihgfdcba9876543210-"
	table := func(program, bind, role string) []byte {
		return []byte(strings.NewReplacer(
			"/nix/store/aaaa-acmedb-hooks/bin/acmedb-hooks", program,
			`"role":"operator"`, `"role":"`+role+`","sandbox":{"BindReadOnlyPaths":["`+bind+`"]}`,
		).Replace(string(tableOf(t, acmeHandlers()))))
	}
	load := func(hooks []byte) *Bundle {
		t.Helper()
		b, err := Load(descriptorJSON(t), hooks)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	b := load(table(x86+"hooks/bin/hooks", x86+"frr", "operator"))
	same := load(table(arm64+"hooks/bin/other", arm64+"frr", "operator"))
	if b.PolicyDigest == "" || b.PolicyDigest != same.PolicyDigest || b.Digest == same.Digest {
		t.Errorf("digests %s and %s, policy digests %s and %s", b.Digest, same.Digest, b.PolicyDigest, same.PolicyDigest)
	}
	for name, other := range map[string][]byte{
		"role":    table(x86+"hooks/bin/hooks", x86+"frr", "reader"),
		"sandbox": table(x86+"hooks/bin/hooks", x86+"bird", "operator"),
	} {
		if load(other).PolicyDigest == b.PolicyDigest {
			t.Errorf("another %s has the same policy digest", name)
		}
	}
	for name, h := range b.Hooks.Hooks {
		if h.Program == nil {
			t.Errorf("computing the digest removed the program of %s", name)
		}
	}
}
