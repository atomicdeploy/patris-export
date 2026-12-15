package server

import (
	"encoding/json"
	"net/http"
	"os"
	"time"
)

// Versioned sibling: old binaries reject unknown outbox fields. Diagnostics
// never authorize another operation or block an existing delivery.
type sourceDeliveryTimeline struct {
	OfferElapsedMs *int64     `json:"offer_elapsed_ms,omitempty"`
	ProbeElapsedMs *int64     `json:"probe_elapsed_ms,omitempty"`
	OperationID    string     `json:"operation_id"`
	ExportedAt     string     `json:"exported_at,omitempty"`
	ObservedAt     *time.Time `json:"observed_at,omitempty"`
	QueuedAt       time.Time  `json:"queued_at"`
	OfferStart     *time.Time `json:"offer_started_at,omitempty"`
	OfferEnd       *time.Time `json:"offer_ended_at,omitempty"`
	OfferHTTP      int        `json:"offer_http_status,omitempty"`
	OfferReason    string     `json:"offer_reason,omitempty"`
	ProbeStart     *time.Time `json:"probe_started_at,omitempty"`
	ProbeEnd       *time.Time `json:"probe_ended_at,omitempty"`
	ProbeHTTP      int        `json:"probe_http_status,omitempty"`
	ProbeReason    string     `json:"probe_reason,omitempty"`
}

func (outbox *sourceDeliveryOutbox) diagnosticPath() string { return outbox.path + ".timeline-v1.json" }
func (outbox *sourceDeliveryOutbox) loadTimeline() {
	p := outbox.diagnosticPath()
	st, err := os.Lstat(p)
	if err != nil || !st.Mode().IsRegular() || st.Size() > 131072 {
		return
	}
	raw, err := os.ReadFile(p)
	if err != nil {
		return
	}
	var history map[string]sourceDeliveryTimeline
	if json.Unmarshal(raw, &history) != nil || len(history) > 32 {
		return
	}
	for k, t := range history {
		if !validDiscoveryDigest(k) || t.OperationID != k {
			return
		}
	}
	outbox.timeline = history
}
func (outbox *sourceDeliveryOutbox) recordTimelineLocked(entry *sourceDeliveryOutboxEntry, stage string, code int, reason string) {
	if outbox.path == "" || entry == nil {
		return
	}
	contract := sourceDeliveryEntryContract(entry)
	if contract == nil || !validDiscoveryDigest(contract.EventID) {
		return
	}
	if outbox.timeline == nil {
		outbox.timeline = map[string]sourceDeliveryTimeline{}
	}
	key := contract.EventID
	t := outbox.timeline[key]
	if t.OperationID == "" {
		t = sourceDeliveryTimeline{OperationID: key, ExportedAt: contract.GeneratedAt, QueuedAt: entry.QueuedAt}
		if !entry.SourceObservedAt.IsZero() {
			at := entry.SourceObservedAt.UTC()
			t.ObservedAt = &at
		}
	}
	// No fallback from queued/export time to authored/attempt clocks.
	clock := outbox.now()
	now := clock.UTC()
	if outbox.timelineClocks == nil {
		outbox.timelineClocks = map[string]time.Time{}
	}
	mark := func(kind string) { outbox.timelineClocks[key+":"+kind] = clock }
	elapsed := func(kind string) *int64 {
		k := key + ":" + kind
		before, ok := outbox.timelineClocks[k]
		if !ok {
			return nil
		}
		delete(outbox.timelineClocks, k)
		d := clock.Sub(before).Milliseconds()
		if d < 0 {
			return nil
		}
		return &d
	}
	if code < 100 || code > 599 {
		code = 0
	}
	reason = safeOutboxFailureCode(reason, "")
	switch stage {
	case "offer_start":
		mark("offer")
		t.OfferElapsedMs = nil
		t.OfferStart = &now
		t.OfferEnd = nil
		t.OfferHTTP = 0
		t.OfferReason = ""
	case "offer_end":
		t.OfferElapsedMs = elapsed("offer")
		if t.OfferStart != nil {
			t.OfferEnd = &now
			t.OfferHTTP = code
			t.OfferReason = reason
		}
	case "probe_start":
		mark("probe")
		t.ProbeElapsedMs = nil
		t.ProbeStart = &now
		t.ProbeEnd = nil
		t.ProbeHTTP = 0
		t.ProbeReason = ""
	case "probe_end":
		t.ProbeElapsedMs = elapsed("probe")
		if t.ProbeStart != nil {
			t.ProbeEnd = &now
			t.ProbeHTTP = code
			t.ProbeReason = reason
		}
	}
	outbox.timeline[key] = t
	if len(outbox.timeline) > 32 {
		var oldestKey string
		var oldest time.Time
		for k, v := range outbox.timeline {
			if k != key && (oldestKey == "" || v.QueuedAt.Before(oldest)) {
				oldestKey, oldest = k, v.QueuedAt
			}
		}
		delete(outbox.timeline, oldestKey)
		delete(outbox.timelineClocks, oldestKey+":offer")
		delete(outbox.timelineClocks, oldestKey+":probe")
	}
	_ = persistSourceDeliveryState(outbox.diagnosticPath(), ".source-outbox-timeline-*.tmp", outbox.timeline, 131072, errSourceDeliveryOutbox)
}
func (outbox *sourceDeliveryOutbox) timelineView(entry *sourceDeliveryOutboxEntry) map[string]any {
	if entry == nil {
		return nil
	}
	contract := sourceDeliveryEntryContract(entry)
	if contract == nil {
		return nil
	}
	t, ok := outbox.timeline[contract.EventID]
	if !ok {
		t = sourceDeliveryTimeline{OperationID: contract.EventID, ExportedAt: contract.GeneratedAt, QueuedAt: entry.QueuedAt}
	}
	next := "queued_offer"
	if entry.OutcomeUnknown {
		next = "read_exact_receipt"
	}
	result := map[string]any{"timeline": t, "next_action": next}
	if entry.ProtectedNextProbeAt != nil {
		result["next_receipt_probe_at"] = entry.ProtectedNextProbeAt
	}
	if t.OfferElapsedMs != nil {
		result["measured_offer_ms"] = *t.OfferElapsedMs
	}
	if t.ProbeElapsedMs != nil {
		result["measured_receipt_probe_ms"] = *t.ProbeElapsedMs
	}
	return result
}
func receiptDiagnosticReason(status int, decoded bool) string {
	if status == http.StatusOK && decoded {
		return "receipt_verified"
	}
	if status == http.StatusServiceUnavailable {
		return "receipt_http_503"
	}
	if status == 0 {
		return "receipt_transport_unavailable"
	}
	return "receipt_unverified"
}

// Same mutex as both legacy durable slots; fresh wall-clock evidence, no
// product identity. This is intentionally not an invoice, PHP or fast queue.
func (outbox *sourceDeliveryOutbox) legacyQueueSnapshotLocked() map[string]any {
	// This status path can be called for a zero-value or disabled outbox.
	now := time.Now().UTC()
	if outbox.now != nil {
		now = outbox.now().UTC()
	}
	exact := outbox.durableLegacyQueueReadOK
	depth := 0
	var oldest *time.Time
	for _, entry := range []*sourceDeliveryOutboxEntry{outbox.state.Active, outbox.state.Latest} {
		if entry == nil {
			continue
		}
		depth++
		q := entry.QueuedAt.UTC()
		if q.IsZero() || q.After(now) {
			exact = false
			continue
		}
		if oldest == nil || q.Before(*oldest) {
			oldest = &q
		}
	}
	result := map[string]any{"read_ok": exact, "sampled_at": now}
	if exact {
		result["depth"] = depth
		result["oldest_enqueued_at"] = oldest
	}
	return result
}
