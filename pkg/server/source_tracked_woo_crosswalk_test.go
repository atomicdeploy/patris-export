package server

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/atomicdeploy/patris-export/pkg/canonical"
	"github.com/atomicdeploy/patris-export/pkg/recorddiff"
	"github.com/atomicdeploy/patris-export/pkg/recordpipe"
	"github.com/atomicdeploy/patris-export/pkg/updateout"
)

const trackedFixtureWooSecret = "synthetic-crosswalk-test-key-not-a-production-credential"

func TestTrackedWooCrosswalkBindsActualWireAndNativeAppliedReceipt(t *testing.T) {
	s, path, cfg, _, baselineAt := protectedRuntimeFixture(t, "https://owner.invalid")
	t.Setenv(sourceDeliveryOutboxTestSecretEnv, trackedFixtureWooSecret)
	t.Setenv(streamTestTokenEnv, streamTestToken)
	cfg.SendUpdates.LifecycleStream = &updateout.LifecycleStreamConfig{
		Enabled: true, ConsumerID: streamTestConsumer, TokenEnv: streamTestTokenEnv, NotifyTelegram: true,
		TrackUpdates: true, TrackWooEvidence: true,
	}
	cfg.Canonical.Pricing.Digitalogic.CommandWebSocketURL = "wss://owner.invalid/commands"
	baseCode := "102001011"
	rowCode := lifecycleFixtureCode
	clock := baselineAt.Add(-time.Second)
	project := func(title, unrelated string, stock int) *canonical.Envelope {
		t.Helper()
		clock = clock.Add(time.Second)
		opts := s.recordOptions()
		opts.GeneratedAt, opts.CatalogProvider = clock, localPatrisCaptureProvider{}
		rows := []map[string]interface{}{{"Code": baseCode, "Name": unrelated, "ANBAR1": 1}}
		if title != "" {
			rows = append(rows, map[string]interface{}{"Code": rowCode, "Name": title, "ANBAR1": stock})
		}
		result, err := recordpipe.BuildContext(t.Context(), rows, "kala.db", opts)
		if err != nil || result.Contract == nil || result.Contract.InputMode != canonical.InputModePatrisInputs {
			t.Fatalf("private native input fixture: %v", err)
		}
		return result.Contract
	}
	baseline := project("", "old unrelated row", 0)
	cfg.SendUpdates.CreationLink.Baseline = updateout.CreationLinkBaseline{
		EventID: baseline.EventID, Revision: baseline.Source.Revision, GeneratedAt: baseline.GeneratedAt,
	}
	if err := s.config.Replace(cfg); err != nil {
		t.Fatal(err)
	}
	open := func() *sourceDeliveryOutbox {
		t.Helper()
		o, err := newSourceDeliveryOutbox(s, path)
		if err != nil {
			t.Fatal(err)
		}
		o.state.DestinationKey = o.productCreations.lifecycle.native.destination
		return o
	}
	o := open()
	observeCreationStreamFixture(t, o, cfg, baseline, clock)
	first := project("original title", "old unrelated row", 1)
	if err := o.productCreations.observe(first, nil, clock); err != nil {
		t.Fatal(err)
	}
	observe := func(snapshot *canonical.Envelope, allow bool) {
		t.Helper()
		if _, err := o.productCreations.observeTrackedProducts(snapshot, clock, allow); err != nil {
			t.Fatal(err)
		}
	}
	observe(first, false)
	firstRaw, _, err := o.nextCreationStreamFrame()
	if err != nil || firstRaw == nil {
		t.Fatalf("first native creation fixture was not offered: %v", err)
	}
	original := o.productCreations.state.Seen[rowCode]
	parent := sourceTrackedProductParent{original.EventID, original.Delivery.EventSHA256}
	if err := o.acknowledgeCreationStream(sourceCreationStreamAck{sourceCreationStreamSchema, "ack", 1, parent.EventID, parent.EventSHA, lifecycleHash(firstRaw), "committed"}); err != nil {
		t.Fatal(err)
	}
	observe(project("visible change", "old unrelated row", 1), true)
	firstUpdate := o.productCreations.state.TrackedPending
	if firstUpdate == nil || firstUpdate.Revision.Parent != parent {
		t.Fatal("no durable visible update for original creation")
	}
	// This raw-only coalesced observation is newer than the already fixed
	// visible update and has no event ID while that frame is unacknowledged.
	latest := project("visible change", "old unrelated row", 2)
	observe(latest, true)
	queued := o.productCreations.state.Seen[rowCode].TrackedQueued
	if queued == nil || queued.factsSHA() != firstUpdate.Revision.Current.FactsSHA || queued.RecordHash == firstUpdate.Revision.RecordHash {
		t.Fatal("fixture did not create an authentic raw-only change")
	}
	actual := project("visible change", "changed unrelated row", 2)
	if actual.Source.Revision == queued.SourceRevision {
		t.Fatal("fixture failed to separate local capture and catalog revisions")
	}
	makeEntry := func(codes ...string) sourceDeliveryOutboxEntry {
		t.Helper()
		changes := &recorddiff.ChangeSet{KeyField: "product_code"}
		for _, code := range codes {
			changes.Added = append(changes.Added, map[string]interface{}{"product_code": code})
		}
		delta := canonical.ChangeEnvelope(actual, changes)
		event := updateout.Event{Type: "update", Source: "kala.db", KeyField: "product_code", Contract: delta, SnapshotContract: actual}
		entry, err := sourceDeliveryOutboxEntryForEvent(event, delta, clock, clock)
		if err != nil {
			t.Fatal(err)
		}
		return *entry
	}
	omitted := makeEntry(baseCode)
	o.state.Active = &omitted
	if o.prepareTrackedCatalogLocked(cfg, omitted) || o.productCreations.state.Seen[rowCode].TrackedCatalog != nil {
		t.Fatal("delta that omits the row treated its attached snapshot as wire proof")
	}
	entry := makeEntry(baseCode, rowCode)
	if o.prepareTrackedCatalogLocked(cfg, entry) {
		t.Fatal("wire body outside the current active slot was accepted")
	}
	o.state.Active = &entry
	modified := entry
	corrupt := *entry.Event.Contract
	corrupt.Products = append([]canonical.Product(nil), corrupt.Products...)
	corrupt.Products[0].Name = "tampered payload while retaining the same event ID"
	modified.Event.Contract = &corrupt
	if o.prepareTrackedCatalogLocked(cfg, modified) || o.productCreations.state.Seen[rowCode].TrackedCatalog != nil {
		t.Fatal("wire row change was accepted under an unchanged catalog event ID")
	}
	if !o.prepareTrackedCatalogLocked(cfg, entry) {
		t.Fatal("actual selected delta did not bind the queued local observation")
	}
	wire, err := updateout.EncodeProductSync(cfg.SendUpdates, entry.Event)
	if err != nil {
		t.Fatal(err)
	}
	o = open()
	o.state.Active = &entry
	binding := o.productCreations.state.Seen[rowCode].TrackedCatalog
	if binding == nil || binding.sourceTrackedCatalogCapture != queued.catalogCapture() ||
		binding.CatalogRevision != actual.Source.Revision || binding.WireSHA != "sha256:"+lifecycleHash(wire) {
		t.Fatal("exact attempt pin did not survive process reopen")
	}
	noSeal := func() {
		t.Helper()
		if _, ok := o.trackedWooCrosswalkLocked(cfg, rowCode); ok {
			t.Fatal("unproved, obsolete or unpublished update issued a crosswalk")
		}
	}
	noSeal()
	input := sourceDeliveryEntryContract(&entry)
	applied := sourceDeliveryReceiptProbe{Schema: sourceDeliveryReceiptSchema, Status: sourceDeliveryReceiptApplied,
		EventID: input.EventID, GeneratedAt: input.GeneratedAt, Source: input.Source, ObservedAt: clock.Add(time.Second).Format(time.RFC3339Nano)}
	o.applyTrackedCatalogReceiptLocked(entry, applied)
	if o.productCreations.state.Seen[rowCode].TrackedCatalog.AppliedObservedAt != "" {
		t.Fatal("receipt alone replaced missing current overall custody")
	}
	if err := o.retainNativeCatalogHeadLocked(entry, true); err != nil {
		t.Fatal(err)
	}
	for _, invalid := range []sourceDeliveryReceiptProbe{
		{},
		{Schema: applied.Schema, Status: sourceDeliveryReceiptPending, EventID: applied.EventID, GeneratedAt: applied.GeneratedAt, Source: applied.Source, ObservedAt: applied.ObservedAt},
		{Schema: applied.Schema, Status: sourceDeliveryReceiptSuperseded, EventID: applied.EventID, GeneratedAt: applied.GeneratedAt, Source: applied.Source, ObservedAt: applied.ObservedAt},
		{Schema: applied.Schema, Status: applied.Status, EventID: omitted.TransmittedContract.EventID, GeneratedAt: applied.GeneratedAt, Source: applied.Source, ObservedAt: applied.ObservedAt},
		{Schema: applied.Schema, Status: applied.Status, EventID: applied.EventID, GeneratedAt: applied.GeneratedAt, Source: applied.Source, ObservedAt: applied.ObservedAt, DeferredProducts: 1},
		{Schema: applied.Schema, Status: applied.Status, EventID: applied.EventID, GeneratedAt: applied.GeneratedAt, Source: canonical.Source{ID: input.Source.ID, Dataset: input.Source.Dataset, Revision: latest.Source.Revision}, ObservedAt: applied.ObservedAt},
	} {
		o.applyTrackedCatalogReceiptLocked(entry, invalid)
		if o.productCreations.state.Seen[rowCode].TrackedCatalog.AppliedObservedAt != "" {
			t.Fatal("non-applied, unrelated, deferred or projected receipt sealed the catalog")
		}
	}
	o.applyTrackedCatalogReceiptLocked(entry, applied)
	o = open()
	if got := o.productCreations.state.Seen[rowCode].TrackedCatalog.AppliedObservedAt; got != applied.ObservedAt {
		t.Fatal("typed applied receipt was not durably retained")
	}
	noSeal() // already received Woo evidence does not grant authority before exact tracked ACK
	ackUpdate := func() (*sourceTrackedProductPending, []byte) {
		t.Helper()
		p := o.productCreations.state.TrackedPending
		raw, statusOnly, err := o.nextCreationStreamFrame()
		if err != nil || p == nil || statusOnly || string(raw) != string(p.Frame) {
			t.Fatal("fixture update was not offered on existing cursor")
		}
		if err := o.acknowledgeCreationStream(p.ack()); err != nil {
			t.Fatal(err)
		}
		return p, raw
	}
	_, predecessorRaw := ackUpdate() // original visible update cannot borrow receipt from the coalesced, exact row
	noSeal()
	actualUpdate, actualRaw := ackUpdate()
	o = open()
	seal, ok := o.trackedWooCrosswalkLocked(cfg, rowCode)
	if !ok {
		t.Fatal("acknowledged raw-only next revision lost original exact catalog proof")
	}
	var proof trackedWooCrosswalkPayload
	if seal.Schema != trackedWooAdmissionSchema || json.Unmarshal(seal.Payload, &proof) != nil ||
		proof.Schema != trackedWooCrosswalkSchema || proof.Parent != parent || proof.Update.EventID != actualUpdate.Revision.EventID ||
		proof.Update.EventSHA != actualUpdate.ack().EventSHA || proof.Update.SourceRevision == proof.Catalog.SourceRevision ||
		proof.Capture.FactsSHA != firstUpdate.Revision.Current.FactsSHA || proof.Update.RecordHash != proof.RowHash ||
		proof.Source.Code != "000002345" || proof.Catalog.EventID != input.EventID || proof.Receipt != applied ||
		proof.WireSHA != "sha256:"+lifecycleHash(wire) {
		t.Fatal("crosswalk altered original IDs, exact raw catalog identity or typed receipt")
	}
	checkMAC := func(raw []byte, key string) bool {
		want := hmac.New(sha256.New, []byte(key))
		_, _ = want.Write([]byte("patris.tracked-woo-crosswalk-admission.v1\x00"))
		_, _ = want.Write(raw)
		b, err := hex.DecodeString(seal.MAC)
		return err == nil && hmac.Equal(want.Sum(nil), b)
	}
	if !checkMAC(seal.Payload, trackedFixtureWooSecret) || checkMAC(append([]byte(" "), seal.Payload...), trackedFixtureWooSecret) ||
		checkMAC(seal.Payload, strings.Repeat("x", 40)) {
		t.Fatal("HMAC did not bind the authenticated exact bytes")
	}
	beforeStale := o.productCreations.state
	if path := os.Getenv("PATRIS_EXPORT_TRACKED_WOO_CROSSWALK_FIXTURE"); path != "" {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		if err := json.NewEncoder(f).Encode(seal); err != nil {
			t.Fatal(err)
		}
	}
	if path := os.Getenv("PATRIS_EXPORT_TRACKED_WOO_CROSSWALK_WIRE"); path != "" {
		// Pin this run to the already delivered signed fixture, then export
		// the bytes as actually offered by the stream. Do not re-marshal the
		// creation/update frames or skip the cursor-2 predecessor of cursor 3.
		expectedPath := os.Getenv("PATRIS_EXPECT_TRACKED_WOO_CROSSWALK_FIXTURE")
		expected, err := os.ReadFile(expectedPath)
		if err != nil {
			t.Fatal(err)
		}
		emitted, err := json.Marshal(seal)
		if err != nil || !bytes.Equal(append(emitted, '\n'), expected) {
			t.Fatal("wire export did not produce the frozen crosswalk bytes")
		}
		type frame struct {
			Label string `json:"label"`
			SHA   string `json:"sha256"`
			Raw   []byte `json:"raw_base64"`
		}
		file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			t.Fatal(err)
		}
		defer file.Close()
		if err := json.NewEncoder(file).Encode([]frame{
			{"creation", lifecycleHash(firstRaw), firstRaw},
			{"previous_update", lifecycleHash(predecessorRaw), predecessorRaw},
			{"proof_update", lifecycleHash(actualRaw), actualRaw},
		}); err != nil {
			t.Fatal(err)
		}
	}
	newerCatalog := project("visible change", "another unrelated catalog edit", 2)
	newer := sourceSnapshotEvent(recordpipe.Result{Contract: newerCatalog}, "kala.db", clock)
	newerEntry, err := sourceDeliveryOutboxEntryForEvent(newer, newerCatalog, clock, clock)
	if err != nil {
		t.Fatal(err)
	}
	if err := o.retainNativeCatalogHeadLocked(*newerEntry, true); err != nil {
		t.Fatal(err)
	}
	noSeal() // even the exact same row cannot borrow an old commit after the raw catalog head changes
	o.state.Active = newerEntry
	if !o.prepareTrackedCatalogLocked(cfg, *newerEntry) {
		t.Fatal("fresh catalog fixture did not actually transmit the same tracked row")
	}
	newerInput := sourceDeliveryEntryContract(newerEntry)
	o.applyTrackedCatalogReceiptLocked(*newerEntry, sourceDeliveryReceiptProbe{
		Schema: sourceDeliveryReceiptSchema, Status: sourceDeliveryReceiptApplied,
		EventID: newerInput.EventID, GeneratedAt: newerInput.GeneratedAt, Source: newerInput.Source,
		ObservedAt: clock.Add(time.Second).Format(time.RFC3339Nano),
	})
	o.state.Active = nil
	if _, ok := o.trackedWooCrosswalkLocked(cfg, rowCode); !ok {
		t.Fatal("fixture did not bind the same tracked update to a newer independently applied catalog")
	}
	sameUpdateNewCatalog := o.productCreations.state
	observe(project("next visible change", "changed unrelated row", 2), true)
	noSeal() // unchanged old receipt cannot clear the new visible revision
	exerciseTrackedWooCustody(t, s, cfg, beforeStale, sameUpdateNewCatalog, applied, rowCode, seal)
}
