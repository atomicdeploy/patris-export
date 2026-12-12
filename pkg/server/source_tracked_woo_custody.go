package server

import (
	"context"
	"encoding/json"
	"maps"
	"slices"
	"time"

	"github.com/atomicdeploy/patris-export/pkg/appconfig"
	"github.com/atomicdeploy/patris-export/pkg/pricingtransport"
)

const (
	trackedWooPrepared = "prepared"
	trackedWooUnknown  = "outcome_unknown"
	trackedWooMinDelay = 5 * time.Second
	trackedWooIOBudget = 8 * time.Second
)

// One independently durable custody offer, not an ordinary catalog Active
// or Latest slot. Once the write is reserved, only status may examine it.
type sourceTrackedWooOffer struct {
	pricingtransport.TrackedWooIdentity
	Code           string `json:"code"`
	DestinationKey string `json:"destination_key"`
	SealedJSON     string `json:"sealed_json"`
	Phase          string `json:"phase"`
	ProbeAttempts  int    `json:"probe_attempts,omitempty"`
	NextProbeAt    string `json:"next_probe_at,omitempty"`
}

func (o *sourceTrackedWooOffer) valid(state sourceProductCreationsState) bool {
	if state.Stream == nil || !state.Stream.TelegramGranted || !validDiscoveryKey(o.Code) || !validDiscoveryDigest("sha256:"+o.DestinationKey) ||
		o.ProbeAttempts < 0 || o.ProbeAttempts > protectedCreationLinkProbeSaturation {
		return false
	}
	record := state.Seen[o.Code]
	if record == nil || record.Delivery == nil || record.TrackedHead == nil {
		return false
	}
	if o.Phase == trackedWooPrepared {
		if o.ProbeAttempts != 0 || o.NextProbeAt != "" {
			return false
		}
	} else if o.Phase != trackedWooUnknown {
		return false
	} else if at, err := time.Parse(time.RFC3339Nano, o.NextProbeAt); err != nil || at.IsZero() {
		return false
	}
	raw := []byte(o.SealedJSON)
	identity, err := pricingtransport.TrackedWooIdentityForSeal(raw)
	if err != nil || identity != o.TrackedWooIdentity {
		return false
	}
	var seal trackedWooCrosswalkSeal
	var payload trackedWooCrosswalkPayload
	if json.Unmarshal(raw, &seal) != nil || json.Unmarshal(seal.Payload, &payload) != nil {
		return false
	}
	return payload.Source == (trackedWooCrosswalkSource{state.SourceID, state.Dataset, o.Code}) &&
		payload.Parent == (sourceTrackedProductParent{record.EventID, record.Delivery.EventSHA256})
}

// The latest checked result per Code fences a repeated attempt of that
// update even if a newer ordinary catalog event re-associates the same row.
// In particular, not_found is retained terminal knowledge, not permission.
type sourceTrackedWooResult struct {
	pricingtransport.TrackedWooIdentity
	State string `json:"state"`
}

func (r sourceTrackedWooResult) valid() bool {
	receipt := pricingtransport.TrackedWooCustody{
		Schema: pricingtransport.TrackedWooCustodySchema, State: r.State, TrackedWooIdentity: r.TrackedWooIdentity,
	}
	return pricingtransport.ValidateTrackedWooCustody(receipt, r.TrackedWooIdentity, r.State == "queued" || r.State == "duplicate")
}

func stageTrackedWooOn(j *sourceProductCreations) bool {
	return trackedWooEvidenceOn(j) && j.lifecycle.native.commandWS && j.lifecycle.stream.stageTrackedWoo
}

func currentTrackedWooDestination(cfg appconfig.Config, destination string) bool {
	stream := cfg.SendUpdates.LifecycleStream
	return stream != nil && stream.Enabled && stream.StageTrackedWoo && sourceDeliveryDestinationKey(cfg) == destination
}

type trackedWooCommandConnection interface {
	PrepareReceive(context.Context) error
	StageTrackedWoo(context.Context, []byte) (pricingtransport.TrackedWooCustody, error)
	TrackedWooStatus(context.Context, pricingtransport.TrackedWooIdentity) (pricingtransport.TrackedWooCustody, error)
	Close() error
}

func (outbox *sourceDeliveryOutbox) makeTrackedWooOfferLocked(cfg appconfig.Config, code string) (*sourceTrackedWooOffer, bool) {
	record := outbox.productCreations.state.Seen[code]
	if record == nil || record.TrackedHead == nil || record.TrackedCatalog == nil ||
		(record.TrackedWooResult != nil && record.TrackedWooResult.UpdateEventID == record.TrackedHead.EventID) {
		return nil, false
	}
	seal, ok := outbox.trackedWooCrosswalkLocked(cfg, code)
	if !ok {
		return nil, false
	}
	raw, err := json.Marshal(seal)
	if err != nil {
		return nil, false
	}
	identity, err := pricingtransport.TrackedWooIdentityForSeal(raw)
	if err != nil {
		return nil, false
	}
	return &sourceTrackedWooOffer{TrackedWooIdentity: identity, Code: code, SealedJSON: string(raw), Phase: trackedWooPrepared,
		DestinationKey: outbox.productCreations.lifecycle.native.destination}, true
}

func (j *sourceProductCreations) setTrackedWooOffer(offer *sourceTrackedWooOffer) error {
	state := j.state
	state.TrackedWooOffer = offer
	return j.persist(state)
}

func (j *sourceProductCreations) finishTrackedWooOffer(offer *sourceTrackedWooOffer, receipt pricingtransport.TrackedWooCustody) error {
	state := j.state
	record := *state.Seen[offer.Code]
	record.TrackedWooResult = &sourceTrackedWooResult{receipt.TrackedWooIdentity, receipt.State}
	state.Seen = maps.Clone(state.Seen)
	state.Seen[offer.Code] = &record
	state.TrackedWooOffer = nil
	return j.persist(state)
}

// Invoked by the existing outbox worker only after ordinary catalog work.
// Transport I/O does not hold the outbox mutex. The protected in-flight
// fence excludes a simultaneous manual catalog write through the same scope.
func (outbox *sourceDeliveryOutbox) processTrackedWooOnce(ctx context.Context) (bool, time.Duration) {
	outbox.mu.Lock()
	j := outbox.productCreations
	if !stageTrackedWooOn(j) || ctx.Err() != nil {
		outbox.mu.Unlock()
		return false, 0
	}
	cfg := outbox.server.Config()
	if !currentTrackedWooDestination(cfg, j.lifecycle.native.destination) {
		outbox.mu.Unlock()
		return false, 0 // keep any previous exact reservation, do not redirect
	}
	if outbox.state.Active != nil {
		outbox.mu.Unlock()
		return true, 0
	}
	if outbox.protectedInFlight {
		outbox.mu.Unlock()
		return true, trackedWooMinDelay
	}
	offer := j.state.TrackedWooOffer
	if offer == nil {
		for _, code := range slices.Sorted(maps.Keys(j.state.Seen)) {
			if candidate, ok := outbox.makeTrackedWooOfferLocked(cfg, code); ok {
				offer = candidate
				break
			}
		}
		if offer == nil {
			outbox.mu.Unlock()
			return false, 0
		}
		if err := j.setTrackedWooOffer(offer); err != nil {
			outbox.mu.Unlock()
			return true, trackedWooMinDelay
		}
	}
	if offer.DestinationKey != j.lifecycle.native.destination {
		outbox.mu.Unlock()
		return false, 0
	}
	stage := offer.Phase == trackedWooPrepared
	if stage {
		if fresh, ok := outbox.makeTrackedWooOfferLocked(cfg, offer.Code); !ok || *fresh != *offer {
			// Only a provably unattempted stale offer may be discarded.
			err := j.setTrackedWooOffer(nil)
			outbox.mu.Unlock()
			if err != nil {
				return true, trackedWooMinDelay
			}
			return true, 0
		}
	} else {
		due, _ := time.Parse(time.RFC3339Nano, offer.NextProbeAt)
		if delay := due.Sub(outbox.now()); delay > 0 {
			outbox.mu.Unlock()
			return true, delay
		}
		next := *offer
		next.ProbeAttempts = min(next.ProbeAttempts+1, protectedCreationLinkProbeSaturation)
		next.NextProbeAt = outbox.now().UTC().Add(max(trackedWooMinDelay, outbox.retryDelay(next.ProbeAttempts))).Format(time.RFC3339Nano)
		if err := j.setTrackedWooOffer(&next); err != nil {
			outbox.mu.Unlock()
			return true, trackedWooMinDelay
		}
		offer = &next
	}
	outbox.protectedInFlight = true
	outbox.mu.Unlock()
	defer func() {
		outbox.mu.Lock()
		outbox.protectedInFlight = false
		outbox.mu.Unlock()
	}()

	// A fresh authenticated connection uses the existing locked client/origin
	// policy, not the shared read socket. No command on a failed preflight.
	client, err := outbox.server.pricingCommandClientPolicy(cfg, false)
	if err != nil {
		return true, trackedWooMinDelay
	}
	defer client.Close()
	transport, ok := client.(trackedWooCommandConnection)
	if !ok {
		return true, trackedWooMinDelay
	}
	prepareCtx, cancel := context.WithTimeout(ctx, trackedWooIOBudget)
	err = transport.PrepareReceive(prepareCtx)
	cancel()
	if err != nil {
		return true, trackedWooMinDelay
	}

	if !currentTrackedWooDestination(outbox.server.Config(), offer.DestinationKey) || ctx.Err() != nil {
		return true, trackedWooMinDelay
	}
	if stage {
		outbox.mu.Lock()
		fresh, ok := outbox.makeTrackedWooOfferLocked(cfg, offer.Code)
		if outbox.state.Active != nil || j.state.TrackedWooOffer != offer || !ok || *fresh != *offer ||
			!currentTrackedWooDestination(outbox.server.Config(), offer.DestinationKey) || ctx.Err() != nil {
			outbox.mu.Unlock()
			return true, 0
		}
		next := *offer
		next.Phase = trackedWooUnknown
		next.NextProbeAt = outbox.now().UTC().Add(trackedWooMinDelay).Format(time.RFC3339Nano)
		if err := j.setTrackedWooOffer(&next); err != nil {
			outbox.mu.Unlock()
			return true, trackedWooMinDelay
		}
		offer = &next
		outbox.mu.Unlock()
	}

	bounded, cancel := context.WithTimeout(ctx, trackedWooIOBudget)
	var receipt pricingtransport.TrackedWooCustody
	if stage {
		receipt, err = transport.StageTrackedWoo(bounded, []byte(offer.SealedJSON))
	} else {
		receipt, err = transport.TrackedWooStatus(bounded, offer.TrackedWooIdentity)
	}
	cancel()
	if err != nil || !pricingtransport.ValidateTrackedWooCustody(receipt, offer.TrackedWooIdentity, stage) {
		return true, trackedWooMinDelay // keep the exact reservation, never schedule another stage
	}
	outbox.mu.Lock()
	defer outbox.mu.Unlock()
	if j.state.TrackedWooOffer != offer || !currentTrackedWooDestination(outbox.server.Config(), offer.DestinationKey) {
		return true, trackedWooMinDelay
	}
	if err := j.finishTrackedWooOffer(offer, receipt); err != nil {
		return true, trackedWooMinDelay // restart can reconcile by the same status, not another write
	}
	return true, 0
}
