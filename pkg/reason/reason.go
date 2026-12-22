// Package reason identifies why a node refused a request by a pair of domain and name. chalkd
// attaches the pair to the error as a nodev1.ReasonDetail. A client matches on it with
// client.IsReason and must not match on the message.
//
// The domain chalkos.dev is for the node's own reasons. A flavor uses its API group, and change
// rules use the API group of their kind.
//
// The package imports only the standard library and pkg/constants. The programs in every image and
// in the initrd can therefore use it without the node API.
package reason

import (
	"fmt"

	"github.com/chalkos-dev/chalkos/pkg/constants"
)

// Core is the domain of the node's own reasons.
const Core = "chalkos.dev"

// configRefusedKey is the metadata key of every refusal by an image's own checks, whatever the
// reason. Its value is "true".
const configRefusedKey = "configRefused"

// ConfigRefusedMetadata returns the metadata configRefused "true". It marks a refusal by the
// image's own checks, or by chalkd's own check of the config, that stands until the config or the
// image changes.
func ConfigRefusedMetadata() map[string]string { return map[string]string{configRefusedKey: "true"} }

// IsConfigRefused reports whether a refusal has the metadata of ConfigRefusedMetadata.
func IsConfigRefused(md map[string]string) bool { return md[configRefusedKey] == "true" }

// Reason is why a node refused. Name is in UPPER_SNAKE_CASE and unique within Domain.
type Reason struct{ Domain, Name string }

// The node's own reasons.
var (
	// TrialRecordUnreadable: the record of the config's trial cannot be read. The node refuses
	// other changes until RollbackConfig restores the previous config.
	TrialRecordUnreadable = Reason{Core, "TRIAL_RECORD_UNREADABLE"}
	// ConfigRefused: the image refused the config itself. This stands until the config or the image
	// changes.
	ConfigRefused = Reason{Core, "CONFIG_REFUSED"}
	// InstalledAndReboots: the node accepted an install and is rebooting into it.
	InstalledAndReboots = Reason{Core, "INSTALLED_AND_REBOOTS"}
	// StaleFence: a call that changes the node had an older fencing token than the newest one the
	// node accepted. Its executor's run was taken over by another executor. The metadata has the
	// call's token (fence), the node's token (accepted) and when the node accepted it (acceptedAt).
	StaleFence = Reason{Core, "STALE_FENCE"}
	// FenceRequired: a call that changes the node had no fencing token although the node has one.
	// The metadata has the node's token (accepted) and when the node accepted it (acceptedAt).
	FenceRequired = Reason{Core, "FENCE_REQUIRED"}
	// HookFailed: a hook gave no valid answer. Its program exited non-zero, timed out, printed more
	// than 1 MiB or no response, or its answer did not match the schema. The metadata has the hook
	// (hook) and the call (callId).
	HookFailed = Reason{Core, "HOOK_FAILED"}
	// HookArgs: a hook call was invalid. The metadata has the hook (hook). The possible causes are:
	//   - The image's hook table has no such hook.
	//   - The call ID is not 8 to 32 lower-case hex digits.
	//   - The arguments do not match the hook's schema.
	//   - A write hook's call has no run or step, or one that is too long or not a valid name.
	//   - The step already has the result of another hook.
	HookArgs = Reason{Core, "HOOK_ARGS"}
	// DeliveryBusy: the image's delivery check answered that the node cannot take the delivery yet.
	// Nothing changed, and the caller should try again. The metadata has the hook (hook) and when
	// to try again (retryAfter, a Go duration).
	DeliveryBusy = Reason{Core, "DELIVERY_BUSY"}
	// NotAnIssuer: the node does not have a node issuer that its trust issues with, so it cannot
	// sign node certificates for other nodes.
	NotAnIssuer = Reason{Core, "NOT_AN_ISSUER"}
	// BadCertificateRequest: a certificate request does not parse, is not signed with its own key,
	// or its key is not ECDSA P-256.
	BadCertificateRequest = Reason{Core, "BAD_CERTIFICATE_REQUEST"}
	// NotIssuable: the node's trust does not allow a certificate for the name. The name is retired,
	// or its revocation cutoff is in the future.
	NotIssuable = Reason{Core, "NOT_ISSUABLE"}
	// UnsupportedOnPlatform: the node's platform cannot do what the call asks. An example is a
	// reboot or an upgrade on the container platform.
	UnsupportedOnPlatform = Reason{Core, "UNSUPPORTED_ON_PLATFORM"}
)

// String returns domain/NAME, such as storage.chalkos.dev/NO_FALLBACK_SECRET. Without a domain it
// returns only NAME, and for the zero Reason "".
func (r Reason) String() string {
	switch {
	case r.Name == "":
		return ""
	case r.Domain == "":
		return r.Name
	}
	return r.Domain + "/" + r.Name
}

// IsZero reports whether r is empty.
func (r Reason) IsZero() bool { return r == Reason{} }

// ParseRule reads the reason of a change rule, written NAME or domain/NAME. For a bare NAME the
// Domain is empty, and the caller fills it in.
//
// It refuses the domain Core. Otherwise a rule could refuse with a reason such as
// INSTALLED_AND_REBOOTS and tell a client something the node did not do. lib/kinds/schema.nix
// refuses the same reasons when the image is built.
func ParseRule(s string) (Reason, error) {
	m := constants.Reason.FindStringSubmatch(s)
	if m == nil {
		return Reason{}, fmt.Errorf("%q is no reason: %s", s, constants.ReasonForm)
	}
	r := Reason{Domain: m[2], Name: m[len(m)-1]}
	if r.Domain == Core {
		return Reason{}, fmt.Errorf("%q is in %s, the domain of the node's own reasons: write NAME, in the API group of the rule's kind, or domain/NAME in a domain of your own", s, Core)
	}
	return r, nil
}

// Detailed is an error with a reason and metadata that a client may print or act on. chalkd reads
// them when it answers with the error. Examples are an error of rpc.Reasonf and a *check.Refusal.
type Detailed interface {
	ReasonDetail() (Reason, map[string]string)
}
