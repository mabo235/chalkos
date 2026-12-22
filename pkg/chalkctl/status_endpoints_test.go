package chalkctl

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// closedPort returns a port of 127.0.0.1 that nothing listens on.
func closedPort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	return port
}

// status --endpoints checks TCP and TLS on every port of every address of the cluster's Endpoints,
// and fails if one check fails. It dials the addresses even if the Endpoint has a host.
func TestStatusEndpoints(t *testing.T) {
	srv := httptest.NewTLSServer(http.NotFoundHandler())
	t.Cleanup(srv.Close)
	open := srv.Listener.Addr().(*net.TCPAddr).Port
	closed := closedPort(t)
	for _, host := range []string{"", "host: api.lab.example.com, "} {
		ta := newTestApp(t)
		writeFile(t, filepath.Join(ta.dir, "cluster.yaml"), fmt.Sprintf(
			"apiVersion: chalkos.dev/v1alpha1\nkind: Endpoint\nmetadata: {name: api}\nspec: {%saddresses: [127.0.0.1], ports: [{name: apiserver, port: %d}, {name: chalkd, port: %d}]}\n",
			host, open, closed))
		err := ta.run(context.Background(), []string{"status", "--file", ta.fleetFile, "--cluster", "lab", "--endpoints"})
		if err == nil || err.Error() != "1 of 2 endpoint checks failed" {
			t.Errorf("err = %v", err)
		}
		// Compare the columns by field, because their widths depend on the port numbers.
		want := [][]string{
			{"CLUSTER", "ENDPOINT", "ADDRESS", "PORT", "TCP", "TLS"},
			{"lab", "api", "127.0.0.1", "apiserver", strconv.Itoa(open), "ok", "ok"},
			{"lab", "api", "127.0.0.1", "chalkd", strconv.Itoa(closed), "refused", "-"},
		}
		if got := fieldsOf(ta.stdout.String()); fmt.Sprint(got) != fmt.Sprint(want) {
			t.Errorf("stdout:\n%s", ta.stdout)
		}

		ta.stdout.Reset()
		if err := ta.run(context.Background(), []string{"status", "--file", ta.fleetFile, "--endpoints", "-o", "json"}); err == nil {
			t.Error("-o json of a failed check succeeded")
		}
		var out struct {
			Endpoints []endpointCheck `json:"endpoints"`
		}
		if err := json.Unmarshal(ta.stdout.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		wantJSON := []endpointCheck{
			{Cluster: "lab", Endpoint: "api", Address: "127.0.0.1", PortName: "apiserver", Port: uint16(open), TCP: "ok", TLS: "ok"},
			{Cluster: "lab", Endpoint: "api", Address: "127.0.0.1", PortName: "chalkd", Port: uint16(closed), TCP: "refused", TLS: "-"},
		}
		if fmt.Sprint(out.Endpoints) != fmt.Sprint(wantJSON) {
			t.Errorf("json = %+v", out.Endpoints)
		}
	}
}

// The check dials the Endpoint's address but sends its host in the TLS handshake.
func TestStatusEndpointsSendsTheHost(t *testing.T) {
	names := make(chan string, 1)
	srv := httptest.NewUnstartedServer(http.NotFoundHandler())
	srv.TLS = &tls.Config{GetConfigForClient: func(h *tls.ClientHelloInfo) (*tls.Config, error) {
		names <- h.ServerName
		return nil, nil
	}}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	port := srv.Listener.Addr().(*net.TCPAddr).Port
	ta := newTestApp(t)
	writeFile(t, filepath.Join(ta.dir, "cluster.yaml"), fmt.Sprintf(
		"apiVersion: chalkos.dev/v1alpha1\nkind: Endpoint\nmetadata: {name: api}\nspec: {host: api.lab.example.com, addresses: [127.0.0.1], ports: [{name: apiserver, port: %d}]}\n", port))
	if err := ta.run(context.Background(), []string{"status", "--file", ta.fleetFile, "--endpoints"}); err != nil {
		t.Fatal(err)
	}
	if got := <-names; got != "api.lab.example.com" {
		t.Errorf("server name %q, want api.lab.example.com", got)
	}
}

// A port without TLS is reachable over TCP, but the check still fails.
func TestStatusEndpointsWithoutTLS(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(srv.Close)
	port := srv.Listener.Addr().(*net.TCPAddr).Port
	ta := newTestApp(t)
	writeFile(t, filepath.Join(ta.dir, "cluster.yaml"), fmt.Sprintf(
		"apiVersion: chalkos.dev/v1alpha1\nkind: Endpoint\nmetadata: {name: web}\nspec: {addresses: [127.0.0.1], ports: [{name: http, port: %d}]}\n", port))
	if err := ta.run(context.Background(), []string{"status", "--file", ta.fleetFile, "--endpoints"}); err == nil {
		t.Error("a port without TLS passed")
	}
	if got := ta.stdout.String(); !strings.Contains(got, "http "+strconv.Itoa(port)) || !strings.Contains(got, "ok   failed: ") {
		t.Errorf("stdout:\n%s", got)
	}
	// --endpoints cannot be combined with a node.
	if err := ta.run(context.Background(), []string{"status", "n1", "--file", ta.fleetFile, "--endpoints"}); err == nil || !strings.Contains(err.Error(), "name no node") {
		t.Errorf("a node with --endpoints: %v", err)
	}
}

// fieldsOf splits each line of out into its fields.
func fieldsOf(out string) [][]string {
	var rows [][]string
	for _, line := range strings.Split(strings.TrimSuffix(out, "\n"), "\n") {
		rows = append(rows, strings.Fields(line))
	}
	return rows
}
