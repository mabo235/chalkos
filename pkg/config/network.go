package config

import (
	"fmt"
	"strings"

	"github.com/chalkos-dev/chalkos/pkg/identity"
)

// oneOrMany returns v as a list. In networkd's documents a section or value can be a single one or
// a list.
func oneOrMany(v any) []any {
	if list, ok := v.([]any); ok {
		return list
	}
	return []any{v}
}

// NetworkMap returns the parts of the node's network that Go code reads. For each Network document
// these are:
//
//   - the Address= values of [Network]. Only these count as static addresses, which keeps a node's
//     default addresses and certificate names stable.
//   - the MAC addresses in [Match], joined by spaces as networkd writes them.
func NetworkMap(docs []Document) map[string]any {
	networks := map[string]any{}
	for _, d := range docs {
		if d.APIVersion != NetworkdAPI || d.Kind != "Network" {
			continue
		}
		spec, _ := d.Object["spec"].(map[string]any)
		entry := map[string]any{"address": identity.NetworkAddresses(spec)}
		for _, m := range oneOrMany(spec["match"]) {
			if mm, ok := m.(map[string]any); ok && mm["macAddress"] != nil {
				entry["matchConfig"] = map[string]any{"MACAddress": joinValues(mm["macAddress"])}
			}
		}
		networks[d.Name] = entry
	}
	return map[string]any{"networks": networks}
}

// joinValues joins a list of strings with spaces and returns any other value unchanged.
func joinValues(v any) any {
	list, ok := v.([]any)
	if !ok {
		return v
	}
	parts := make([]string, 0, len(list))
	for _, item := range list {
		parts = append(parts, fmt.Sprint(item))
	}
	return strings.Join(parts, " ")
}

// StaticAddresses returns the addresses that Set.Identity counts as the node's static ones, in
// network name order and without prefix lengths. It needs only the documents, so a client can find
// a node before it has the schemas of the node's image.
func StaticAddresses(docs []Document) []string {
	return identity.Identity{Network: NetworkMap(docs)}.StaticAddresses()
}

// Hostname returns spec.hostname from the Host document. It needs only the documents. The result is
// empty if there is no Host or its hostname is null; the node's name is used then.
func Hostname(docs []Document) string {
	var hostname string
	for _, d := range docs {
		if d.APIVersion == CoreAPI && d.Kind == "Host" {
			host, _ := d.Object["spec"].(map[string]any)
			hostname, _ = host["hostname"].(string)
		}
	}
	return hostname
}
