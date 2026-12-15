package server

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/atomicdeploy/patris-export/pkg/canonical"
)

func TestProtectedSourceTimelineSeparatesUnknownOfferAndProbe(t *testing.T) {
	path := filepath.Join(t.TempDir(), "outbox")
	_, q, cfg := sourceDeliveryOutboxTestServer(t, path)
	event := sourceDeliveryOutboxTestEvent(t, []canonical.Product{{ProductCode: "999001002", Name: "fixture"}})
	enqueueSourceDeliveryOutboxTestEvent(t, q, cfg, event)
	active := q.state.Active
	old := q.timelineView(active)
	if old["measured_offer_ms"] != nil {
		t.Fatal("invented historic duration")
	}
	now := time.Now().UTC()
	q.now = func() time.Time { return now }
	q.recordTimelineLocked(active, "offer_start", 0, "")
	now = now.Add(5 * time.Second)
	q.recordTimelineLocked(active, "offer_end", 503, "catalog_offer_digitalogic_pricing_sync_busy")
	now = now.Add(2 * time.Minute)
	q.recordTimelineLocked(active, "probe_start", 0, "")
	now = now.Add(23 * time.Millisecond)
	q.recordTimelineLocked(active, "probe_end", 503, "receipt_http_503")
	second := &sourceDeliveryOutbox{path: path}
	second.loadTimeline()
	got := second.timelineView(active)
	if got["measured_offer_ms"] != int64(5000) || got["measured_receipt_probe_ms"] != int64(23) {
		t.Fatal(got)
	}
	v := got["timeline"].(sourceDeliveryTimeline)
	if v.ProbeReason != "receipt_http_503" || v.OfferReason != "catalog_offer_digitalogic_pricing_sync_busy" {
		t.Fatal(v)
	}
}

func TestProtectedSourceQueueAggregateNoIdentifiers(t *testing.T) {
	now := time.Date(2026, 12, 15, 16, 0, 0, 0, time.UTC)
	box := &sourceDeliveryOutbox{now: func() time.Time { return now }, durableLegacyQueueReadOK: true}
	q := box.legacyQueueSnapshotLocked()
	if q["read_ok"] != true || q["depth"] != 0 || q["oldest_enqueued_at"].(*time.Time) != nil {
		t.Fatal(q)
	}
	box.state.Active = &sourceDeliveryOutboxEntry{QueuedAt: now.Add(-time.Hour)}
	box.state.Latest = &sourceDeliveryOutboxEntry{QueuedAt: now.Add(-time.Second)}
	q = box.legacyQueueSnapshotLocked()
	if q["read_ok"] != true || q["depth"] != 2 || !q["oldest_enqueued_at"].(*time.Time).Equal(now.Add(-time.Hour)) {
		t.Fatal(q)
	}
	box.durableLegacyQueueReadOK = false
	q = box.legacyQueueSnapshotLocked()
	if q["read_ok"] != false || q["depth"] != nil {
		t.Fatal(q)
	}
	box.durableLegacyQueueReadOK = true
	box.state.Latest.QueuedAt = time.Time{}
	q = box.legacyQueueSnapshotLocked()
	if q["read_ok"] != false || q["oldest_enqueued_at"] != nil || q["depth"] != nil {
		t.Fatal(q)
	}
}

func TestSourceDeliveryQueueSnapshotBeforeClockConfigured(t *testing.T) {
	outbox := &sourceDeliveryOutbox{}
	before := time.Now().UTC()
	snapshot := outbox.legacyQueueSnapshotLocked()
	after := time.Now().UTC()

	if snapshot["read_ok"] != false {
		t.Fatalf("uninitialized durable read must not be reported as verified: %#v", snapshot)
	}
	sampledAt, ok := snapshot["sampled_at"].(time.Time)
	if !ok || sampledAt.Before(before) || sampledAt.After(after) {
		t.Fatalf("status sample time is not a current observation: %#v", snapshot)
	}
	for _, key := range []string{"depth", "oldest_enqueued_at"} {
		if _, ok := snapshot[key]; ok {
			t.Fatalf("uninitialized status must not invent %s: %#v", key, snapshot)
		}
	}
}
