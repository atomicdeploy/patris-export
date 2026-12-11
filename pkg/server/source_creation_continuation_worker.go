package server

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/atomicdeploy/patris-export/pkg/appconfig"
	"github.com/atomicdeploy/patris-export/pkg/canonical"
	"github.com/atomicdeploy/patris-export/pkg/updateout"
)

func (outbox *sourceDeliveryOutbox) nativeContext() context.Context {
	if outbox.server.backgroundCtx != nil {
		return outbox.server.backgroundCtx
	}
	return context.Background()
}

func (rt *protectedCreationLinkRuntime) currentReceipt(ctx context.Context, cfg appconfig.Config, input sourceDeliveryContractIdentity) (sourceDeliveryReceiptProbe, error) {
	request := sourceDeliveryReceiptRequest{EventID: input.EventID, GeneratedAt: input.GeneratedAt, Source: input.Source}
	data, err := json.Marshal(request)
	if err != nil {
		return sourceDeliveryReceiptProbe{}, errSourceDeliveryReceiptProbe
	}
	body, status, err := rt.status(ctx, cfg, data, sourceDeliveryReceiptMaxBytes)
	if err != nil || status != http.StatusOK {
		return sourceDeliveryReceiptProbe{}, errSourceDeliveryReceiptProbe
	}
	outer, ok := closedCreationLinkObject(body, "success", "data")
	if !ok || string(outer["success"]) != "true" {
		return sourceDeliveryReceiptProbe{}, errSourceDeliveryReceiptProbe
	}
	fields, ok := closedCreationLinkObject(outer["data"], "schema", "status", "event_id", "generated_at", "source", "pending_products", "deferred_products", "observed_at")
	if !ok || string(fields["pending_products"]) != "0" || string(fields["deferred_products"]) != "0" {
		return sourceDeliveryReceiptProbe{}, errSourceDeliveryReceiptProbe
	}
	var receipt sourceDeliveryReceiptProbe
	wanted := &canonical.Envelope{EventID: input.EventID, GeneratedAt: input.GeneratedAt, Source: input.Source}
	if json.Unmarshal(outer["data"], &receipt) != nil || receipt.Status != sourceDeliveryReceiptApplied || validateSourceDeliveryReceiptProbe(receipt, wanted) != nil {
		return sourceDeliveryReceiptProbe{}, errSourceDeliveryReceiptProbe
	}
	if !rt.sourceWideCurrentComplete(ctx, cfg, input) {
		return sourceDeliveryReceiptProbe{}, errSourceDeliveryReceiptProbe
	}
	return receipt, nil
}

// The ordinary receipt is current and pins the timestamp, but counts only
// work attributed to that event. A separate existing read under the pricing
// lock proves the source-wide state, bound to the exact same event and raw
// input revision (not the repriced projection).
func (rt *protectedCreationLinkRuntime) sourceWideCurrentComplete(ctx context.Context, cfg appconfig.Config, input sourceDeliveryContractIdentity) bool {
	_, revisionURL, _, err := excelPricingRemoteEventEndpoints(rt.deliveryURL)
	if err != nil {
		return false
	}
	endpoint, err := url.Parse(revisionURL)
	if err != nil || !protectedCreationLinkHTTPS(endpoint) {
		return false
	}
	query := endpoint.Query()
	query.Set("source_id", input.Source.ID)
	query.Set("source_dataset", input.Source.Dataset)
	query.Set("source_revision", input.Source.Revision)
	query.Set("locale", "fa")
	query.Set("page_size", strconv.Itoa(excelPricingSnapshotPageSize))
	query.Set("schema_version", "1")
	endpoint.RawQuery = query.Encode()
	secret, _, ok := protectedCreationLinkCredentials(cfg)
	if !ok || sourceDeliveryDestinationKey(cfg) != rt.destination || input.Source.ID != rt.identity.ID || input.Source.Dataset != rt.identity.Dataset {
		return false
	}
	bounded, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(bounded, http.MethodGet, endpoint.String(), nil)
	if err != nil {
		return false
	}
	request.Header.Set("Accept", "application/json")
	request.Header.Set("Accept-Encoding", excelPricingRemoteIdentityEncoding)
	request.Header.Set("Cache-Control", "no-cache")
	request.Header.Set(excelPricingRemoteSecretHeader, secret)
	request.Header.Set(excelPricingRemoteSourceIDHeader, input.Source.ID)
	request.Header.Set(excelPricingRemoteDatasetHeader, input.Source.Dataset)
	res, err := rt.client.Do(request)
	if err != nil {
		if res != nil && res.Body != nil {
			_ = res.Body.Close()
		}
		return false
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK || !excelPricingRemoteJSONContentType(res.Header.Get("Content-Type")) {
		return false
	}
	body, err := io.ReadAll(io.LimitReader(res.Body, excelPricingRemoteRevisionMaxBytes+1))
	var response excelPricingRemoteRevisionResponse
	if err != nil || len(body) > excelPricingRemoteRevisionMaxBytes || json.Unmarshal(body, &response) != nil ||
		response.Schema != "digitalogic.pricing-sync-revision" || response.SchemaVersion != 1 || response.Projection != excelPricingRemoteProjection ||
		!sameExcelPricingRemoteSourceIdentity(input.Source, response.Source) || response.InputSource == nil || !response.InputSource.SameIdentity(input.Source) ||
		!isStrongExcelPricingRevisionETag(res.Header.Get("ETag"), response.StateRevision) || response.Delivery == nil {
		return false
	}
	delivery := response.Delivery
	return delivery.EventID == input.EventID && delivery.Status == "complete" && delivery.InputSource.SameIdentity(input.Source) &&
		delivery.Source.SameIdentity(response.Source) && delivery.PendingProducts == 0 && delivery.DeferredProducts == 0 && delivery.DeferredMissing == 0 && delivery.DeferredAmbiguous == 0
}

func (outbox *sourceDeliveryOutbox) reserveNativeContinuationLocked(cfg appconfig.Config, rt *protectedCreationLinkRuntime, active *sourceDeliveryOutboxEntry) time.Duration {
	return outbox.reserveNativeContinuationInputLocked(cfg, rt, active, active)
}

func (outbox *sourceDeliveryOutbox) reserveNativeContinuationInputLocked(cfg appconfig.Config, rt *protectedCreationLinkRuntime, active, observed *sourceDeliveryOutboxEntry) time.Duration {
	j := outbox.productCreations
	head := j.state.NativeHead
	if head == nil || !head.valid() {
		return sourceDeliveryRetryMaximum
	}
	// An applied ordinary receipt matches the receiver's current last event,
	// not bounded history. A newer receiver writer, unknown response or pending
	// input cannot authorize a plan or assume the old raw input as current.
	var receipt sourceDeliveryReceiptProbe
	latestBefore := outbox.state.Latest
	_, _, err := outbox.protectedExchangeLocked(func() ([]byte, int, error) {
		value, err := rt.currentReceipt(outbox.nativeContext(), cfg, head.Input)
		receipt = value
		return nil, 0, err
	})
	if err != nil || outbox.state.Active != active || j.state.NativeHead != head || outbox.state.Latest != latestBefore {
		return sourceDeliveryRetryMaximum
	}
	if _, err := outbox.reserveCreationContinuationInputLocked(cfg, receipt, observed); err != nil {
		return sourceDeliveryRetryMaximum
	}
	return 0
}

func (outbox *sourceDeliveryOutbox) processCreationContinuationLocked(cfg appconfig.Config, rt *protectedCreationLinkRuntime, active *sourceDeliveryOutboxEntry) (bool, time.Duration) {
	plan := active.CreationContinuation
	j := outbox.productCreations
	if !plan.valid(active.Event.SnapshotContract) || j.state.NativeHead == nil {
		return true, sourceDeliveryRetryMaximum
	}
	for _, hold := range plan.EditHolds {
		record := j.state.Seen[hold.Code]
		if record == nil || record.EventID != hold.EventID || record.CatalogAnchor != "" || record.NativeWitness != nil || record.Witness.RecordHash != hold.FirstRowHash {
			return true, sourceDeliveryRetryMaximum
		}
	}
	prior := plan.Prior
	if plan.Cursor > 0 {
		prior = continuationIdentity(plan.Parts[plan.Cursor-1].Input)
	}
	// After a confirmed response, a process can crash between journal commit
	// and outbox cursor commit. Accept only the prior or that exact in-flight
	// identity and re-read its receipt; never leap ahead or write it again.
	current := j.state.NativeHead.Input
	if plan.Cursor == len(plan.Parts) {
		if current != prior && (current != plan.Final || active.Attempts == 0) {
			return true, sourceDeliveryRetryMaximum
		}
		return outbox.finishCreationContinuationLocked(cfg, rt, active)
	}
	part := plan.Parts[plan.Cursor]
	if current != prior && (current != continuationIdentity(part.Input) || active.Attempts == 0) {
		return true, sourceDeliveryRetryMaximum
	}
	event := updateout.Event{Type: "update", Contract: part.Input}
	delivery := cfg.SendUpdates
	delivery.Mode = "changes"
	anchor, selector := j.creationLinkAnchorForInput(part.Input)
	if anchor.StatusSelectorJSON == "" {
		prepared, err := outbox.reserveCreationLinkInputLocked(cfg, delivery, event, part.Input, part.LinkedBodySHA256)
		if err != nil {
			return true, sourceDeliveryRetryMaximum
		}
		selector = prepared.Selector
		anchor = j.state.CatalogAnchors[selector.CatalogInputBodySHA256]
	}
	if part.LinkedBodySHA256 != selector.CatalogInputBodySHA256 {
		return true, sourceDeliveryRetryMaximum
	}
	return outbox.processAnchoredCreationInputLocked(cfg, rt, active, part.Input, event, delivery, anchor, selector)
}

func continuationAcceptedProjection(head *sourceNativeCatalogHead, delta *canonical.Envelope) (*canonical.Envelope, error) {
	prior, ok := head.snapshot()
	if !ok {
		return nil, errSourceProductLifecycleScope
	}
	if head.Input == continuationIdentity(delta) {
		return prior, nil // journal committed but cursor did not
	}
	return canonical.ApplyAdditiveUpdate(prior, delta)
}

func (outbox *sourceDeliveryOutbox) advanceCreationContinuationLocked(active *sourceDeliveryOutboxEntry) time.Duration {
	plan := *active.CreationContinuation
	plan.Cursor++
	next := *active
	next.CreationContinuation = &plan
	next.Attempts, next.ProbeAttempts, next.State, next.OutcomeUnknown, next.FailureCode = 0, 0, "pending", false, ""
	next.ProtectedNextProbeAt = nil
	outbox.state.Active = &next
	if err := outbox.persistLocked(); err != nil {
		outbox.state.Active = active
		return outbox.retryDelay(active.ProbeAttempts)
	}
	return 0
}

func (outbox *sourceDeliveryOutbox) finishCreationContinuationLocked(cfg appconfig.Config, rt *protectedCreationLinkRuntime, active *sourceDeliveryOutboxEntry) (bool, time.Duration) {
	plan := active.CreationContinuation
	at, ok := continuationTime(plan.Final)
	if !ok {
		return true, sourceDeliveryRetryMaximum
	}
	complete, err := plan.finalProjection(active.Event.SnapshotContract, at)
	if err != nil || continuationIdentity(complete) != plan.Final {
		return true, sourceDeliveryRetryMaximum
	}
	ctx := outbox.nativeContext()
	if active.Attempts == 0 {
		data, err := updateout.EncodeProductSync(cfg.SendUpdates, updateout.Event{Type: "initial", Contract: complete})
		if err != nil || "sha256:"+lifecycleHash(data) != plan.FinalBodySHA256 {
			return true, sourceDeliveryRetryMaximum
		}
		active.Attempts, active.OutcomeUnknown, active.State = 1, true, "attempting"
		if err := outbox.persistLocked(); err != nil {
			return true, outbox.retryDelay(1)
		}
		outbox.protectedExchangeLocked(func() ([]byte, int, error) {
			return rt.write(ctx, cfg, data, creationLinkReceiptMaxBytes)
		})
		return true, 0
	}
	if wait, ready := outbox.reserveProtectedProbeLocked(active); !ready {
		return true, wait
	}
	_, _, err = outbox.protectedExchangeLocked(func() ([]byte, int, error) {
		_, err := rt.currentReceipt(ctx, cfg, plan.Final)
		return nil, 0, err
	})
	if err != nil || outbox.state.Active != active || outbox.state.DestinationKey != rt.destination {
		return true, outbox.retryDelay(active.ProbeAttempts)
	}
	journal := outbox.productCreations
	candidate := journal.state
	next, err := newNativeCatalogHead(complete, complete)
	if err != nil || !candidate.NativeHead.accepts(next) {
		return true, sourceDeliveryRetryMaximum
	}
	candidate.NativeHead = next
	if err := journal.persist(candidate); err != nil {
		return true, outbox.retryDelay(active.ProbeAttempts)
	}
	more, err := outbox.completeActiveLocked(*active, complete.Source)
	if err != nil {
		return true, outbox.retryDelay(active.ProbeAttempts)
	}
	return more, 0
}
