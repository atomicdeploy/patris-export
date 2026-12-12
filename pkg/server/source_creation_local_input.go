package server

import (
	"context"
	"time"

	"github.com/atomicdeploy/patris-export/pkg/canonical"
	"github.com/atomicdeploy/patris-export/pkg/pricingcatalog"
	"github.com/atomicdeploy/patris-export/pkg/recordpipe"
)

// Used only to build the already enrolled Patris input projection, never to
// publish a catalog or claim that the website's pricing authority is fresh.
// Canonical conversion uses its existing no-network Patris input provider
// once it sees this selection; no calculator assignment is substituted.
type localPatrisCaptureProvider struct{}

func (localPatrisCaptureProvider) Owner(context.Context) pricingcatalog.Resolution {
	return pricingcatalog.Resolution{Authority: pricingcatalog.AuthorityPHP, CatalogStatus: "static"}
}

func (localPatrisCaptureProvider) Resolve(context.Context, string) pricingcatalog.Resolution {
	return pricingcatalog.Resolution{Authority: pricingcatalog.AuthorityPHP}
}

func localPatrisInputProof(journal *sourceProductCreations) *sourceDeliveryContractIdentity {
	if journal == nil || journal.lifecycle == nil || journal.lifecycle.native == nil || journal.lifecycle.stream == nil ||
		journal.state.Stream == nil || journal.state.Seen == nil {
		// No seed, epoch conversion, or historical replay from this path.
		return nil
	}
	if head := journal.state.NativeHead; head != nil {
		snapshot, valid := head.snapshot()
		if !valid || snapshot.InputMode != canonical.InputModePatrisInputs {
			return nil // a known different input mode must use normal capture
		}
		proof := head.Input
		return &proof
	}
	// A pending/unknown catalog delivery may invalidate its current raw
	// head. That doesn't undo a previous local projection qualification.
	return journal.state.LocalPatrisInput
}

func (s *Server) captureLocalPatrisCreation(ctx context.Context, options recordpipe.Options, raw []map[string]interface{}, dbPath string, observed time.Time, allowTrackedUpdate bool) error {
	outbox := s.sourceDeliveryOutbox
	if outbox == nil || options.Raw || !options.Canonical.HashesEnabled() || !pricingcatalog.Configured(options.Canonical.Pricing) ||
		options.Canonical.Pricing.UseSalePriceDirectFallback {
		return nil
	}
	outbox.mu.Lock()
	journal := outbox.productCreations
	proof := localPatrisInputProof(journal)
	outbox.mu.Unlock()
	if proof == nil {
		return nil
	}
	options.CatalogProvider = localPatrisCaptureProvider{}
	result, err := recordpipe.BuildContext(ctx, raw, dbPath, options)
	if err != nil {
		return err
	}
	snapshot := result.SyncEnvelope(nil)
	if snapshot == nil || snapshot.InputMode != canonical.InputModePatrisInputs || snapshot.Source.ID != proof.Source.ID ||
		snapshot.Source.Dataset != proof.Source.Dataset || canonical.ValidateEnvelopeIdentity(snapshot) != nil {
		return errSourceProductLifecycleScope
	}
	outbox.mu.Lock()
	defer outbox.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if current := localPatrisInputProof(journal); current == nil || current.Source.ID != proof.Source.ID || current.Source.Dataset != proof.Source.Dataset {
		return nil
	}
	// This optional observer never waits for Woo or catalog pricing, and a
	// failure must not stop ordinary capture/delivery for this same snapshot.
	reorderWake, reorderErr := journal.observeStockReorder(raw, snapshot, observed, allowTrackedUpdate)
	outbox.stockReorderUnavailable = reorderErr != nil
	if reorderWake {
		outbox.signalCreationStream()
	}
	before := journal.captured
	if err := journal.observeWithInputProof(snapshot, nil, observed, time.Now(), nil, proof); err != nil {
		return err
	}
	if journal.captured > before {
		outbox.signalCreationStream()
	}
	wake, err := journal.observeTrackedProducts(snapshot, observed, allowTrackedUpdate)
	if err != nil {
		return err
	}
	if wake {
		outbox.signalCreationStream()
	}
	return nil
}
