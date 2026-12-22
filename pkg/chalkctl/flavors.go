package chalkctl

import (
	"github.com/chalkos-dev/chalkos/pkg/chalkctl/flavor"
)

// pluginOf returns the plugin of the flavor name, as given in a node's Info, if it implements T. It
// returns false for a plain image, an unknown flavor and a plugin that does not implement T.
func pluginOf[T any](plugins []flavor.Plugin, name string) (T, bool) {
	for _, p := range plugins {
		if p.Flavor().Name() == name {
			h, ok := p.(T)
			return h, ok
		}
	}
	var none T
	return none, false
}

// setFlavors sets the plugins chalkctl knows and their SDK flavors.
func (a *app) setFlavors(plugins []flavor.Plugin) {
	a.flavors, a.sdk = plugins, nil
	for _, p := range plugins {
		a.sdk = append(a.sdk, p.Flavor())
	}
}
