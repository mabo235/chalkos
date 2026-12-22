package sdk

import (
	"context"

	"github.com/chalkos-dev/chalkos/pkg/client"
	"github.com/chalkos-dev/chalkos/pkg/config"
	"github.com/chalkos-dev/chalkos/pkg/identity"
	"github.com/chalkos-dev/chalkos/pkg/reason"
	"github.com/chalkos-dev/chalkos/pkg/rules"
)

// Delivery is a node's config after it was checked against its image. It also holds the identity
// the config translates to and the redacted documents with defaults, as the image's rules see them.
type Delivery struct {
	config.Encoded
	Identity identity.Identity
	// Redacted are the translated documents, redacted, with the image's defaults.
	Redacted config.Redacted
	// Unpinned lists the image references that have a tag but no digest. Clients warn about them.
	Unpinned []string
}

// Check checks the node's config documents against the contract as the node would, but without the
// node's current config. Field rules that read oldSelf do not run, and kind rules see no
// oldDocuments. It returns the config ready to deliver. A refusal is a *check.Refusal.
func Check(ctx context.Context, c Contract, node string, docs []config.Document) (Delivery, error) {
	return checkConfig(ctx, c, node, docs, nil)
}

func checkConfig(ctx context.Context, c Contract, node string, docs []config.Document, report *CheckReport) (Delivery, error) {
	img, err := c.Checker()
	report.record("contract", err)
	if err != nil {
		return Delivery{}, err
	}
	tr, err := img.Translate(node, docs)
	report.record("translation", err)
	if err != nil {
		return Delivery{}, err
	}
	redacted := config.Redact(tr.Documents)
	err = img.Rules(rules.Input{Documents: redacted, Node: node})
	if report != nil {
		report.rules(img.ChangeRules, redacted, err)
	}
	if err != nil {
		return Delivery{}, err
	}
	err = img.Validate(ctx, node, redacted)
	if report != nil {
		report.validators(img, err)
	}
	if err != nil {
		return Delivery{}, err
	}
	e, err := config.Encode(docs)
	report.record("encoding", err)
	if err != nil {
		return Delivery{}, err
	}
	return Delivery{Encoded: e, Identity: tr.Identity, Redacted: redacted, Unpinned: tr.Documents.UnpinnedImages(c.Image.Schemas)}, nil
}

// CheckRules checks next with the change rules that read no facts. old is the config the node
// serves, and gets the image's defaults. If it is unknown, leave it empty and oldSelf rules do not
// run. Rules read node, the node's name, as node.name.
func CheckRules(c Contract, next, old config.Redacted, node string) error {
	img, err := c.Checker()
	if err != nil {
		return err
	}
	return img.Rules(rules.Input{Documents: next, Old: old.Defaulted(img.Schemas), Node: node})
}

// Refused reports whether err is a lasting refusal of the config by an image. It stands until the
// config or the image changes, so a caller should not retry. This covers a lasting *check.Refusal
// from Check or another local check, and a node's refusal with the metadata configRefused or the
// reason CONFIG_REFUSED.
//
// Some refusals may pass next time and are not Refused: a rule could not be evaluated, a fact could
// not be loaded, or a program failed without saying what it refuses.
func Refused(err error) bool {
	r, md := client.ReasonOf(err)
	// chalkos nodes send the metadata with every such refusal. The reason is enough too, because a
	// third party may answer CONFIG_REFUSED without the metadata.
	return r == reason.ConfigRefused || reason.IsConfigRefused(md)
}
