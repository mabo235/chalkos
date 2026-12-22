// Package identity has the node's identity, the result of translating its config. The node applies
// it at boot from identity.json in its config slot. It has nothing from a flavor, whose services
// read their own kinds. Of chalkos's packages it only imports the storage section, so every package
// on the node can use it.
package identity

import (
	"maps"
	"net/netip"
	"slices"
	"strings"

	"github.com/chalkos-dev/chalkos/pkg/storage"
)

// Identity is the node's identity, without secrets.
type Identity struct {
	Hostname string `json:"hostname"`
	// Platform is the platform of the node's image. The config is translated for it.
	Platform string         `json:"platform"`
	Network  map[string]any `json:"network"`
	// Storage says how the node partitions, encrypts and mounts its disks.
	Storage storage.Section `json:"storage"`
}

// StaticAddresses returns the addresses of the node's networkd networks without prefix lengths, in
// the order of the networks' names.
func (id Identity) StaticAddresses() []string {
	var addrs []string
	for _, a := range id.staticAddresses() {
		addr, _, _ := strings.Cut(a, "/")
		addrs = append(addrs, addr)
	}
	return addrs
}

// StaticPrefixes returns the addresses of the node's networkd networks with their prefix lengths,
// in the order of the networks' names. It leaves out an address that has no prefix length or cannot
// be parsed.
func (id Identity) StaticPrefixes() []netip.Prefix {
	var prefixes []netip.Prefix
	for _, a := range id.staticAddresses() {
		if p, err := netip.ParsePrefix(a); err == nil {
			prefixes = append(prefixes, p)
		}
	}
	return prefixes
}

// staticAddresses returns the Address= values of the node's networkd networks unchanged, in the
// order of the networks' names.
func (id Identity) staticAddresses() []string {
	networks, _ := id.Network["networks"].(map[string]any)
	var addrs []string
	for _, name := range slices.Sorted(maps.Keys(networks)) {
		network, _ := networks[name].(map[string]any)
		list, _ := network["address"].([]any)
		for _, a := range list {
			if s, ok := a.(string); ok {
				addrs = append(addrs, s)
			}
		}
	}
	return addrs
}

// NetworkAddresses returns the [Network] Address= values in the spec of a Network document, from
// all its sections in order. A section or a value can be a single one or a list. Only these
// addresses count as the node's static ones.
func NetworkAddresses(spec map[string]any) []any {
	addrs := []any{}
	for _, n := range oneOrMany(spec["network"]) {
		if m, ok := n.(map[string]any); ok && m["address"] != nil {
			addrs = append(addrs, oneOrMany(m["address"])...)
		}
	}
	return addrs
}

// oneOrMany returns v as a list.
func oneOrMany(v any) []any {
	if list, ok := v.([]any); ok {
		return list
	}
	return []any{v}
}
