// Package client connects to chalkd. A node in maintenance mode is verified by its certificate's
// fingerprint, an installed node by the cluster CA. The client presents a client certificate if it
// has one.
package client

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"syscall"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"

	"github.com/chalkos-dev/chalkos/pkg/api/node/v1/nodev1connect"
	"github.com/chalkos-dev/chalkos/pkg/pki"
)

// Port is the port chalkd listens on.
const Port = "50000"

// Options say how to verify the node and how to authenticate to it.
type Options struct {
	// Verify checks the node's certificate. Conn.Fingerprint reports the presented certificate with
	// any Verifier.
	Verify Verifier
	// Certificate is presented to the node, unless it is nil. GetClientCertificate, when set,
	// replaces it.
	Certificate          *tls.Certificate
	GetClientCertificate func(*tls.CertificateRequestInfo) (*tls.Certificate, error)
	// Source says where the address came from, such as --address. It is part of the error when the
	// address cannot be reached.
	Source string
	// Untrusted, when set, replaces the error of a call whose TLS handshake failed because one side
	// does not trust the other. refused reports whether the node refused Certificate.
	Untrusted func(err error, refused bool) error
}

// Conn is a client of one node.
type Conn struct {
	nodev1connect.NodeServiceClient
	transport   *http.Transport
	mu          sync.Mutex
	fingerprint string
	// peer is the chain the node presented in a completed handshake, with its own certificate
	// first.
	peer []*x509.Certificate
	// conns are the open connections, for Close.
	conns map[*trackedConn]struct{}
	// closed is set by Close. A dial that completes later must then close its connection itself.
	closed bool
	// netDial connects to the node; tests replace it.
	netDial func(ctx context.Context, network, addr string) (net.Conn, error)
	// source says where the address came from.
	source string
	// rpc reaches the node's services.
	rpc *connect.Client
	// endpoint is the node's address, for the error of a call that timed out.
	endpoint string
	// callTimeout limits a unary call whose context has no deadline. 0 means no limit.
	callTimeout time.Duration
	// fence is set by SetFence and used for calls whose context has none. It is guarded by mu.
	fence *Fence
	// pinned is set by PinPeer. Later handshakes accept only this certificate. It is guarded by mu.
	pinned *x509.Certificate
}

// errClosed is the error of calls after Close.
var errClosed = errors.New("the client of the node is closed")

// Close ends every connection to the node and makes later calls fail. This includes a connection
// that a timed-out call left waiting for HTTP/2's ping, and one whose dial completes later.
func (c *Conn) Close() {
	c.mu.Lock()
	conns := c.conns
	c.conns, c.closed = nil, true
	c.mu.Unlock()
	// An in-process client has no transport.
	if c.transport != nil {
		c.transport.CloseIdleConnections()
	}
	for conn := range conns {
		conn.Close()
	}
}

// dial connects to the node and records the connection for Close.
func (c *Conn) dial(ctx context.Context, network, addr string) (net.Conn, error) {
	c.mu.Lock()
	closed := c.closed
	c.mu.Unlock()
	if closed {
		return nil, errClosed
	}
	conn, err := c.netDial(ctx, network, addr)
	if err != nil {
		if c.source != "" {
			err = fmt.Errorf("reach %s (from %s): %w", addr, c.source, err)
		}
		return nil, Unsent(err)
	}
	t := &trackedConn{Conn: conn, owner: c}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		conn.Close()
		return nil, errClosed
	}
	if c.conns == nil {
		c.conns = map[*trackedConn]struct{}{}
	}
	c.conns[t] = struct{}{}
	return t, nil
}

// trackedConn is a connection that removes itself from its Conn when it is closed.
type trackedConn struct {
	net.Conn
	owner *Conn
}

func (t *trackedConn) Close() error {
	t.owner.mu.Lock()
	delete(t.owner.conns, t)
	t.owner.mu.Unlock()
	return t.Conn.Close()
}

// Fingerprint returns the fingerprint of the certificate the node presented. It is empty before the
// first connection.
func (c *Conn) Fingerprint() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.fingerprint
}

// PeerCertificates returns the chain the node presented in a completed TLS handshake, with its own
// certificate first. After a failed handshake it is nil, even if the node presented a chain. A
// chain only says something about the node once it was verified and the node has proved that it has
// the certificate's key.
func (c *Conn) PeerCertificates() []*x509.Certificate {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.peer
}

// PinPeer makes every later TLS handshake of c accept only leaf as the node's certificate, in
// addition to the Verifier's checks. No request then reaches another node, even when a call opens a
// new connection. PinPeer ends the existing connections, which were not checked against leaf, so
// call it between calls. It returns an error for a client without TLS, such as one of a socket or
// an in-process handler.
func (c *Conn) PinPeer(leaf *x509.Certificate) error {
	if c.transport == nil || c.transport.TLSClientConfig == nil {
		return errors.New("the client of the node has no TLS connection to pin the node's certificate on")
	}
	c.mu.Lock()
	c.pinned = leaf
	conns := c.conns
	c.conns = nil
	c.mu.Unlock()
	c.transport.CloseIdleConnections()
	for conn := range conns {
		conn.Close()
	}
	return nil
}

// Dial prepares a client for the node at endpoint, which is host or host:port. The default port is
// chalkd's. The TLS handshake happens with the first call, before any request is sent.
func Dial(endpoint string, o Options) (*Conn, error) {
	if o.Verify == nil {
		return nil, errors.New("no way to verify the node is given")
	}
	if err := o.Verify.check(); err != nil {
		return nil, err
	}
	address := endpoint
	if _, _, err := net.SplitHostPort(endpoint); err != nil {
		endpoint = net.JoinHostPort(endpoint, Port)
	}
	// Check the host in the URL that requests will use, because an address such as user@:50000 has
	// no host there.
	u, err := url.Parse("https://" + endpoint)
	if err != nil {
		return nil, fmt.Errorf("the node's address %q is not valid: %w", address, err)
	}
	if u.Hostname() == "" {
		return nil, fmt.Errorf("the node's address %q names no host", address)
	}
	c := &Conn{netDial: (&net.Dialer{Timeout: 10 * time.Second}).DialContext, source: o.Source, endpoint: endpoint, callTimeout: CallTimeout}
	cfg := &tls.Config{
		MinVersion: tls.VersionTLS13,
		// VerifyConnection does the verification: by fingerprint, or by the CA for the node's name,
		// which may differ from its address.
		InsecureSkipVerify: true,
		VerifyConnection:   func(cs tls.ConnectionState) error { return c.verifyConnection(cs, o.Verify) },
	}
	if o.Certificate != nil {
		cfg.Certificates = []tls.Certificate{*o.Certificate}
	}
	cfg.GetClientCertificate = o.GetClientCertificate
	transport := &http.Transport{
		DialTLSContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			return c.dialTLS(ctx, network, addr, cfg)
		},
		TLSClientConfig:     cfg,
		TLSHandshakeTimeout: 10 * time.Second,
		ForceAttemptHTTP2:   true,
	}
	c.transport = transport
	var rt http.RoundTripper = transport
	if o.Untrusted != nil {
		rt = &untrusted{RoundTripper: transport, conn: c, endpoint: endpoint, tls: cfg, replace: o.Untrusted}
	}
	c.connect(&http.Client{Transport: rt}, "https://"+endpoint)
	return c, nil
}

// DialSocket prepares a client for chalkd's console socket at path. The socket serves the node API
// without TLS, and only to root. Calls dial the socket again after chalkd restarts.
func DialSocket(path string) *Conn {
	c := &Conn{}
	c.netDial = func(ctx context.Context, _, _ string) (net.Conn, error) {
		var d net.Dialer
		conn, err := d.DialContext(ctx, "unix", path)
		if err != nil {
			return nil, fmt.Errorf("reach chalkd at %s: %w", path, err)
		}
		return conn, nil
	}
	c.transport = &http.Transport{DialContext: c.dial}
	c.connect(&http.Client{Transport: c.transport}, "http://chalkd")
	return c
}

// connect sets up the clients of the node's services at baseURL. Responses have no size limit,
// because connect would refuse more than 4 MiB and a node's diagnostics can be larger. Every call
// sends the fence of its context (WithFence), or else that of the Conn (SetFence).
func (c *Conn) connect(hc *http.Client, baseURL string) {
	hc.Transport = brokenUnavailable{hc.Transport}
	c.rpc = connect.NewClient(connecthttp.NewTransport(hc, baseURL, connecthttp.WithReadMaxBytes(0)), c.bounded, c.fenced)
	c.NodeServiceClient = nodev1connect.NewNodeServiceClient(c.rpc)
}

// brokenUnavailable makes a call fail as unavailable when the node resets or closes its connection.
// connect codes a reset or a broken pipe as canceled, which fits a server whose client went away
// but is wrong on the client. Without this, a node that restarts or refuses a client's certificate
// after TLS 1.3's handshake would give canceled or unavailable depending on timing.
type brokenUnavailable struct{ http.RoundTripper }

func (b brokenUnavailable) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := b.RoundTripper.RoundTrip(req)
	if err != nil {
		return nil, unavailable(req.Context(), err)
	}
	resp.Body = brokenBody{resp.Body, req.Context()}
	return resp, nil
}

// brokenBody is a response body whose reads fail as unavailable when the connection breaks.
type brokenBody struct {
	io.ReadCloser
	ctx context.Context
}

func (b brokenBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	return n, unavailable(b.ctx, err)
}

// unavailable gives err the code unavailable if it is a broken connection and the call's ctx has
// not ended.
func unavailable(ctx context.Context, err error) error {
	if ctx.Err() != nil || !(errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE)) {
		return err
	}
	return connect.NewError(connect.CodeUnavailable, err.Error()).WithCause(err)
}

// unsent is the error of a call that never left this client.
type unsent struct{ error }

func (u unsent) Unwrap() error { return u.error }

// Unsent marks err as the error of a call that never left this client, for example because no
// connection could be made. The node cannot have run such a call.
func Unsent(err error) error {
	if err == nil {
		return nil
	}
	return unsent{err}
}

// NotSent reports whether err was marked by Unsent, so the call never left this client.
func NotSent(err error) bool {
	_, ok := errors.AsType[unsent](err)
	return ok
}

// FromNode reports whether err is the node's own answer to a call. It is false for a failure to
// reach the node or to read its answer.
func FromNode(err error) bool {
	ce, ok := errors.AsType[*connect.Error](err)
	return ok && answered(ce)
}

// answered reports whether ce came from the node. connect marks every error of a call as remote,
// even one made on the client such as a failed dial. Those errors have a cause, and an error read
// from the node's answer has none.
func answered(ce *connect.Error) bool {
	return ce.IsRemote() && ce.Unwrap() == nil
}

// RPC returns the client for the node's other services, such as a flavor's. Pass it to connect's
// generated New…Client. It uses the same connections and checks.
func (c *Conn) RPC() *connect.Client { return c.rpc }

// dialTLS connects to the node and runs the TLS handshake with the transport's cfg. It keeps the
// node's chain for PeerCertificates only after the handshake has completed. VerifyConnection runs
// before the node proves that it has the certificate's key, so a chain that passed it may still be
// a replay.
//
// In TLS 1.3 the client's handshake completes before the node checks the client's certificate. A
// node that then refuses the client has still proved its own identity.
func (c *Conn) dialTLS(ctx context.Context, network, addr string, cfg *tls.Config) (net.Conn, error) {
	raw, err := c.dial(ctx, network, addr)
	if err != nil {
		return nil, err
	}
	cfg = cfg.Clone()
	if cfg.ServerName == "" {
		cfg.ServerName, _, _ = net.SplitHostPort(addr)
	}
	conn := tls.Client(raw, cfg)
	hctx, cancel := context.WithTimeout(ctx, c.transport.TLSHandshakeTimeout)
	defer cancel()
	err = conn.HandshakeContext(hctx)
	var peer []*x509.Certificate
	if err == nil {
		peer = conn.ConnectionState().PeerCertificates
	}
	c.mu.Lock()
	c.peer = peer
	c.mu.Unlock()
	if err != nil {
		raw.Close()
		return nil, err
	}
	return conn, nil
}

// verifyConnection records the fingerprint of the node's certificate and checks the certificate
// with v and against the one set by PinPeer.
func (c *Conn) verifyConnection(cs tls.ConnectionState, v Verifier) error {
	if len(cs.PeerCertificates) == 0 {
		return errors.New("the node presented no certificate")
	}
	fp := pki.Fingerprint(cs.PeerCertificates[0].Raw)
	c.mu.Lock()
	c.fingerprint = fp
	pinned := c.pinned
	c.mu.Unlock()
	if err := v.verify(cs.PeerCertificates, fp); err != nil {
		return err
	}
	if pinned != nil && !cs.PeerCertificates[0].Equal(pinned) {
		return fmt.Errorf("the node presents the certificate %s, not %s, which the client is pinned to", fp, pki.Fingerprint(pinned.Raw))
	}
	return nil
}

// untrusted replaces the error of a request whose TLS handshake failed because one side does not
// trust the other. It wraps the transport, so it covers unary and streaming calls.
type untrusted struct {
	http.RoundTripper
	conn     *Conn
	endpoint string
	tls      *tls.Config
	replace  func(error, bool) error
}

func (u *untrusted) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := u.RoundTripper.RoundTrip(req)
	if err == nil {
		return resp, nil
	}
	if bad, refused := distrusted(err); bad {
		return nil, u.replace(err, refused)
	}
	// In TLS 1.3 the client's handshake ends before the node checks the client's certificate, so
	// the request may only see a broken connection and not the node's alert. Read the alert on a
	// new connection.
	if req.Context().Err() != nil || !alertShaped(err) {
		return nil, err
	}
	if failed := readAlert(req.Context(), u.conn.netDial, u.endpoint, u.tls); failed != nil {
		_, refused := distrusted(failed)
		return nil, u.replace(failed, refused)
	}
	return nil, err
}

// alertShaped reports whether err may hide a TLS alert from the node. This can be an alert of any
// kind, a connection that the node closed or reset, or one that the client closed on reading the
// alert while the call was still writing. If the alert closes the connection before the first
// stream, http2 returns an unexported error that wraps nothing, so it is recognised by its text.
func alertShaped(err error) bool {
	if op, ok := errors.AsType[*net.OpError](err); ok && op.Op == "remote error" {
		return true
	}
	if strings.Contains(err.Error(), "http2: client conn could not be established") {
		return true
	}
	for _, closed := range []error{io.EOF, io.ErrUnexpectedEOF, syscall.ECONNRESET, syscall.EPIPE, net.ErrClosed} {
		if errors.Is(err, closed) {
			return true
		}
	}
	return false
}

// readAlert connects to addr with cfg and reads the node's first bytes without sending any. It
// returns the error if the node or the client distrusts the other. Otherwise it returns nil, even
// if the node cannot be reached.
func readAlert(ctx context.Context, dial func(context.Context, string, string) (net.Conn, error), addr string, cfg *tls.Config) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	raw, err := dial(ctx, "tcp", addr)
	if err != nil {
		return nil
	}
	defer raw.Close()
	cfg = cfg.Clone()
	cfg.NextProtos = []string{"h2"}
	conn := tls.Client(raw, cfg)
	if err = conn.HandshakeContext(ctx); err == nil {
		deadline, _ := ctx.Deadline()
		conn.SetReadDeadline(deadline)
		_, err = conn.Read(make([]byte, 1))
	}
	if err != nil {
		if bad, _ := distrusted(err); bad {
			return err
		}
	}
	return nil
}

// RefusesCertificate reports whether the node at addr, host or host:port, refused cert because it
// does not know the issuer. err is the error of a call to the node. If err may hide an alert,
// RefusesCertificate connects again without verifying the node. Only the alert "unknown certificate
// authority" counts. The alert "bad certificate" can have other reasons, such as an expired
// certificate.
func RefusesCertificate(ctx context.Context, err error, addr string, cert *tls.Certificate) bool {
	if cert == nil || err == nil {
		return false
	}
	if unknownAuthority(err) {
		return true
	}
	if ctx.Err() != nil || !alertShaped(err) {
		return false
	}
	if _, _, err := net.SplitHostPort(addr); err != nil {
		addr = net.JoinHostPort(addr, Port)
	}
	// Present cert even if the node asks for certificates of other CAs, because the call did so
	// too.
	cfg := &tls.Config{InsecureSkipVerify: true, MinVersion: tls.VersionTLS13,
		GetClientCertificate: func(*tls.CertificateRequestInfo) (*tls.Certificate, error) { return cert, nil }}
	return unknownAuthority(readAlert(ctx, (&net.Dialer{}).DialContext, addr, cfg))
}

// unknownAuthority reports whether err is the node's alert that it does not know the issuer of the
// client's certificate.
func unknownAuthority(err error) bool {
	return err != nil && strings.Contains(err.Error(), "remote error: tls: unknown certificate authority")
}

// distrusted reports whether a TLS handshake failed because one side does not trust the other, and
// whether it was the node that refused the client's certificate. A remote alert is a net.OpError of
// an unexported type, so it is recognised by its text.
func distrusted(err error) (bad, refused bool) {
	if err == nil {
		return false, false
	}
	if _, ok := errors.AsType[x509.UnknownAuthorityError](err); ok {
		return true, false
	}
	msg := err.Error()
	refused = strings.Contains(msg, "remote error: tls: unknown certificate authority") || strings.Contains(msg, "remote error: tls: bad certificate")
	return refused, refused
}
