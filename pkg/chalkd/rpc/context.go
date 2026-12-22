package rpc

import (
	"context"
	"crypto/x509"
)

// peerKey is the context key of a call's verified client certificate.
type peerKey struct{}

// WithPeer returns ctx with the call's verified client certificate.
func WithPeer(ctx context.Context, cert *x509.Certificate) context.Context {
	return context.WithValue(ctx, peerKey{}, cert)
}

// Peer returns the call's verified client certificate, or nil if there is none.
func Peer(ctx context.Context) *x509.Certificate {
	cert, _ := ctx.Value(peerKey{}).(*x509.Certificate)
	return cert
}

// fenceCheckKey is the context key of the check for the fencing token a call was admitted with.
type fenceCheckKey struct{}

// WithFenceCheck returns the context of a call that chalkd admitted by its fencing token. still
// must refuse the call once the node has accepted a newer token.
func WithFenceCheck(ctx context.Context, still func() error) context.Context {
	return context.WithValue(ctx, fenceCheckKey{}, still)
}

// FenceStill refuses a fenced call whose token is no longer the newest the node accepted. The
// reason is chalkos.dev/STALE_FENCE, or chalkos.dev/FENCE_REQUIRED for a call without a token.
//
// A newer token may arrive while the call waits for the lock that serialises the node's changes.
// The handler of a fenced procedure must therefore call FenceStill when it holds that lock and
// before it changes anything. Once it has begun to change the node, it finishes. Calls admitted
// without a token check, as on the console's socket or in maintenance mode, pass.
func FenceStill(ctx context.Context) error {
	if still, ok := ctx.Value(fenceCheckKey{}).(func() error); ok {
		return still()
	}
	return nil
}
