package server

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/atomicdeploy/patris-export/pkg/canonical"
	"github.com/atomicdeploy/patris-export/pkg/recordpipe"
)

func TestCreationEditHoldWorkerAdvancesUnrelatedCatalogAfterRestart(t *testing.T) {
	for _, includeNew := range []bool{false, true} {
		name := "ordinary only"
		if includeNew {
			name = "protected untouched new Code before final"
		}
		t.Run(name, func(t *testing.T) { runLocalCreationEditHold(t, includeNew) })
	}
}

func runLocalCreationEditHold(t *testing.T, includeNew bool) {
	const edited, removed, stable = "000002345", "000002346", "000002347"
	remote := &creationContinuationLocalReceiver{t: t, staged: make(map[string]sourceCreationWitnessSelector), links: make(map[string]sourceCreationLinkReceipt), writes: make(map[string]int)}
	receiver := httptest.NewTLSServer(remote)
	defer receiver.Close()
	s, path, cfg, baseline, start := protectedRuntimeFixture(t, receiver.URL)
	remote.current, remote.last, remote.observedAt = baseline, continuationIdentity(baseline), start.Format(time.RFC3339Nano)
	now := start
	open := func() *sourceDeliveryOutbox {
		t.Helper()
		o, err := newSourceDeliveryOutbox(s, path)
		if err != nil {
			t.Fatal(err)
		}
		o.productCreations.lifecycle.native.client = receiver.Client()
		o.now = func() time.Time { return now }
		return o
	}
	o := open()
	observe := func(snapshot *canonical.Envelope, at time.Time) {
		t.Helper()
		if err := o.enqueueWithObservation(cfg, sourceSnapshotEvent(recordpipe.Result{Contract: snapshot}, "kala.db", at), at, at, true); err != nil {
			t.Fatal(err)
		}
	}
	observe(baseline, start)
	at := start.Add(time.Second)
	observe(ackSnapshotAt(t, []canonical.Product{{ProductCode: "100001987"}, {ProductCode: edited, Name: "Never send original stale stock"}, {ProductCode: removed, Name: "New then deleted"}}, cfg.Canonical.SourceID, at), at)
	at = at.Add(time.Second)
	rows := []canonical.Product{{ProductCode: "100001987", Name: "ordinary unrelated change"}, {ProductCode: edited, Name: "changed before cutoff"}}
	wantedNew := 0
	if includeNew {
		rows = append(rows, canonical.Product{ProductCode: stable, Name: "Unchanged first row"})
		wantedNew++
	}
	snapshot := ackSnapshotAt(t, rows, cfg.Canonical.SourceID, at)
	observe(snapshot, at)
	if o.state.Latest == nil || o.state.Active.Attempts != 0 {
		t.Fatal("fixture did not retain an unattempted older observation and the actual later one")
	}
	originalEdited := o.productCreations.state.Seen[edited].EventID
	originalRemoved := o.productCreations.state.Seen[removed].EventID
	for i := 0; i < 20 && o.state.Active != nil; i++ {
		o.processOnce()
		if o.state.Active != nil && (o.state.Active.OutcomeUnknown || i == 0) {
			o = open()
		}
		now = now.Add(sourceDeliveryRetryMaximum)
	}
	remote.mu.Lock()
	defer remote.mu.Unlock()
	if o.state.Active != nil || o.state.Latest != nil || remote.witnessCount != wantedNew || remote.partCount != wantedNew || remote.finalCount != 1 || remote.finalGlobalReads != 2 ||
		o.productCreations.state.Seen[edited].CatalogAnchor != "" || o.productCreations.state.Seen[removed].CatalogAnchor != "" ||
		o.productCreations.state.Seen[edited].EventID != originalEdited || o.productCreations.state.Seen[removed].EventID != originalRemoved ||
		remote.staged[originalEdited].EventID != "" || remote.staged[originalRemoved].EventID != "" ||
		strings.Join(remote.current.QuarantinedCodes, ",") != edited+","+removed || len(remote.current.Products) != 1+wantedNew ||
		remote.current.Products[len(remote.current.Products)-1].Name != "ordinary unrelated change" {
		t.Fatalf("unrelated progress used stale first rows, lost authority, or stalled: active=%t held=%v", o.state.Active != nil, remote.current.QuarantinedCodes)
	}
}

func TestCreationEditHoldRetainsPrivateProofAndProjectsUnrelatedRows(t *testing.T) {
	const edited, removed, stable = "000002345", "000002346", "000002347"
	s, path, cfg, baseline, start := protectedRuntimeFixture(t, "https://owner.invalid")
	o, err := newSourceDeliveryOutbox(s, path)
	if err != nil {
		t.Fatal(err)
	}
	observe := func(snapshot *canonical.Envelope, at time.Time) {
		t.Helper()
		if err := o.enqueueWithObservation(cfg, sourceSnapshotEvent(recordpipe.Result{Contract: snapshot}, "kala.db", at), at, at, true); err != nil {
			t.Fatal(err)
		}
	}
	observe(baseline, start)
	at := start.Add(time.Second)
	first := ackSnapshotAt(t, []canonical.Product{{ProductCode: "100001987"}, {ProductCode: edited, Name: "Original first row"}, {ProductCode: removed, Name: "Deleted later"}}, cfg.Canonical.SourceID, at)
	observe(first, at)
	immutable := o.productCreations.state.Seen[edited]
	originalBody, _ := json.Marshal(immutable)
	raw, ok := immutable.Witness.privateFirstRecord(edited)
	linked, _ := json.Marshal(sourceCreationLinkForRecord(edited, immutable))
	if !ok || raw.Name != "Original first row" || raw.RecordHash != immutable.Witness.RecordHash || strings.Contains(string(linked), "private_first_row") ||
		strings.Contains(string(linked), "warehouse_stock") || strings.Contains(string(immutable.Delivery.EventBytes), "private_first_row") {
		t.Fatal("first row is unavailable or escaped onto the lifecycle wire")
	}
	at = at.Add(time.Second)
	replacement := ackSnapshotAt(t, []canonical.Product{{ProductCode: "100001987", Name: "updated unrelated row"}, {ProductCode: edited, Name: "Edited later"}, {ProductCode: stable, Name: "unaffected new row"}}, cfg.Canonical.SourceID, at)
	observe(replacement, at)
	o, err = newSourceDeliveryOutbox(s, path)
	if err != nil {
		t.Fatal(err)
	}
	retained, _ := json.Marshal(o.productCreations.state.Seen[edited])
	if string(retained) != string(originalBody) {
		t.Fatal("coalescing or restart changed original event or private proof")
	}
	candidate, err := prepareUnanchoredCreationProjection(o.productCreations.state, replacement)
	projected, holds := candidate.Snapshot, candidate.Holds
	if err != nil || len(holds) != 2 || holds[0].Code != edited || holds[0].LatestRowHash == "" || holds[0].LatestRowHash == holds[0].FirstRowHash ||
		holds[1].Code != removed || holds[1].LatestRowHash != "" {
		t.Fatalf("edited and deleted first rows were not separated exactly: %v", err)
	}
	if canonical.ValidateEnvelopeIdentity(projected) != nil || projected.EventID == replacement.EventID || projected.Source.Revision == replacement.Source.Revision ||
		len(projected.Products) != 2 || projected.Products[0].ProductCode != stable || projected.Products[1].Name != "updated unrelated row" ||
		len(projected.DeletedCodes) != 0 || len(replacement.Products) != 3 || sourceDeliveryEntryID(o.state.Latest) != replacement.EventID || o.state.Active.Attempts != 0 {
		t.Fatal("candidate lost unrelated data, manufactured tombstones or mutated the live slot")
	}
	if got := strings.Join(projected.QuarantinedCodes, ","); got != edited+","+removed {
		t.Fatalf("quarantine must include exact unresolved Codes: %q", got)
	}
	if strings.Join(candidate.RequiresCreation, ",") != stable || candidate.ordinarySnapshot() != nil {
		t.Fatal("an untouched genuine Code could be materialized without its native marker")
	}
	withoutStable := ackSnapshotAt(t, []canonical.Product{{ProductCode: "100001987", Name: "next unrelated edit"}, {ProductCode: edited, Name: "Edited later"}}, cfg.Canonical.SourceID, at.Add(time.Second))
	ordinaryCandidate, err := prepareUnanchoredCreationProjection(o.productCreations.state, withoutStable)
	ordinary := ordinaryCandidate.ordinarySnapshot()
	if err != nil || ordinary == nil || len(ordinaryCandidate.Holds) != 3 || len(ordinary.Products) != 1 || ordinary.Products[0].Name != "next unrelated edit" {
		t.Fatalf("unrelated progress candidate was unable to hold all unresolved Codes: %v", err)
	}
	if _, err := o.reserveCreationLinkCatalog(); err != nil {
		t.Fatal(err)
	}
	if anchored, err := prepareUnanchoredCreationProjection(o.productCreations.state, first); err == nil || anchored.ordinarySnapshot() != nil {
		t.Fatal("an exact unchanged row with a reserved marker obtained ordinary authorization")
	}
	// An older private record cannot obtain a first witness from the later row.
	older := *immutable.Witness
	older.PrivateRowJSON, older.PrivateRowSHA = "", ""
	if !older.valid() {
		t.Fatal("compatibility failed on a prior row without private evidence")
	}
	if _, ok := older.privateFirstRecord(edited); ok {
		t.Fatal("projection used absent original evidence")
	}
}
