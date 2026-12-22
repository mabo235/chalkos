package config

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strconv"
)

// Endpoint is the spec of a core Endpoint document: a named address with ports. Fields of other
// kinds refer to it with an endpointRef.
type Endpoint struct {
	// Host is the endpoint's DNS name, for use in URLs. It is empty if the endpoint only has
	// addresses. Connections always use the addresses.
	Host      string       `json:"host,omitempty"`
	Addresses []netip.Addr `json:"addresses"`
	Ports     []Port       `json:"ports,omitempty"`
}

// Port is a named port of an Endpoint.
type Port struct {
	Name string `json:"name"`
	Port uint16 `json:"port"`
}

// EndpointRef is the value of an endpointRef field: an Endpoint's name and optionally the name of
// one of its ports.
type EndpointRef struct {
	Name string `json:"name"`
	Port string `json:"port,omitempty"`
}

// Endpoint returns the Endpoint document in docs with the given name.
func (docs Documents) Endpoint(name string) (Endpoint, error) {
	for _, d := range docs.Of(CoreAPI, "Endpoint") {
		if d.Name != name {
			continue
		}
		var e Endpoint
		if err := d.DecodeSpec(&e); err != nil {
			return Endpoint{}, err
		}
		if len(e.Addresses) == 0 {
			return Endpoint{}, fmt.Errorf("Endpoint %s has no addresses", name)
		}
		return e, nil
	}
	return Endpoint{}, fmt.Errorf("Endpoint %q does not exist", name)
}

// Port returns the number of the port with the given name, and whether the endpoint has it.
func (e Endpoint) Port(name string) (uint16, bool) {
	for _, p := range e.Ports {
		if p.Name == name {
			return p.Port, true
		}
	}
	return 0, false
}

// URL returns the endpoint's https URL at the port in ref. It uses the host if there is one, else
// the first address.
func (e Endpoint) URL(ref EndpointRef) (string, error) {
	if ref.Port == "" {
		return "", fmt.Errorf("names no port of Endpoint %s", ref.Name)
	}
	port, ok := e.Port(ref.Port)
	if !ok {
		return "", fmt.Errorf("Endpoint %q has no port %q", ref.Name, ref.Port)
	}
	host := e.Host
	if host == "" {
		if len(e.Addresses) == 0 {
			return "", errors.New("the endpoint has no addresses")
		}
		host = e.Addresses[0].Unmap().String()
	}
	return "https://" + net.JoinHostPort(host, strconv.Itoa(int(port))), nil
}
