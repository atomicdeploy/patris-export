package server

import (
	"github.com/atomicdeploy/patris-export/pkg/canonical"
	"github.com/atomicdeploy/patris-export/pkg/updateout"
)

// prepareExactSmallCreationDelta is dormant. Its caller must acquire the exact
// authenticated receiver parent receipt before admission under the native
// receiver transaction. It neither changes history nor offers a fallback.
func prepareExactSmallCreationDelta(delivery updateout.Config, priorInput sourceDeliveryContractIdentity, prior, target *canonical.Envelope, journal sourceProductCreationsState) (*canonical.Envelope, error) {
	plan, err := prepareCreationContinuation(delivery, priorInput, prior, target, journal)
	if err != nil || len(plan.Parts) != 1 || len(plan.EditHolds) != 0 {
		return nil, errSourceProductLifecycleScope
	}
	delta := plan.Parts[0].Input
	if !exactAdditiveTarget(prior, target, delta) {
		return nil, errSourceProductLifecycleScope
	}
	return delta, nil
}

func exactAdditiveTarget(prior, target, delta *canonical.Envelope) bool {
	if prior == nil || target == nil || delta == nil || len(delta.Products) == 0 || len(delta.Products) > creationLinkItemMax ||
		canonical.ValidateEnvelopeIdentity(target) != nil || target.InputMode != prior.InputMode ||
		target.LocalCurrency != prior.LocalCurrency || target.FormulaID != prior.FormulaID {
		return false
	}
	equivalent, err := canonical.ApplyAdditiveUpdate(prior, delta)
	return err == nil && equivalent.Source.SameIdentity(target.Source)
}
