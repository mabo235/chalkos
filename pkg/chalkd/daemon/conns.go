package daemon

import (
	"cmp"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"log"
	"maps"
	"net"
	"net/http"
	"slices"
	"sync"

	"github.com/chalkos-dev/chalkos/pkg/strs"
)

// conns tracks the API server's open connections with the certificates their peers presented. When a new trust
// refuses a peer, chalkd uses it to close the peer's streams and idle connections. The checks made
// on each request would not catch those.
type conns struct {
	mu sync.Mutex
	m  map[net.Conn][]*x509.Certificate
}

// state is the http.Server's ConnState callback. It records a connection when a request arrives,
// because the peer's certificate is only known after the TLS handshake. It forgets the connection
// when it is closed or hijacked.
func (c *conns) state(conn net.Conn, s http.ConnState) {
	c.mu.Lock()
	defer c.mu.Unlock()
	switch s {
	case http.StateActive:
		tc, ok := conn.(*tls.Conn)
		if !ok {
			return
		}
		if peers := tc.ConnectionState().PeerCertificates; len(peers) > 0 {
			if c.m == nil {
				c.m = map[net.Conn][]*x509.Certificate{}
			}
			c.m[conn] = peers
		}
	case http.StateClosed, http.StateHijacked:
		delete(c.m, conn)
	}
}

// closeRefused closes every tracked connection whose peer check refuses, and logs the reason for
// each peer. It returns the peers with their number of closed connections, such as "cp2 (2
// connections)".
func (c *conns) closeRefused(check func(presented []*x509.Certificate) error) []string {
	type refused struct {
		n   int
		err error
	}
	c.mu.Lock()
	var closing []net.Conn
	peers := map[string]*refused{}
	for conn, presented := range c.m {
		err := check(presented)
		if err == nil {
			continue
		}
		closing = append(closing, conn)
		name := presented[0].Subject.CommonName
		peers[name] = cmp.Or(peers[name], &refused{err: err})
		peers[name].n++
		delete(c.m, conn)
	}
	c.mu.Unlock()
	// Close takes the connection's locks. The connection's server goroutine may hold them while it
	// calls state, so c.mu must be free here.
	for _, conn := range closing {
		conn.Close()
	}
	var closed []string
	for _, name := range slices.Sorted(maps.Keys(peers)) {
		p := peers[name]
		log.Printf("closed %s authenticated as %s: %v", strs.Count(p.n, "connection"), name, p.err)
		closed = append(closed, fmt.Sprintf("%s (%s)", name, strs.Count(p.n, "connection")))
	}
	return closed
}
