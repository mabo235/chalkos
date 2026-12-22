package storage

import (
	"github.com/chalkos-dev/chalkos/pkg/constants"
	"github.com/chalkos-dev/chalkos/pkg/reason"
)

// ReasonNoFallbackSecret is the reason for refusing a new TPM2-encrypted volume that needs the
// fallback secret if the request has none. The change rule for storage uses it. chalkd uses it too,
// where it checks a volume before the rules run.
var ReasonNoFallbackSecret = reason.Reason{Domain: constants.Groups["storage"], Name: "NO_FALLBACK_SECRET"}
