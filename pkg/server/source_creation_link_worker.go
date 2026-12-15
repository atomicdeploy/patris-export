package server

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/atomicdeploy/patris-export/pkg/appconfig"
	"github.com/atomicdeploy/patris-export/pkg/canonical"
	"github.com/atomicdeploy/patris-export/pkg/updateout"
)

// Saturate the counter, never the number of exact read-only attempts. The
// separately persisted due time prevents future filesystem events or restart
// from skipping the backoff. None of these probes can authorize a write.
const protectedCreationLinkProbeSaturation = 12

// Native custody is separate from the original lifecycle event and its
// notification state. A protected write is always reserved before network I/O.
type sourceNativeWitness struct {
	ExactStatusJSON string     `json:"exact_status_json"`
	Probes          int        `json:"probes"`
	WitnessOK       bool       `json:"witness_ok"`
	CatalogOK       bool       `json:"catalog_ok"`
	NextProbeAt     *time.Time `json:"next_probe_at,omitempty"`
}

func (w *sourceNativeWitness) catalogCommitted() bool { return w != nil && w.CatalogOK }

func nativeWitnessPacket(selector creationLinkCatalogSelector, item sourceCreationLinkItem, row *sourceProductCreation) (sourceCreationWitnessPacket, error) {
	if row == nil || row.Witness == nil || row.Delivery == nil || row.CatalogAnchor != selector.CatalogInputBodySHA256 {
		return sourceCreationWitnessPacket{}, errSourceProductLifecycleScope
	}
	facts, ok := decodeSourceCreationPublicFacts(row.Witness.PublicFactsJSON)
	if !ok {
		return sourceCreationWitnessPacket{}, errSourceProductLifecycleScope
	}
	return encodeSourceCreationWitnessPacket(sourceCreationLinkAdmission{
		Item: item, Witness: creationLinkWitnessForRecord(selector, item.ProductCode, row), Product: facts,
	}, selector.legacy())
}

func (w *sourceNativeWitness) valid(selector creationLinkCatalogSelector, item sourceCreationLinkItem, row *sourceProductCreation) bool {
	if w == nil || w.Probes < 0 || w.Probes > protectedCreationLinkProbeSaturation || (w.CatalogOK && !w.WitnessOK) ||
		(w.NextProbeAt != nil && (w.NextProbeAt.IsZero() || w.Probes == 0 || w.WitnessOK)) {
		return false
	}
	packet, err := nativeWitnessPacket(selector, item, row)
	return err == nil && string(packet.Status) == w.ExactStatusJSON
}

// processProtectedCreationLinkLocked returns with the existing outbox mutex
// held. It shares the active/latest catalog slots and never sends the ordinary
// catalog path for a reserved or ineligible protected creation input.
func (outbox *sourceDeliveryOutbox) processProtectedCreationLinkLocked(cfg appconfig.Config, rt *protectedCreationLinkRuntime) (handled, pending bool, delay time.Duration) {
	if outbox.protectedInFlight {
		return true, true, outbox.retryDelay(1)
	}
	active := outbox.state.Active
	j := outbox.productCreations
	if active == nil || j == nil || j.state.Seen == nil || rt.destination != outbox.state.DestinationKey {
		return true, active != nil, sourceDeliveryRetryMaximum
	}
	if active.CreationContinuation != nil {
		pending, delay := outbox.processCreationContinuationLocked(cfg, rt, active)
		return true, pending, delay
	}
	input := sourceDeliveryEntryContract(active)
	if input == nil {
		return true, true, sourceDeliveryRetryMaximum
	}
	for _, row := range input.Products {
		if _, known := j.state.Seen[row.ProductCode]; !known {
			// A pre-existing or damaged entry cannot bypass capture even if
			// its frame would contain no requirements.
			return true, true, sourceDeliveryRetryMaximum
		}
	}
	anchor, selector := j.creationLinkAnchorForInput(input)
	if anchor.StatusSelectorJSON == "" && active.Attempts == 0 && !active.OutcomeUnknown && active.State == "pending" {
		observed := active
		if outbox.state.Latest != nil {
			observed = outbox.state.Latest
		}
		if unanchoredEditsPossible(j.state, observed.Event.SnapshotContract) {
			// A later genuine observation may have edited/deleted a raw row
			// in the unattempted active snapshot. Never send that stale row.
			active.ProtectedCreationLink, active.FailureCode = true, "creation_link_unanchored_edit_hold"
			if err := outbox.persistLocked(); err == nil {
				return true, true, outbox.reserveNativeContinuationInputLocked(cfg, rt, active, observed)
			}
			return true, true, sourceDeliveryRetryMaximum
		}
	}
	if !active.ProtectedCreationLink || anchor.StatusSelectorJSON == "" {
		prepared, err := prepareCreationLinkCatalog(cfg.SendUpdates, active.Event, j.state)
		if err != nil {
			return true, true, sourceDeliveryRetryMaximum
		}
		if !active.ProtectedCreationLink && prepared.Required == 0 {
			// No new obligations in this input. The enrolled receiver still
			// independently checks its existing ordinary-write floor.
			return false, false, 0
		}
		if active.Attempts != 0 || active.OutcomeUnknown || prepared.Required == 0 || prepared.Required != prepared.Framed {
			// Never claim or partially materialize an input with missing or
			// ambiguous coverage. In particular the ninth row stays held.
			active.ProtectedCreationLink = true
			active.FailureCode = "creation_link_coverage_incomplete"
			if err := outbox.persistLocked(); err == nil && active.Attempts == 0 && !active.OutcomeUnknown && prepared.Required > prepared.Framed && j.state.NativeHead != nil {
				return true, true, outbox.reserveNativeContinuationLocked(cfg, rt, active)
			}
			return true, true, sourceDeliveryRetryMaximum
		}
		active.ProtectedCreationLink, active.FailureCode = true, ""
		prepared, err = outbox.reserveCreationLinkCatalogLocked(cfg)
		if err != nil {
			return true, true, outbox.retryDelay(1)
		}
		selector = prepared.Selector
		anchor = j.state.CatalogAnchors[selector.CatalogInputBodySHA256]
	}
	pending, delay = outbox.processAnchoredCreationInputLocked(cfg, rt, active, input, active.Event, cfg.SendUpdates, anchor, selector)
	return true, pending, delay
}

func (j *sourceProductCreations) creationLinkAnchorForInput(input *canonical.Envelope) (sourceCreationLinkAnchor, creationLinkCatalogSelector) {
	for _, saved := range j.state.CatalogAnchors {
		if candidate, ok := saved.selector(); ok && candidate.EventID == input.EventID {
			return saved, candidate
		}
	}
	return sourceCreationLinkAnchor{}, creationLinkCatalogSelector{}
}

func (outbox *sourceDeliveryOutbox) processAnchoredCreationInputLocked(cfg appconfig.Config, rt *protectedCreationLinkRuntime, active *sourceDeliveryOutboxEntry,
	input *canonical.Envelope, event updateout.Event, delivery updateout.Config, anchor sourceCreationLinkAnchor, selector creationLinkCatalogSelector) (pending bool, delay time.Duration) {
	j := outbox.productCreations
	frame, anchored := anchor.frame(selector)
	if !anchored || anchor.DestinationKey != rt.destination || !selector.Source.SameIdentity(input.Source) || selector.GeneratedAt != input.GeneratedAt {
		return true, sourceDeliveryRetryMaximum
	}
	ctx := outbox.server.backgroundCtx
	if ctx == nil {
		ctx = context.Background()
	}
	if active.Attempts == 0 {
		if selector.legacy() {
			// A stored legacy anchor cannot authorize a fresh native write.
			// Only read back an already-reserved witness, with its original
			// status bytes. Never rebuild a historical catalog input with the
			// current member names, even if its reported attempts are zero.
			for _, item := range frame.Items {
				row := j.state.Seen[item.ProductCode]
				if row != nil && row.NativeWitness != nil && !row.NativeWitness.WitnessOK {
					return true, outbox.processNativeWitnessLocked(ctx, cfg, rt, selector, item, row)
				}
			}
			return true, sourceDeliveryRetryMaximum
		}
		for _, item := range frame.Items {
			row := j.state.Seen[item.ProductCode]
			if row != nil && row.NativeWitness != nil && row.NativeWitness.WitnessOK {
				continue
			}
			return true, outbox.processNativeWitnessLocked(ctx, cfg, rt, selector, item, row)
		}
		body, err := updateout.EncodeProductSyncWithCreationLink(delivery, event, selector.CreationLink)
		if err != nil || "sha256:"+lifecycleHash(body) != selector.CatalogInputBodySHA256 {
			return true, sourceDeliveryRetryMaximum
		}
		write := outbox.prepareCreationWriteLocked(ctx, cfg, rt, active, body, "catalog_preflight_")
		if write == nil {
			return true, protectedWritePreflightRetry
		}
		defer write.close()
		active.Attempts, active.OutcomeUnknown, active.State = 1, true, "attempting"
		active.FailureCode = ""
		if err := outbox.persistLocked(); err != nil {
			return true, outbox.retryDelay(1)
		}
		// Even a successful transport response is not a native Woo marker.
		// Only the next guarded read can advance active/latest.
		outbox.recordTimelineLocked(active, "offer_start", 0, "")
		answer, status, sendErr := outbox.protectedExchangeLocked(func() ([]byte, int, error) {
			return write.write(ctx, cfg, body, creationLinkReceiptMaxBytes)
		})
		reason := "offer_transport_ok"
		if sendErr != nil || status != http.StatusOK {
			reason = sourceCreationProtectedFailure("catalog_offer_", status, answer, sendErr, creationLinkReceiptMaxBytes)
		}
		outbox.recordTimelineLocked(active, "offer_end", status, reason)
		if outbox.state.Active == active && outbox.state.DestinationKey == rt.destination &&
			(sendErr != nil || status != http.StatusOK) {
			outbox.recordCreationFailureLocked(active, sourceCreationProtectedFailure("catalog_offer_", status, answer, sendErr, creationLinkReceiptMaxBytes))
		}
		return true, 0
	}
	if wait, ready := outbox.reserveProtectedProbeLocked(active); !ready {
		return true, wait
	}
	outbox.recordTimelineLocked(active, "probe_start", 0, "")
	status, code, err := outbox.protectedExchangeLocked(func() ([]byte, int, error) {
		return rt.status(ctx, cfg, []byte(anchor.StatusSelectorJSON), creationLinkReceiptMaxBytes)
	})
	_, decodeErr := decodeSourceCreationLinkReceipt(code, status, rt.namespace, anchor)
	outbox.recordTimelineLocked(active, "probe_end", code, receiptDiagnosticReason(code, err == nil && decodeErr == nil))
	if err != nil || outbox.state.Active != active || outbox.state.DestinationKey != rt.destination {
		return true, outbox.retryDelay(active.ProbeAttempts)
	}
	if decodeErr != nil {
		return true, outbox.retryDelay(active.ProbeAttempts)
	}
	candidate := j.state
	candidate.Seen = maps.Clone(candidate.Seen)
	for _, item := range frame.Items {
		row := candidate.Seen[item.ProductCode]
		if row == nil || row.NativeWitness == nil || !row.NativeWitness.WitnessOK {
			return true, sourceDeliveryRetryMaximum
		}
		updated, witness := *row, *row.NativeWitness
		witness.CatalogOK, updated.NativeWitness = true, &witness
		candidate.Seen[item.ProductCode] = &updated
	}
	var headErr error
	snapshot := active.Event.SnapshotContract
	if active.CreationContinuation != nil {
		snapshot, headErr = continuationAcceptedProjection(candidate.NativeHead, input)
		if headErr != nil {
			return true, sourceDeliveryRetryMaximum
		}
	}
	next, headErr := newNativeCatalogHead(input, snapshot)
	if headErr != nil || !candidate.NativeHead.accepts(next) {
		return true, sourceDeliveryRetryMaximum
	}
	candidate.NativeHead = next
	if err := j.persist(candidate); err != nil {
		return true, outbox.retryDelay(active.ProbeAttempts)
	}
	if active.CreationContinuation != nil {
		return true, outbox.advanceCreationContinuationLocked(active)
	}
	if lane := outbox.establishedPrice; lane != nil {
		if err := lane.stageSuccessors(input); err != nil {
			return true, outbox.retryDelay(active.ProbeAttempts)
		}
	}
	more, err := outbox.completeActiveLocked(*active, input.Source)
	if err != nil {
		return true, outbox.retryDelay(active.ProbeAttempts)
	}
	return more, 0
}

func (outbox *sourceDeliveryOutbox) reserveProtectedProbeLocked(active *sourceDeliveryOutboxEntry) (time.Duration, bool) {
	now := outbox.now().UTC()
	if active.ProtectedNextProbeAt != nil && active.ProtectedNextProbeAt.After(now) {
		return active.ProtectedNextProbeAt.Sub(now), false
	}
	active.ProbeAttempts = min(active.ProbeAttempts+1, protectedCreationLinkProbeSaturation)
	delay := outbox.retryDelay(active.ProbeAttempts)
	due := now.Add(delay)
	active.ProtectedNextProbeAt = &due
	return delay, outbox.persistLocked() == nil
}

func (outbox *sourceDeliveryOutbox) processNativeWitnessLocked(ctx context.Context, cfg appconfig.Config, rt *protectedCreationLinkRuntime, selector creationLinkCatalogSelector, item sourceCreationLinkItem, row *sourceProductCreation) time.Duration {
	packet, err := nativeWitnessPacket(selector, item, row)
	if err != nil {
		return sourceDeliveryRetryMaximum
	}
	active := outbox.state.Active
	journal := outbox.productCreations
	next := *row
	first := row.NativeWitness == nil
	if first && len(packet.Body) == 0 {
		return sourceDeliveryRetryMaximum
	}
	var write *protectedCreationPreparedWrite
	if first {
		write = outbox.prepareCreationWriteLocked(ctx, cfg, rt, active, packet.Body, "witness_preflight_")
		if write == nil {
			return protectedWritePreflightRetry
		}
		defer write.close()
		if journal.state.Seen[item.ProductCode] != row {
			return outbox.retryDelay(1)
		}
	}
	state := sourceNativeWitness{ExactStatusJSON: string(packet.Status)}
	if !first {
		state = *row.NativeWitness
		if state.ExactStatusJSON != string(packet.Status) {
			return sourceDeliveryRetryMaximum
		}
		now := outbox.now().UTC()
		if state.NextProbeAt != nil && state.NextProbeAt.After(now) {
			return state.NextProbeAt.Sub(now)
		}
		state.Probes = min(state.Probes+1, protectedCreationLinkProbeSaturation)
		due := now.Add(outbox.retryDelay(state.Probes))
		state.NextProbeAt = &due
	}
	next.NativeWitness = &state
	if err := journal.replaceLifecycleRecord(item.ProductCode, &next); err != nil {
		return outbox.retryDelay(1)
	}
	answer, code, err := outbox.protectedExchangeLocked(func() ([]byte, int, error) {
		if first {
			return write.write(ctx, cfg, packet.Body, lifecycleMaxReceiptBytes)
		}
		return rt.status(ctx, cfg, []byte(state.ExactStatusJSON), lifecycleMaxReceiptBytes)
	})
	if outbox.state.Active != active || outbox.state.DestinationKey != rt.destination {
		return outbox.retryDelay(max(1, state.Probes))
	}
	if err != nil || !positiveSourceCreationWitnessReceipt(code, answer, rt.namespace, packet.Selector, first) {
		// Keep the first rejection, not the later expected "unknown"
		// status. This is diagnostic evidence only. The original reservation,
		// attempted bytes and read-only recovery remain unchanged.
		if first || active.FailureCode == "" {
			outbox.recordCreationFailureLocked(active, sourceCreationWitnessFailure(first, code, answer, err))
		}
		return outbox.retryDelay(max(1, state.Probes))
	}
	committed := state
	committed.WitnessOK, committed.NextProbeAt = true, nil
	confirmed := next
	confirmed.NativeWitness = &committed
	if err := journal.replaceLifecycleRecord(item.ProductCode, &confirmed); err != nil {
		return outbox.retryDelay(1)
	}
	if strings.HasPrefix(active.FailureCode, "witness_") {
		outbox.recordCreationFailureLocked(active, "")
	}
	return 0
}

func sourceCreationWitnessFailure(first bool, status int, answer []byte, err error) string {
	stage := "witness_probe_"
	if first {
		stage = "witness_offer_"
	}
	return sourceCreationProtectedFailure(stage, status, answer, err, lifecycleMaxReceiptBytes)
}

func sourceCreationProtectedFailure(stage string, status int, answer []byte, err error, limit int) string {
	code := "receipt_mismatch"
	if err != nil {
		code = "transport_unavailable"
		var classified interface{ SafeTransportFailure() (string, bool) }
		if errors.As(err, &classified) {
			value, _ := classified.SafeTransportFailure()
			code = closedWitnessFailureCode(value, code)
		}
	} else if status != http.StatusOK {
		code = "http_" + strconv.Itoa(status)
		var body struct {
			Code string `json:"code"`
		}
		if len(answer) <= limit && json.Unmarshal(answer, &body) == nil {
			code = closedWitnessFailureCode(body.Code, code)
		}
	}
	return safeOutboxFailureCode(stage+code, stage+"unclassified")
}

func closedWitnessFailureCode(code, fallback string) string {
	if strings.HasPrefix(code, "digitalogic_patris_creation_link_") || strings.HasPrefix(code, "digitalogic_product_sync_") ||
		strings.HasPrefix(code, "digitalogic_pricing_") || strings.HasPrefix(code, "digitalogic_source_delivery_") {
		return safeOutboxFailureCode(code, fallback)
	}
	switch code {
	case "closed", "request_cancelled", "invalid_envelope", "invalid_request", "invalid_configuration", "subprotocol_mismatch",
		"connection_failed", "upgrade_auth_rejected", "request_failed", "response_failed", "response_mismatch", "response_data_missing", "receiver_rejected",
		"command_transport_unavailable":
		return code
	}
	return fallback
}

const protectedWritePreflightRetry = 15 * time.Second

// Dial/upgrade cannot execute a witness or catalog input. If it fails, keep
// the original in pre-attempt state; only the connection can be tried again.
// Once the first native write is reserved, all existing read-only recovery
// fences stay in force, even for an authenticated command rejection.
func (outbox *sourceDeliveryOutbox) prepareCreationWriteLocked(ctx context.Context, cfg appconfig.Config, rt *protectedCreationLinkRuntime, active *sourceDeliveryOutboxEntry, raw []byte, phase string) *protectedCreationPreparedWrite {
	var write *protectedCreationPreparedWrite
	_, _, err := outbox.protectedExchangeLocked(func() ([]byte, int, error) {
		var err error
		write, err = rt.prepareWrite(ctx, cfg, raw)
		return nil, 0, err
	})
	if outbox.state.Active != active || outbox.state.DestinationKey != rt.destination {
		write.close()
		return nil
	}
	if err != nil {
		outbox.recordCreationFailureLocked(active, sourceCreationProtectedFailure(phase, 0, nil, err, 0))
		return nil
	}
	return write
}

func (outbox *sourceDeliveryOutbox) recordCreationFailureLocked(active *sourceDeliveryOutboxEntry, failure string) {
	if active.FailureCode == failure {
		return
	}
	old := active.FailureCode
	active.FailureCode = failure
	if outbox.persistLocked() != nil {
		active.FailureCode = old
	}
}

func (outbox *sourceDeliveryOutbox) protectedExchangeLocked(exchange func() ([]byte, int, error)) ([]byte, int, error) {
	outbox.protectedInFlight = true
	outbox.mu.Unlock()
	defer func() {
		outbox.mu.Lock()
		outbox.protectedInFlight = false
	}()
	return exchange()
}

// The existing synchronous Excel/manual delivery can use a known catalog row,
// but cannot send an unseen Code or a Code awaiting its exact watcher proof.
// The WordPress independent floor remains authoritative if a concurrent native
// admission starts before the manual receive reaches the server.
func (outbox *sourceDeliveryOutbox) ordinaryCatalogAllowedWithCreationLink(input *canonical.Envelope) bool {
	if outbox == nil || input == nil {
		return false
	}
	outbox.mu.Lock()
	defer outbox.mu.Unlock()
	return outbox.ordinaryCatalogAllowedWithCreationLinkLocked(input)
}

func (outbox *sourceDeliveryOutbox) ordinaryCatalogAllowedWithCreationLinkLocked(input *canonical.Envelope) bool {
	j := outbox.productCreations
	if j == nil || j.lifecycle == nil || j.lifecycle.native == nil || j.state.Seen == nil || j.state.SourceID != input.Source.ID || j.state.Dataset != input.Source.Dataset {
		return false
	}
	for _, product := range input.Products {
		event, seen := j.state.Seen[product.ProductCode]
		if !seen || (event != nil && !event.NativeWitness.catalogCommitted()) {
			return false
		}
	}
	return true
}
