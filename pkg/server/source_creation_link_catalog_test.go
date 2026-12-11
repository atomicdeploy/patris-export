package server

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/atomicdeploy/patris-export/pkg/canonical"
	"github.com/atomicdeploy/patris-export/pkg/recordpipe"
	"github.com/atomicdeploy/patris-export/pkg/updateout"
)

func fixtureCreationLinkCatalog(t *testing.T) (*sourceDeliveryOutbox, *time.Time) {
	t.Helper()
	return lifecycleFixture(t, &sourceLifecycleBinding{scope: "fixture-wp", creationLink: func(context.Context, sourceLifecycleOperation, []byte, sourceCreationLinkAdmission) (sourceLifecycleReply, error) {
		t.Fatal("an offline catalog preparation invoked a transport")
		return sourceLifecycleReply{}, nil
	}})
}

func fixtureCreationLinkFrame(t *testing.T, prepared preparedCreationLinkCatalog) creationLinkCatalogFrame {
	t.Helper()
	var wrapper creationLinkCatalogWrapper
	if json.Unmarshal([]byte(prepared.Selector.CreationLink), &wrapper) != nil || wrapper.Schema != "patris.product-creation-link.v1" {
		t.Fatal("missing opaque typed frame")
	}
	raw, err := base64.StdEncoding.DecodeString(wrapper.FrameBase64)
	if err != nil || lifecycleHash(raw) != wrapper.FrameSHA256 {
		t.Fatal("incorrect raw frame hash")
	}
	var frame creationLinkCatalogFrame
	if json.Unmarshal(raw, &frame) != nil || frame.Schema != "patris.product-creation-link.frame.v1" {
		t.Fatal("incorrect frame schema")
	}
	return frame
}

func TestCreationLinkCatalogFreezesWireBytesAndDistinctRevisions(t *testing.T) {
	o, now := fixtureCreationLinkCatalog(t)
	journal := o.productCreations
	first := journal.state.Seen[lifecycleFixtureCode]
	originalBytes := bytes.Clone(first.Delivery.EventBytes)
	cfg := o.server.Config().SendUpdates
	*now = now.Add(time.Second)
	latest := ackSnapshotAt(t, []canonical.Product{{ProductCode: "100001987", Name: "برد<&>\u2028\u2029"}, {ProductCode: lifecycleFixtureCode}}, journal.state.SourceID, *now)
	meta := canonical.JSONExtensions{"origin_hint": json.RawMessage(`"fixture"`)}
	latest.Source.Extensions = &meta
	event := sourceSnapshotEvent(recordpipe.Result{Contract: latest}, "kala.db", now.Add(-time.Millisecond))
	prepared, err := prepareCreationLinkCatalog(cfg, event, journal.state)
	if err != nil || prepared.Framed != 1 || prepared.Required != 1 {
		t.Fatalf("failed to bind exact row across a coalesced revision: %v", err)
	}
	frame := fixtureCreationLinkFrame(t, prepared)
	item := frame.Items[0]
	if item.Capture.SourceRevision == frame.Catalog.Revision || item.Capture.SnapshotID == frame.Catalog.EventID || item.RecordHash != first.Witness.RecordHash || !bytes.Equal(item.Event.EventBytes, originalBytes) {
		t.Fatal("creation capture is not the exact old witness, independent of the catalog anchor")
	}
	var body struct {
		CreationLink string           `json:"creation_link"`
		EventID      string           `json:"event_id"`
		Source       canonical.Source `json:"source"`
	}
	if !bytes.HasSuffix(prepared.Body, []byte("\n")) || json.Unmarshal(prepared.Body, &body) != nil || body.CreationLink != prepared.Selector.CreationLink ||
		bytes.Contains(prepared.Body, []byte(`"creation_link_v1":`)) || body.EventID != frame.Catalog.EventID ||
		prepared.Selector.CatalogInputBodySHA256 != "sha256:"+lifecycleHash(prepared.Body) || latest.Extensions != nil {
		t.Fatal("exact prepared wire body, selector, or ordinary projection changed")
	}
	if body.Source.Extensions == nil || string((*body.Source.Extensions)["origin_hint"]) != `"fixture"` {
		t.Fatal("typed encoding changed provider metadata in the catalog wire body")
	}
	for _, alias := range []string{"creation_link", "creation_link_v1"} {
		clone := *latest
		injected := canonical.JSONExtensions{alias: json.RawMessage(`"untrusted"`)}
		clone.Extensions = &injected
		badEvent := sourceSnapshotEvent(recordpipe.Result{Contract: &clone}, "kala.db", now.Add(-time.Millisecond))
		if _, err := updateout.EncodeProductSyncWithCreationLink(cfg, badEvent, prepared.Selector.CreationLink); err == nil {
			t.Fatalf("sender allowed preexisting %s to interfere with the owned field", alias)
		}
	}
	status, err := prepared.Selector.marshalStatus()
	var selector creationLinkCatalogSelector
	if err != nil || json.Unmarshal(status, &selector) != nil || selector.CreationLink != body.CreationLink || selector.EventID != body.EventID ||
		selector.CatalogInputBodySHA256 != prepared.Selector.CatalogInputBodySHA256 || !selector.Source.SameIdentity(latest.Source) ||
		selector.Source.Extensions != nil || selector.GeneratedAt != latest.GeneratedAt {
		t.Fatal("status did not retain the sent body hash and exact input tuple")
	}
	*now = now.Add(time.Second)
	edited := ackSnapshotAt(t, []canonical.Product{{ProductCode: lifecycleFixtureCode, Name: "edited itself"}}, journal.state.SourceID, *now)
	editedEvent := sourceSnapshotEvent(recordpipe.Result{Contract: edited}, "kala.db", now.Add(-time.Millisecond))
	editedBody, err := prepareCreationLinkCatalog(cfg, editedEvent, journal.state)
	if err != nil || editedBody.Framed != 0 || editedBody.Required != 1 || fixtureCreationLinkFrame(t, editedBody).Coverage.RequiredBase64 != "AQ==" {
		t.Fatalf("changed row should remain held, not mint a different creation: %v", err)
	}
}

func TestCreationLinkHistoricalReservationCannotStartNewAdmission(t *testing.T) {
	o, _ := fixtureCreationLinkCatalog(t)
	p := fixtureReserveCreationLink(t, o)
	anchor := o.productCreations.state.CatalogAnchors[p.Selector.CatalogInputBodySHA256]
	// Generate only a fixture representing a snapshot already reserved by
	// the previous encoder; no historical production bytes are modified.
	oldBody := bytes.Replace(p.Body, []byte(`"creation_link":`), []byte(`"creation_link_v1":`), 1)
	oldDigest := "sha256:" + lifecycleHash(oldBody)
	anchor.StatusSelectorJSON = strings.Replace(anchor.StatusSelectorJSON, `"creation_link":`, `"creation_link_v1":`, 1)
	anchor.StatusSelectorJSON = strings.Replace(anchor.StatusSelectorJSON, p.Selector.CatalogInputBodySHA256, oldDigest, 1)
	selector, ok := anchor.selector()
	if !ok || !selector.legacy() || selector.CatalogInputBodySHA256 != oldDigest {
		t.Fatal("legacy quarantined admission could not be inspected")
	}
	active := o.state.Active
	cfg := o.server.Config()
	runtime := &protectedCreationLinkRuntime{destination: anchor.DestinationKey}
	pending, delay := o.processAnchoredCreationInputLocked(cfg, runtime, active,
		sourceDeliveryEntryContract(active), active.Event, cfg.SendUpdates, anchor, selector)
	if !pending || delay != sourceDeliveryRetryMaximum || active.Attempts != 0 || active.OutcomeUnknown {
		t.Fatal("a never-sent legacy reservation became a new write or lost its pending custody")
	}
}

func TestCreationLinkCatalogNinthRequiredRowRemainsHeld(t *testing.T) {
	o, now := fixtureCreationLinkCatalog(t)
	journal := o.productCreations
	*now = now.Add(time.Second)
	products := []canonical.Product{{ProductCode: lifecycleFixtureCode}}
	for i := 0; i < 8; i++ {
		products = append(products, canonical.Product{ProductCode: fmt.Sprintf("20000100%d", i)})
	}
	snapshot := ackSnapshotAt(t, products, journal.state.SourceID, *now)
	if err := journal.observeAt(snapshot, nil, now.Add(-time.Millisecond), *now); err != nil {
		t.Fatal(err)
	}
	cfg := o.server.Config().SendUpdates
	event := sourceSnapshotEvent(recordpipe.Result{Contract: snapshot}, "kala.db", now.Add(-time.Millisecond))
	prepared, err := prepareCreationLinkCatalog(cfg, event, journal.state)
	if err != nil || prepared.Framed != 8 || prepared.Required != 9 || fixtureCreationLinkFrame(t, prepared).Coverage.RequiredBase64 != "/wE=" {
		t.Fatalf("overflow removed a required row from the committed bitmap: %v", err)
	}
	if err := o.enqueue(o.server.Config(), event, *now, *now); err != nil {
		t.Fatal(err)
	}
	o.mu.Lock()
	baseline := *o.state.Active
	_, err = o.completeActiveLocked(baseline, sourceDeliveryEntryContract(&baseline).Source)
	o.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if first, err := o.reserveCreationLinkCatalog(); err != nil || first.Framed != 8 || first.Required != 9 {
		t.Fatalf("first exact catalog anchor did not preserve the overflow hold: %v", err)
	}
	if second, err := o.reserveCreationLinkCatalog(); err == nil || len(second.Body) != 0 {
		t.Fatal("an unframed ninth item got a second reservation under the same catalog event ID")
	}
}

func TestCreationLinkCatalogReservationIsAtomicAndSurvivesLatestAndRestart(t *testing.T) {
	o, now := fixtureCreationLinkCatalog(t)
	journal := o.productCreations
	findWitness := func(o *sourceDeliveryOutbox, code, eventID string) (sourceCreationLinkWitness, bool) {
		return o.readCreationLinkWitness(journal.state.LifecycleScope, journal.state.SourceID, journal.state.Dataset, code, eventID)
	}
	if _, ok := findWitness(o, lifecycleFixtureCode, lifecycleFixtureID); ok {
		t.Fatal("an unanchored capture was treated as protected first-transmitted proof")
	}
	// This local fixture marks the silent initial catalog baseline as accepted
	// before reserving the queued first creation. No real transport runs.
	o.mu.Lock()
	baseline := *o.state.Active
	_, err := o.completeActiveLocked(baseline, sourceDeliveryEntryContract(&baseline).Source)
	o.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	journalPath := journal.path
	before, err := os.ReadFile(journalPath)
	if err != nil {
		t.Fatal(err)
	}
	journal.path = t.TempDir() // an existing directory cannot be replaced by the file
	failed, err := o.reserveCreationLinkCatalog()
	if err == nil || len(failed.Body) != 0 || journal.state.Seen[lifecycleFixtureCode].CatalogAnchor != "" || len(journal.state.CatalogAnchors) != 0 {
		t.Fatalf("failed persistence released a body or modified in-memory ancestry: %v", err)
	}
	journal.path = journalPath
	kept, err := os.ReadFile(journalPath)
	if err != nil || !bytes.Equal(kept, before) {
		t.Fatal("original durable journal changed after failed reservation")
	}
	prepared, err := o.reserveCreationLinkCatalog()
	if err != nil || prepared.Framed != 1 {
		t.Fatalf("failed to durably reserve the active first anchor: %v", err)
	}
	digest := prepared.Selector.CatalogInputBodySHA256
	if journal.state.Seen[lifecycleFixtureCode].CatalogAnchor != digest {
		t.Fatal("anchor and source record were not committed together")
	}
	if second, err := o.reserveCreationLinkCatalog(); err == nil || len(second.Body) != 0 {
		t.Fatal("a reserved event was made available for blind retransmission")
	}
	cfg := o.server.Config()
	for i := 1; i <= 2; i++ {
		*now = now.Add(time.Second)
		snapshot := ackSnapshotAt(t, []canonical.Product{{ProductCode: "100001987", Name: fmt.Sprint(i)}, {ProductCode: lifecycleFixtureCode}}, journal.state.SourceID, *now)
		event := sourceSnapshotEvent(recordpipe.Result{Contract: snapshot}, "kala.db", now.Add(-time.Millisecond))
		if err := o.enqueueWithObservation(cfg, event, *now, *now, true); err != nil {
			t.Fatal(err)
		}
	}
	reopened, err := newSourceDeliveryOutboxWithLifecycle(o.server, o.path, journal.lifecycle)
	if err != nil {
		t.Fatal(err)
	}
	read := reopened.productCreations.state
	retained := read.CatalogAnchors[read.Seen[lifecycleFixtureCode].CatalogAnchor]
	selector, exact := retained.selector()
	if !exact || sourceDeliveryEntryContract(reopened.state.Latest).EventID == selector.EventID || selector.CatalogInputBodySHA256 != digest ||
		selector.CreationLink != prepared.Selector.CreationLink || retained.SenderCoverageSHA256 != prepared.SenderCoverageSHA256 {
		t.Fatal("newer coalesced slot or restart displaced the reserved selector")
	}
	witness, ok := findWitness(reopened, lifecycleFixtureCode, lifecycleFixtureID)
	first := reopened.productCreations.state.Seen[lifecycleFixtureCode]
	if !ok || witness.EventID != lifecycleFixtureID || witness.EventSHA256 != first.Delivery.EventSHA256 || witness.RecordHash != first.Witness.RecordHash ||
		witness.CatalogEventID != selector.EventID || witness.CatalogInputBodySHA256 != digest || witness.ProductCode != lifecycleFixtureCode ||
		witness.CaptureGeneratedAt != first.Witness.GeneratedAt || witness.CaptureSnapshotID != first.SnapshotEventID {
		t.Fatal("protected witness did not preserve the exact first capture and first catalog anchor")
	}
	if _, ok := findWitness(reopened, "2345", lifecycleFixtureID); ok {
		t.Fatal("a normalized lookalike Code borrowed the anchor")
	}
	if _, ok := reopened.readCreationLinkWitness("different-scope", witness.SourceID, witness.Dataset, witness.ProductCode, witness.EventID); ok {
		t.Fatal("wrong scope exposed protected witness")
	}
}
