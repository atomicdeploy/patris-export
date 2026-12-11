package server

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/atomicdeploy/patris-export/pkg/appconfig"
	"github.com/atomicdeploy/patris-export/pkg/canonical"
	"github.com/atomicdeploy/patris-export/pkg/recorddiff"
	"github.com/atomicdeploy/patris-export/pkg/recordpipe"
	"github.com/atomicdeploy/patris-export/pkg/updateout"
)

func TestCreationContinuationUsesNativeWordPressReadback(t *testing.T) {
	path := os.Getenv("PATRIS_EXPORT_NATIVE_CREATION_READBACK_FIXTURE")
	if path == "" {
		t.Skip("optional disposable WordPress receiver wire samples not supplied")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var specimens map[string]json.RawMessage
	if json.Unmarshal(data, &specimens) != nil {
		t.Fatal("invalid native fixture")
	}
	var positive sourceDeliveryReceiptResponse
	if json.Unmarshal(specimens["ordinary_applied_with_inherited_rows"], &positive) != nil || !positive.Success {
		t.Fatal("missing authentic positive exact-event specimen")
	}
	input := sourceDeliveryContractIdentity{EventID: positive.Data.EventID, GeneratedAt: positive.Data.GeneratedAt, Source: positive.Data.Source}
	for _, test := range []struct {
		name, receipt, revision string
		complete                bool
	}{
		{"inherited rows", "ordinary_applied_with_inherited_rows", "revision_pending_with_inherited_rows", false},
		{"complete", "ordinary_applied_with_inherited_rows", "revision_complete", true},
		{"newer event at same raw revision", "ordinary_applied_with_inherited_rows", "revision_new_same_raw_revision", false},
		{"superseded exact selector", "ordinary_old_superseded", "revision_complete", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.Method {
				case http.MethodPost:
					_, _ = w.Write(specimens[test.receipt])
				case http.MethodGet:
					var state excelPricingRemoteRevisionResponse
					_ = json.Unmarshal(specimens[test.revision], &state)
					w.Header().Set("ETag", `"`+state.StateRevision+`"`)
					_, _ = w.Write(specimens[test.revision])
				default:
					w.WriteHeader(http.StatusBadRequest)
				}
			}))
			defer server.Close()
			s, _, cfg, _, _ := protectedRuntimeFixture(t, server.URL)
			s.dbPath, cfg.Canonical.SourceID = input.Source.Dataset, input.Source.ID
			cfg.SendUpdates.CreationLink.SourceID, cfg.SendUpdates.CreationLink.Dataset = input.Source.ID, input.Source.Dataset
			runtime, err := newProtectedCreationLinkRuntime(s, cfg)
			if err != nil {
				t.Fatal(err)
			}
			runtime.client = server.Client()
			_, err = runtime.currentReceipt(t.Context(), cfg, input)
			if (err == nil) != test.complete {
				t.Fatalf("native source-wide evidence accepted=%t want %t: %v", err == nil, test.complete, err)
			}
		})
	}
}

func TestCreationContinuationRunsNineAndSeventeenWithoutReplaying(t *testing.T) {
	for _, count := range []int{9, 17} {
		t.Run(fmt.Sprint(count), func(t *testing.T) { runLocalCreationContinuation(t, count) })
	}
}

type creationContinuationLocalReceiver struct {
	mu                                  sync.Mutex
	t                                   *testing.T
	current                             *canonical.Envelope
	last                                sourceDeliveryContractIdentity
	observedAt                          string
	staged                              map[string]sourceCreationWitnessSelector
	links                               map[string]sourceCreationLinkReceipt
	writes                              map[string]int
	witnessCount, partCount, finalCount int
	finalGlobalReads                    int
}

func (s *creationContinuationLocalReceiver) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/pricing/sync/revision") {
		q := r.URL.Query()
		if q.Get("source_id") != s.last.Source.ID || q.Get("source_dataset") != s.last.Source.Dataset || q.Get("source_revision") != s.last.Source.Revision ||
			r.Header.Get(updateout.ProductSyncSecretHeader) != "test-product-sync-secret" || r.Header.Get("Authorization") != "" || r.Header.Get("If-None-Match") != "" {
			s.t.Error("revision read leaked an extra credential or used wrong scope/validator")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		state := "sha256:" + strings.Repeat("d", 64)
		delivery := &updateout.DeliveryReceipt{EventID: s.last.EventID, Source: s.last.Source, InputSource: s.last.Source, Status: "complete"}
		if s.finalCount != 0 {
			s.finalGlobalReads++
			if s.finalGlobalReads == 1 {
				// The exact ordinary event receipt remains applied: this is
				// inherited source-wide work under a different event.
				delivery.Status, delivery.PendingProducts = "pending", 1
			}
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("ETag", `"`+state+`"`)
		_ = json.NewEncoder(w).Encode(excelPricingRemoteRevisionResponse{Schema: "digitalogic.pricing-sync-revision", SchemaVersion: 1,
			Projection: excelPricingRemoteProjection, Source: s.last.Source, InputSource: &s.last.Source, StateRevision: state, Delivery: delivery})
		return
	}
	raw, err := io.ReadAll(r.Body)
	if err != nil || r.Method != http.MethodPost || r.Header.Get(updateout.ProductSyncSecretHeader) != "test-product-sync-secret" || r.Header.Get("Authorization") != "Bearer test-owner-read" {
		s.t.Error("wrong native fixture scope")
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	var body map[string]json.RawMessage
	if json.Unmarshal(raw, &body) != nil {
		s.t.Error("body is not JSON")
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if strings.HasSuffix(r.URL.Path, "/receipt") {
		var query sourceDeliveryReceiptRequest
		_ = json.Unmarshal(raw, &query)
		if link, ok := s.links[query.EventID]; ok && body["creation_link_v1"] != nil {
			inner, _ := json.Marshal(link)
			_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "data": map[string]any{"schema": sourceDeliveryReceiptSchema, "status": "applied", "pending_products": 0,
				"deferred_products": 0, "event_id": link.Catalog.EventID, "generated_at": link.Catalog.GeneratedAt, "observed_at": s.observedAt, "source": query.Source, "creation_link_receipt_v1": string(inner)}})
			return
		}
		if query.EventID == s.last.EventID && query.GeneratedAt == s.last.GeneratedAt && query.Source.SameIdentity(s.last.Source) && len(body) == 3 {
			_ = json.NewEncoder(w).Encode(sourceDeliveryReceiptResponse{true, sourceDeliveryReceiptProbe{Schema: sourceDeliveryReceiptSchema, Status: sourceDeliveryReceiptApplied,
				EventID: query.EventID, GeneratedAt: query.GeneratedAt, Source: query.Source, ObservedAt: s.observedAt}})
			return
		}
		w.WriteHeader(http.StatusNotFound)
		return
	}
	hash := "sha256:" + lifecycleHash(raw)
	s.writes[hash]++
	if s.writes[hash] != 1 {
		s.t.Error("already attempted body was replayed")
	}
	if body["creation_link_witness_v1"] != nil {
		var request sourceCreationWitnessEnvelope
		_ = json.Unmarshal(raw, &request)
		proof := request.Payload.Witness
		if _, present := s.staged[proof.EventID]; present {
			s.t.Error("first-capture witness was submitted twice")
		}
		selector := sourceCreationWitnessSelector{proof.EventID, proof.EventSHA256, proof.CatalogInputBodySHA256, hash}
		s.staged[proof.EventID] = selector
		s.witnessCount++
		_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "data": map[string]any{"schema": sourceCreationWitnessReceiptSchema,
			"namespace": protectedFixtureNamespace, "state": "committed", "event_id": selector.EventID, "event_sha256": selector.EventSHA256,
			"catalog_input_body_sha256": selector.CatalogInputBodySHA256, "witness_sha256": selector.WitnessSHA256}})
		return
	}
	var envelope canonical.Envelope
	if json.Unmarshal(raw, &envelope) != nil {
		s.t.Error("invalid catalog")
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if linkJSON := body["creation_link_v1"]; linkJSON != nil {
		var opaque string
		_ = json.Unmarshal(linkJSON, &opaque)
		var wrapped creationLinkCatalogWrapper
		_ = json.Unmarshal([]byte(opaque), &wrapped)
		frameBytes, _ := base64.StdEncoding.DecodeString(wrapped.FrameBase64)
		var frame creationLinkCatalogFrame
		_ = json.Unmarshal(frameBytes, &frame)
		coverage, _ := json.Marshal(frame.Coverage)
		result := sourceCreationLinkReceipt{Schema: "digitalogic.product-creation-link-receipt.v1", Namespace: protectedFixtureNamespace, FrameSHA256: wrapped.FrameSHA256,
			CatalogInputBodySHA256: hash, SenderCoverageSHA256: "sha256:" + lifecycleHash(append([]byte(creationLinkSenderDomain), coverage...)),
			ReceiverFloorSHA256: "sha256:" + strings.Repeat("d", 64), Catalog: frame.Catalog, Coverage: frame.Coverage}
		for i, item := range frame.Items {
			captured, capErr := time.Parse(time.RFC3339Nano, item.Capture.GeneratedAt)
			sent, sendErr := time.Parse(time.RFC3339Nano, frame.Catalog.GeneratedAt)
			if s.staged[item.Event.EventID].CatalogInputBodySHA256 != hash || capErr != nil || sendErr != nil || captured.After(sent) {
				s.t.Error("catalog did not consume its independently staged first witness")
			}
			result.Items = append(result.Items, sourceCreationLinkReceiptItem{EventID: item.Event.EventID, EventSHA256: item.Event.EventSHA256, ProductCode: item.ProductCode,
				RecordHash: item.RecordHash, Capture: item.Capture, State: "committed", Effect: "created_new_woo_product", ProductID: fmt.Sprint(200 + i), MarkerID: fmt.Sprintf("%064x", i+1)})
		}
		next, err := canonical.ApplyAdditiveUpdate(s.current, &envelope)
		if err != nil {
			s.t.Errorf("wrong cumulative input: %v", err)
			w.WriteHeader(http.StatusUnprocessableEntity)
			return
		}
		s.links[envelope.EventID] = result
		s.current = next
		s.partCount++
	} else {
		if canonical.ValidateEnvelopeIdentity(&envelope) != nil || len(envelope.Products) != len(s.current.Products) {
			s.t.Error("final full commit preceded its partial native effects")
			w.WriteHeader(http.StatusUnprocessableEntity)
			return
		}
		s.current = &envelope
		s.finalCount++
	}
	s.last = continuationIdentity(&envelope)
	w.WriteHeader(http.StatusServiceUnavailable) // lose every write response
}

func runLocalCreationContinuation(t *testing.T, count int) {
	remote := &creationContinuationLocalReceiver{t: t, staged: make(map[string]sourceCreationWitnessSelector), links: make(map[string]sourceCreationLinkReceipt), writes: make(map[string]int)}
	receiver := httptest.NewTLSServer(remote)
	defer receiver.Close()
	s, path, cfg, baseline, start := protectedRuntimeFixture(t, receiver.URL)
	remote.current, remote.last, remote.observedAt = baseline, continuationIdentity(baseline), start.Format(time.RFC3339Nano)
	cfg.SendUpdates.Mode = "full"
	if err := s.config.Replace(cfg); err != nil {
		t.Fatal(err)
	}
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
	rows := []canonical.Product{{ProductCode: "100001987", Name: "ordinary latest final update"}}
	for i := 1; i <= count; i++ {
		rows = append(rows, canonical.Product{ProductCode: fmt.Sprintf("%09d", 9000+i), Name: "Part"})
	}
	end := start.Add(time.Second)
	desired := ackSnapshotAt(t, rows, cfg.Canonical.SourceID, end)
	observe(desired, end)
	var latest *canonical.Envelope
	for step := 0; step < 3*count+12 && o.state.Active != nil; step++ {
		o.processOnce()
		if latest != nil && sourceDeliveryEntryID(o.state.Active) == latest.EventID {
			break
		}
		if o.state.Active != nil && o.state.Active.OutcomeUnknown {
			if count == 17 && latest == nil {
				laterRows := slices.Clone(rows)
				laterRows[0].Name = "later already-known row update"
				at := end.Add(time.Second)
				latest = ackSnapshotAt(t, laterRows, cfg.Canonical.SourceID, at)
				observe(latest, at)
			}
			o = open() // every catalog write is followed by a new process
		}
		now = now.Add(sourceDeliveryRetryMaximum)
	}
	remote.mu.Lock()
	defer remote.mu.Unlock()
	latestOK := latest == nil && o.state.Active == nil || latest != nil && sourceDeliveryEntryID(o.state.Active) == latest.EventID && o.state.Active.Attempts == 0 && o.state.Latest == nil
	if !latestOK || remote.witnessCount != count || remote.partCount != (count+7)/8 || remote.finalCount != 1 || remote.finalGlobalReads != 2 ||
		!remote.current.Source.SameIdentity(desired.Source) || len(remote.writes) != count+(count+7)/8+1 {
		t.Fatalf("continuation did not converge once: active=%t witness=%d parts=%d final=%d", o.state.Active != nil, remote.witnessCount, remote.partCount, remote.finalCount)
	}
}

func TestCreationContinuationRetainsOrdinaryCommitHeadAcrossRestart(t *testing.T) {
	s, path, cfg, baseline, start := protectedRuntimeFixture(t, "https://owner.invalid")
	o, err := newSourceDeliveryOutbox(s, path)
	if err != nil {
		t.Fatal(err)
	}
	seed := sourceSnapshotEvent(recordpipe.Result{Contract: baseline}, "kala.db", start)
	if err := o.enqueueWithObservation(cfg, seed, start, start, true); err != nil {
		t.Fatal(err)
	}
	at := start.Add(time.Second)
	next := ackSnapshotAt(t, []canonical.Product{{ProductCode: "100001987", Name: "ordinary edit"}}, cfg.Canonical.SourceID, at)
	event := sourceUpdateEvent(recordpipe.Result{Contract: next}, &recorddiff.ChangeSet{KeyField: "Code", Added: []map[string]any{{"Code": "100001987"}}}, "kala.db", at)
	if err := o.enqueueWithObservation(cfg, event, at, at, true); err != nil {
		t.Fatal(err)
	}
	o.deliver = func(_ appconfig.Config, event updateout.Event, _, _ time.Time) (updateout.DeliveryResult, string, error) {
		if event.Contract.EventType != "update" || event.Contract.EventID == next.EventID {
			t.Fatal("accepted fixture did not exercise a delta receipt")
		}
		result := verifiedSourceAcknowledgement(event.Contract)
		result.Delivery.Source.Revision = "sha256:" + fmt.Sprintf("%064d", 2) // repriced receiver revision is not raw evidence
		return result, "receipt_received", nil
	}
	if pending, _ := o.processOnce(); pending {
		t.Fatal("exact ordinary commit did not complete")
	}
	o, err = newSourceDeliveryOutbox(s, path)
	if err != nil {
		t.Fatal(err)
	}
	head := o.productCreations.state.NativeHead
	verified, valid := head.snapshot()
	if !valid || head.Input.EventID != event.Contract.EventID || !head.Input.Source.SameIdentity(next.Source) || verified.EventID != next.EventID ||
		o.state.Active != nil || o.productCreations.captured != 0 {
		t.Fatal("restart lacks exact full raw projection for the verified committed delta")
	}
}

func TestCreationContinuationReservesOneObservationBeforeWire(t *testing.T) {
	for _, count := range []int{9, 17} {
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			s, path, cfg, baseline, start := protectedRuntimeFixture(t, "https://owner.invalid")
			cfg.SendUpdates.Mode = "full" // partials must not inherit full substitution
			if err := s.config.Replace(cfg); err != nil {
				t.Fatal(err)
			}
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
			rows := []canonical.Product{{ProductCode: "100001987", Name: "unrelated existing row changed"}}
			for i := count; i > 0; i-- {
				rows = append(rows, canonical.Product{ProductCode: fmt.Sprintf("%09d", 9000+i), Name: "Fixture part"})
			}
			at := start.Add(time.Second)
			original := ackSnapshotAt(t, rows, cfg.Canonical.SourceID, at)
			observe(original, at)
			committedPrior := sourceDeliveryReceiptProbe{Schema: sourceDeliveryReceiptSchema, Status: sourceDeliveryReceiptApplied, Source: baseline.Source,
				EventID: baseline.EventID, GeneratedAt: baseline.GeneratedAt, ObservedAt: at.Format(time.RFC3339Nano)}
			first, _ := json.Marshal(o.productCreations.state)
			o.mu.Lock()
			forged := committedPrior
			forged.PendingProducts = 1
			_, invalid := o.reserveCreationContinuationLocked(cfg, forged)
			if invalid == nil || o.state.Active.CreationContinuation != nil {
				o.mu.Unlock()
				t.Fatal("an unsettled prior receipt obtained a plan")
			}
			plan, err := o.reserveCreationContinuationLocked(cfg, committedPrior)
			o.mu.Unlock()
			if err != nil {
				t.Fatal(err)
			}
			retained, _ := json.Marshal(plan)
			if len(plan.Parts) != (count+7)/8 || !plan.valid(original) || plan.Final.EventID == original.EventID || plan.Final.Source.Revision != original.Source.Revision {
				t.Fatal("expected ordered bound partials plus a distinct complete input with unchanged final revision")
			}
			o, err = newSourceDeliveryOutbox(s, path)
			if err != nil {
				t.Fatal(err)
			}
			after, _ := json.Marshal(o.productCreations.state)
			loaded, _ := json.Marshal(o.state.Active.CreationContinuation)
			if string(first) != string(after) || string(retained) != string(loaded) || o.state.Active.Attempts != 0 || !o.state.Active.ProtectedCreationLink ||
				o.productCreations.captured != count || sourceDeliveryEntryID(o.state.Active) != original.EventID {
				t.Fatal("local plan changed first captures or lost ordered input across restart")
			}
			verifyContinuationInputs(t, o, plan, baseline, original, at)
		})
	}
}

func verifyContinuationInputs(t *testing.T, o *sourceDeliveryOutbox, plan *sourceCreationContinuation, baseline, original *canonical.Envelope, at time.Time) {
	t.Helper()
	simulated := map[string]canonical.Product{baseline.Products[0].ProductCode: baseline.Products[0]}
	delivery := o.server.Config().SendUpdates
	delivery.Mode = "changes"
	for i, part := range plan.Parts {
		if part.Input.GeneratedAt != at.Add(time.Duration(i)*time.Nanosecond).Format(time.RFC3339Nano) || part.Input.Source.Revision == original.Source.Revision {
			t.Fatal("partial borrowed an unrelated final revision or moved before its genuine capture")
		}
		for i, row := range part.Input.Products {
			simulated[row.ProductCode] = row
			first := o.productCreations.state.Seen[row.ProductCode]
			if first.Witness.GeneratedAt != original.GeneratedAt || first.SnapshotEventID != original.EventID || first.SourceRevision != original.Source.Revision ||
				part.OriginalEvents[i].ID != first.EventID || part.OriginalEvents[i].SHA256 != first.Delivery.EventSHA256 {
				t.Fatal("partial substituted an artificial capture time, ID or hash")
			}
		}
		merged := canonical.NewCatalogEnvelope(slices.Collect(maps.Values(simulated)), part.Input.Categories, part.Input.ExcludedCodes,
			part.Input.Source.Dataset, part.Input.Source.ID, at, part.Input.QuarantinedCodes...)
		if part.Input.Source.Revision != merged.Source.Revision {
			t.Fatal("partial revision did not describe cumulative raw receiver state")
		}
		wire, err := prepareCreationLinkCatalog(delivery, updateout.Event{Type: "update", Contract: part.Input}, o.productCreations.state)
		if err != nil || wire.Selector.CatalogInputBodySHA256 != part.LinkedBodySHA256 || wire.Required != len(part.Input.Products) || wire.Framed != wire.Required {
			t.Fatalf("restart changed exact future carrier under explicit delta: %v", err)
		}
	}
	lastTime, _ := time.Parse(time.RFC3339Nano, plan.Final.GeneratedAt)
	final, err := canonical.RetimeSnapshot(original, lastTime)
	if err != nil || final.EventID != plan.Final.EventID || final.Source.Revision != original.Source.Revision || len(final.Products) != len(simulated) ||
		simulated[baseline.Products[0].ProductCode].RecordHash != baseline.Products[0].RecordHash || final.Products[len(final.Products)-1].Name != "unrelated existing row changed" {
		t.Fatalf("complete input failed to preserve original catalog convergence: %v", err)
	}
}
