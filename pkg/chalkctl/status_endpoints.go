package chalkctl

import (
	"context"
	"fmt"

	"github.com/chalkos-dev/chalkos/pkg/chalkctl/flavor"
	"github.com/chalkos-dev/chalkos/pkg/sdk/bringup"
)

// endpointCheck is the check of one port at one address of an Endpoint, as printed by status
// --endpoints.
type endpointCheck = bringup.EndpointCheck

// statusEndpoints checks every port of every address of the cluster's Endpoints. It makes a TCP
// connection and then a TLS handshake without verification, because it only tests whether the port
// is reachable. It dials the addresses and never an Endpoint's host, so it needs no DNS. It returns
// an error if any check fails.
func (a *app) statusEndpoints(ctx context.Context, f statusFlags) error {
	c, err := a.loadCluster(ctx, f.node.ClusterFlags)
	if err != nil {
		return err
	}
	if err := c.RequireNodes("status --endpoints"); err != nil {
		return err
	}
	endpoints, err := bringup.ClusterEndpoints(c.Cluster)
	if err != nil {
		return err
	}
	checks := bringup.CheckEndpoints(ctx, c.name, endpoints)
	if f.output.JSON() {
		out := struct {
			Endpoints []endpointCheck `json:"endpoints"`
		}{Endpoints: append([]endpointCheck{}, checks...)}
		if err := flavor.WriteJSON(a.stdout, out); err != nil {
			return err
		}
	} else {
		w := a.table()
		fmt.Fprintln(w, "CLUSTER\tENDPOINT\tADDRESS\tPORT\tTCP\tTLS")
		for _, e := range checks {
			fmt.Fprintf(w, "%s\t%s\t%s\t%s %d\t%s\t%s\n", e.Cluster, e.Endpoint, e.Address, e.PortName, e.Port, e.TCP, e.TLS)
		}
		if err := w.Flush(); err != nil {
			return err
		}
	}
	failed := 0
	for _, e := range checks {
		if !e.OK() {
			failed++
		}
	}
	if failed > 0 {
		return fmt.Errorf("%d of %d endpoint checks failed", failed, len(checks))
	}
	return nil
}
