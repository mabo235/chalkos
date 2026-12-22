package runsetup

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"

	"connectrpc.com/connect/v2"

	nodev1 "github.com/chalkos-dev/chalkos/pkg/api/node/v1"
	"github.com/chalkos-dev/chalkos/pkg/client"
	"github.com/chalkos-dev/chalkos/pkg/clustersecrets"
	"github.com/chalkos-dev/chalkos/pkg/sdk"
	"github.com/chalkos-dev/chalkos/pkg/sdk/flavor"
	"github.com/chalkos-dev/chalkos/pkg/strs"
)

// PushReport is the result of pushing a trust bundle to nodes.
type PushReport struct {
	// Asked is the number of nodes that the bundle was sent to.
	Asked int
	// Pushed are the nodes that accepted the bundle.
	Pushed []string
	// Unreachable are the nodes that did not answer. They get the lists with their next delivery.
	Unreachable []string
	// Failed are the nodes that answered but refused the bundle, with their errors.
	Failed map[string]error
	// Closed counts the connections the nodes closed, by peer and by the node that closed them.
	Closed map[string]map[string]int
}

// Add merges the report of another cluster into r.
func (r *PushReport) Add(o PushReport) {
	r.Asked += o.Asked
	r.Pushed = append(r.Pushed, o.Pushed...)
	r.Unreachable = append(r.Unreachable, o.Unreachable...)
	for name, err := range o.Failed {
		if r.Failed == nil {
			r.Failed = map[string]error{}
		}
		r.Failed[name] = err
	}
	for peer, on := range o.Closed {
		for node, n := range on {
			r.close(peer, node, n)
		}
	}
}

func (r *PushReport) close(peer, node string, n int) {
	if r.Closed == nil {
		r.Closed = map[string]map[string]int{}
	}
	if r.Closed[peer] == nil {
		r.Closed[peer] = map[string]int{}
	}
	r.Closed[peer][node] += n
}

// closedConn matches a connection that chalkd reports as closed, such as "cp2 (2 connections)".
var closedConn = regexp.MustCompile(`^(.*) \((\d+) connections?\)$`)

// PushTrust sends the trust bundle of the secrets to the named nodes in parallel, with UpdateTrust
// and under the fence in ctx. The secrets must belong to the cluster of nodes.
//
// The report lists the nodes that accepted the bundle, were unreachable or refused it, and the
// connections that the nodes closed. An unreachable node gets the lists with its next delivery.
// Check the report's Refused for the nodes that did not take them.
func PushTrust(ctx context.Context, nodes flavor.Nodes, secrets clustersecrets.Secrets, names []string) (PushReport, error) {
	if err := secrets.CheckCluster(nodes.Cluster().Name()); err != nil {
		return PushReport{}, err
	}
	trust, err := sdk.TrustBundleOf(secrets)
	if err != nil {
		return PushReport{}, err
	}
	r := PushReport{Asked: len(names)}
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, name := range names {
		wg.Go(func() {
			var resp *nodev1.UpdateTrustResponse
			err := nodes.Call(ctx, name, func(conn *client.Conn) (err error) {
				resp, err = conn.UpdateTrust(ctx, &nodev1.UpdateTrustRequest{Trust: trust})
				return err
			})
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				r.Pushed = append(r.Pushed, name)
				for _, c := range resp.GetClosed() {
					if m := closedConn.FindStringSubmatch(c); m != nil {
						n, _ := strconv.Atoi(m[2])
						r.close(m[1], name, n)
					}
				}
			case Unreachable(err):
				r.Unreachable = append(r.Unreachable, name)
			default:
				if r.Failed == nil {
					r.Failed = map[string]error{}
				}
				r.Failed[name] = err
			}
		})
	}
	wg.Wait()
	return r, nil
}

// Unreachable reports whether err means that the node did not answer.
func Unreachable(err error) bool {
	if client.NotSent(err) {
		return true
	}
	switch connect.CodeOf(err) {
	case connect.CodeUnavailable, connect.CodeDeadlineExceeded:
		return true
	}
	return false
}

// Refused returns an error for the nodes that answered but refused the trust bundle, or nil if
// there are none. Such a node may also refuse the bundle with its next delivery, so its lists may
// stay out of date. An unreachable node gets them then.
func (r PushReport) Refused() error {
	var errs []error
	for _, name := range slices.Sorted(maps.Keys(r.Failed)) {
		errs = append(errs, fmt.Errorf("the trust bundle was refused: %w", r.Failed[name]))
	}
	return errors.Join(errs...)
}

// Lines describes the report as text: how many nodes accepted the bundle and which did not answer,
// then one line for each peer whose connections were closed.
func (r PushReport) Lines() []string {
	line := fmt.Sprintf("pushed to %d of %s", len(r.Pushed), strs.Count(r.Asked, "node"))
	var missed []string
	for _, name := range slices.Sorted(slices.Values(r.Unreachable)) {
		missed = append(missed, name+": unreachable")
	}
	if len(missed) > 0 {
		line += fmt.Sprintf(" (%s; %s the lists with %s next delivery)", strings.Join(missed, ", "), pick(len(missed) == 1, "it gets", "they get"), pick(len(missed) == 1, "its", "their"))
	}
	lines := []string{line}
	for _, peer := range slices.Sorted(maps.Keys(r.Closed)) {
		total := 0
		for _, n := range r.Closed[peer] {
			total += n
		}
		lines = append(lines, fmt.Sprintf("chalkd closed %s authenticated as %s (on %s)", strs.Count(total, "connection"), peer, strings.Join(slices.Sorted(maps.Keys(r.Closed[peer])), ", ")))
	}
	return lines
}

// CatchUpTrust returns the trust bundle for nodes that report an older trust generation than
// Secrets, such as a node that missed the push of a revocation. It is nil without Secrets, as with
// a client file, which has no lists. It is also nil during a rotation, whose steps update the
// nodes' trust in their own order.
func (s *Setup) CatchUpTrust() *nodev1.TrustBundle {
	if s.Secrets == nil || s.Secrets.Rotating() {
		return nil
	}
	bundle, err := sdk.TrustBundleOf(*s.Secrets)
	if err != nil {
		return nil
	}
	return bundle
}
