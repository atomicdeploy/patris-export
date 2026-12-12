package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/atomicdeploy/patris-export/pkg/appconfig"
	"github.com/atomicdeploy/patris-export/pkg/canonical"
	"github.com/atomicdeploy/patris-export/pkg/pricingcatalog"
	"github.com/atomicdeploy/patris-export/pkg/pricingtransport"
	"github.com/atomicdeploy/patris-export/pkg/recordpipe"
	"github.com/atomicdeploy/patris-export/pkg/updateout"
)

const protectedFixtureOwner = "PATRIS_CREATION_LINK_FIXTURE_OWNER"
const protectedFixtureNamespace = "digitalogic.ir:fixture-office:kala.db"

func protectedRuntimeFixture(t *testing.T, origin string) (*Server, string, appconfig.Config, *canonical.Envelope, time.Time) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "outbox.json")
	s, _, cfg := sourceDeliveryOutboxTestServer(t, path)
	t.Setenv(protectedFixtureOwner, "test-owner-read")
	cfg.Canonical.Enabled, cfg.Server.Watch = true, true
	cfg.Database.Raw, cfg.Convert.Raw = false, false
	cfg.Canonical.SourceID = "fixture-office"
	cfg.Canonical.Pricing = pricingcatalog.Config{Mode: pricingcatalog.ModeDigitalogic, Digitalogic: pricingcatalog.DigitalogicConfig{
		BaseURL: origin + "/wp-json/digitalogic", BearerTokenEnv: protectedFixtureOwner,
	}}
	cfg.SendUpdates.URL = origin + "/wp-json/digitalogic/patris/product-sync"
	cfg.SendUpdates.CaptureProductCreations, cfg.SendUpdates.RequireContract = true, true
	now := time.Date(2026, 12, 1, 12, 0, 0, 123456789, time.UTC)
	baseline := ackSnapshotAt(t, []canonical.Product{{ProductCode: "100001987"}}, cfg.Canonical.SourceID, now)
	cfg.SendUpdates.CreationLink = &updateout.CreationLinkConfig{
		Enabled: true, SourceID: baseline.Source.ID, Dataset: baseline.Source.Dataset, ReceiverNamespace: protectedFixtureNamespace,
		Baseline: updateout.CreationLinkBaseline{EventID: baseline.EventID, Revision: baseline.Source.Revision, GeneratedAt: baseline.GeneratedAt},
	}
	if err := s.config.Replace(cfg); err != nil {
		t.Fatal(err)
	}
	return s, path, s.Config(), baseline, now
}

func TestProtectedCreationLinkConstructorFencesActivation(t *testing.T) {
	s, path, fixture, baseline, now := protectedRuntimeFixture(t, "https://owner.invalid")
	for _, test := range []struct {
		name   string
		change func(*appconfig.Config)
	}{
		{"wrong source", func(cfg *appconfig.Config) { cfg.SendUpdates.CreationLink.SourceID = "other" }},
		{"wrong dataset", func(cfg *appconfig.Config) { cfg.SendUpdates.CreationLink.Dataset = "other.db" }},
		{"remote origin", func(cfg *appconfig.Config) { cfg.SendUpdates.URL = "https://other.invalid/patris/product-sync" }},
		{"raw viewer", func(cfg *appconfig.Config) { cfg.Convert.Raw = true }},
		{"watch disabled", func(cfg *appconfig.Config) { cfg.Server.Watch = false }},
		{"wrong baseline type", func(cfg *appconfig.Config) { cfg.SendUpdates.CreationLink.Baseline.EventID = "not-a-digest" }},
		{"missing owner credential", func(cfg *appconfig.Config) {
			cfg.Canonical.Pricing.Digitalogic.BearerTokenEnv = "PATRIS_FIXTURE_UNSET_CREATION"
		}},
		{"identical credential", func(cfg *appconfig.Config) {
			cfg.Canonical.Pricing.Digitalogic.BearerTokenEnv = sourceDeliveryOutboxTestSecretEnv
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			cfg := s.Config()
			test.change(&cfg)
			if _, err := newProtectedCreationLinkRuntime(s, cfg); !errors.Is(err, errSourceProductLifecycleScope) {
				t.Fatalf("failed to fence invalid activation: %v", err)
			}
		})
	}
	outbox, err := newSourceDeliveryOutbox(s, path)
	if err != nil || outbox.productCreations.lifecycle.native.namespace != protectedFixtureNamespace || outbox.lifecycleWake != nil {
		t.Fatalf("normal constructor did not bind protected runtime: %v", err)
	}
	wrong := ackSnapshotAt(t, []canonical.Product{{ProductCode: lifecycleFixtureCode}}, fixture.Canonical.SourceID, now)
	event := sourceSnapshotEvent(recordpipe.Result{Contract: wrong}, "kala.db", now)
	if err := outbox.enqueueWithObservation(fixture, event, now, now, true); !errors.Is(err, errSourceProductLifecycleScope) || outbox.state.Active != nil || outbox.productCreations.state.Seen != nil {
		t.Fatalf("unmatched baseline obtained custody: %v", err)
	}
	reprojected := ackSnapshotAt(t, []canonical.Product{{ProductCode: "100001987"}}, fixture.Canonical.SourceID, now.Add(time.Second))
	if reprojected.EventID == baseline.EventID {
		t.Fatal("fixture did not produce a new full snapshot identity")
	}
	event = sourceSnapshotEvent(recordpipe.Result{Contract: reprojected}, "kala.db", now)
	if err := outbox.enqueueWithObservation(fixture, event, now, now, true); err != nil || outbox.state.Active != nil || outbox.productCreations.captured != 0 {
		t.Fatalf("the exact enrolled baseline must only seed existing identities: %v", err)
	}
	if !outbox.ordinaryCatalogAllowedWithCreationLink(baseline) || outbox.ordinaryCatalogAllowedWithCreationLink(wrong) {
		t.Fatal("manual delivery may read known codes, not materialize an unseen one")
	}
}

func TestProtectedCreationLinkCoverageOverflowRetainsAllIdentities(t *testing.T) {
	s, path, cfg, baseline, start := protectedRuntimeFixture(t, "https://owner.invalid")
	o, err := newSourceDeliveryOutbox(s, path)
	if err != nil {
		t.Fatal(err)
	}
	o.productCreations.lifecycle.native.client = &http.Client{Transport: commandTestRoundTripper(func(req *http.Request) (*http.Response, error) {
		if !strings.HasSuffix(req.URL.Path, "/receipt") {
			t.Error("coverage overflow wrote without a current raw prior receipt")
		}
		return nil, errors.New("fixture has no current receipt")
	})}
	observe := func(snapshot *canonical.Envelope, at time.Time) {
		t.Helper()
		event := sourceSnapshotEvent(recordpipe.Result{Contract: snapshot}, "kala.db", at)
		if err := o.enqueueWithObservation(cfg, event, at, at, true); err != nil {
			t.Fatal(err)
		}
	}
	observe(baseline, start)
	rows := []canonical.Product{{ProductCode: "100001987"}}
	for i := 1; i <= creationLinkItemMax+1; i++ {
		rows = append(rows, canonical.Product{ProductCode: fmt.Sprintf("%09d", 9000+i), Name: "Fixture part"})
	}
	latest := ackSnapshotAt(t, rows, cfg.Canonical.SourceID, start.Add(time.Second))
	observe(latest, start.Add(time.Second))
	if pending, _ := o.processOnce(); !pending || o.state.Active.FailureCode != "creation_link_coverage_incomplete" || o.state.Active.Attempts != 0 || len(o.productCreations.state.CatalogAnchors) != 0 || o.ordinaryCatalogAllowedWithCreationLink(latest) {
		t.Fatal("overflow admitted a partial catalog or allowed a manual bypass")
	}
	reopened, err := newSourceDeliveryOutbox(s, path)
	if err != nil || reopened.productCreations.captured != creationLinkItemMax+1 || reopened.state.Active.FailureCode != "creation_link_coverage_incomplete" {
		t.Fatalf("overflow identities were stranded outside durable coverage: %v", err)
	}
}

func TestProtectedCreationLinkViewerCannotConsumeFirstWatcherEvent(t *testing.T) {
	s, path, cfg, baseline, start := protectedRuntimeFixture(t, "https://owner.invalid")
	o, err := newSourceDeliveryOutbox(s, path)
	if err != nil {
		t.Fatal(err)
	}
	s.sourceDeliveryOutbox = o
	baselineEvent := sourceSnapshotEvent(recordpipe.Result{Contract: baseline}, "kala.db", start)
	if err := o.enqueueWithObservation(cfg, baselineEvent, start, start, true); err != nil {
		t.Fatal(err)
	}
	at := start.Add(time.Second)
	snapshot := ackSnapshotAt(t, []canonical.Product{{ProductCode: "100001987"}, {ProductCode: lifecycleFixtureCode, Name: "Fixture part"}}, cfg.Canonical.SourceID, at)
	result := recordpipe.Result{Contract: snapshot}
	event := sourceSnapshotEvent(result, "kala.db", at)
	if err := s.dispatchUpdateAndCommitBaseline(result, event, at); err != nil || o.state.Active != nil || s.lastRecordsReady || o.productCreations.captured != 0 {
		t.Fatal("viewer refresh could publish or hide a genuine creation")
	}
	if err := o.enqueue(cfg, event, at, at); !errors.Is(err, errSourceProductLifecycleScope) || o.state.Active != nil {
		t.Fatal("non-watcher caller could publish an unseen Code")
	}
	if err := o.captureUnchangedProductObservation(cfg, snapshot, at, at); err != nil || sourceDeliveryEntryID(o.state.Active) != snapshot.EventID || o.productCreations.captured != 1 {
		t.Fatalf("genuine observation with an empty viewer diff lost its catalog input: %v", err)
	}
	if err := o.captureUnchangedProductObservation(cfg, snapshot, at, at); err != nil || o.state.Latest != nil || o.productCreations.captured != 1 {
		t.Fatal("unchanged observation duplicated the occupied input")
	}
}

func TestProtectedCreationLinkNativeWordPressWirePin(t *testing.T) {
	// This real Go vector was consumed by the independent disposable
	// WordPress/WooCommerce/MariaDB receiver tests for REST and command WS.
	const code = "000002347"
	o, at := fixtureCreationLinkCatalog(t)
	*at = at.Add(time.Second)
	cfg := o.server.Config()
	last := ackSnapshotAt(t, []canonical.Product{{ProductCode: "100001987"}, {ProductCode: lifecycleFixtureCode}, {ProductCode: code, Name: "برد & آداپتور"}}, cfg.Canonical.SourceID, *at)
	event := sourceSnapshotEvent(recordpipe.Result{Contract: last}, "kala.db", at.Add(-time.Millisecond))
	if err := o.enqueueWithObservation(cfg, event, *at, *at, true); err != nil {
		t.Fatal(err)
	}
	prepared := fixtureReserveCreationLink(t, o)
	frame := fixtureCreationLinkFrame(t, prepared)
	for _, item := range frame.Items {
		if item.ProductCode != code {
			continue
		}
		row := o.productCreations.state.Seen[code]
		packet, err := nativeWitnessPacket(prepared.Selector, item, row)
		if err != nil {
			t.Fatal(err)
		}
		legacyCatalog := strings.Replace(string(prepared.Body), `"creation_link":`, `"creation_link_v1":`, 1)
		legacySelector := prepared.Selector
		legacySelector.LegacyCreationLink, legacySelector.CreationLink = legacySelector.CreationLink, ""
		legacySelector.CatalogInputBodySHA256 = "sha256:" + lifecycleHash([]byte(legacyCatalog))
		oldRow := *row
		oldRow.CatalogAnchor = legacySelector.CatalogInputBodySHA256
		legacy, err := nativeWitnessPacket(legacySelector, item, &oldRow)
		if err != nil || len(legacy.Body) != 0 ||
			legacySelector.CatalogInputBodySHA256 != "sha256:20c2d60214f1dc4849b24e54917ab04dc5248f7050b6fc4cafd8d71b616e4232" ||
			legacy.Selector.WitnessSHA256 != "sha256:1ae1b7f29ade93e1ed4868c40dfb8807a58e4e76d23e9e2cb5372c8ed8d6cab4" ||
			lifecycleHash(legacy.Status) != "63d3aa49758cd940a06a6dc0284abe3e72bca30760c7e0534f1277eeb1c07d03" {
			t.Fatalf("legacy status reader changed the receiver's qualified historical vector: %v", err)
		}
		if prepared.Selector.CatalogInputBodySHA256 != "sha256:c0172e5bcbf25b9d25261824cbc4e894c8319546516ccf3df22f3cf51d9b884c" ||
			packet.Selector.WitnessSHA256 != "sha256:f4c71a6a1d919220c12bd97544c3b67170988ddd87a4310e9cc43669e4587bb3" ||
			lifecycleHash(packet.Status) != "65c413731980bf1b8f8c14e6126f21fb4b3f34848b21ed5832139de9f5d93a67" {
			t.Fatalf("current versionless vector: catalog=%s witness=%s status=%s", prepared.Selector.CatalogInputBodySHA256, packet.Selector.WitnessSHA256, lifecycleHash(packet.Status))
		}
		return
	}
	t.Fatal("native receiver's original Code was not framed")
}

func TestProtectedCreationLinkRestUnknownOnlyReadsAcrossRestart(t *testing.T) {
	var mu sync.Mutex
	var witnessWrites, catalogWrites, witnessReads, catalogReads int
	var packet sourceCreationWitnessSelector
	var bodyHash string
	var anchor sourceCreationLinkAnchor
	receiver := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		raw, err := io.ReadAll(r.Body)
		if err != nil || r.Method != http.MethodPost || r.Header.Get(updateout.ProductSyncSecretHeader) != "test-product-sync-secret" || r.Header.Get("Authorization") != "Bearer test-owner-read" {
			t.Error("private transport did not apply distinct credentials")
			w.WriteHeader(http.StatusForbidden)
			return
		}
		var members map[string]json.RawMessage
		if json.Unmarshal(raw, &members) != nil {
			t.Error("invalid request body")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if got := strings.HasSuffix(r.URL.Path, "/receipt"); got != (members["creation_link_witness_status"] != nil || members["catalog_input_body_sha256"] != nil) {
			t.Error("unexpected private operation route")
		}
		switch {
		case members["creation_link_witness"] != nil:
			witnessWrites++
			var envelope sourceCreationWitnessEnvelope
			_ = json.Unmarshal(raw, &envelope)
			p := envelope.Payload
			packet = sourceCreationWitnessSelector{p.Original.EventID, p.Original.EventSHA256, p.Witness.CatalogInputBodySHA256, "sha256:" + lifecycleHash(raw)}
			if packet.EventID != lifecycleFixtureID || p.Product == nil || p.Product.Title != "Fixture part" {
				t.Error("witness did not retain the exact event and captured facts")
			}
			w.WriteHeader(http.StatusServiceUnavailable) // unknown after commit
		case members["creation_link_witness_status"] != nil:
			witnessReads++
			var status sourceCreationWitnessStatus
			if json.Unmarshal(raw, &status) != nil || status.Witness != packet {
				t.Error("witness lookup lost the original raw digest")
			}
			if witnessReads == 1 {
				w.WriteHeader(http.StatusNotFound) // NOT a verified absence
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "data": map[string]any{
				"schema": sourceCreationWitnessReceiptSchema, "namespace": protectedFixtureNamespace, "state": "committed",
				"event_id": packet.EventID, "event_sha256": packet.EventSHA256, "catalog_input_body_sha256": packet.CatalogInputBodySHA256, "witness_sha256": packet.WitnessSHA256,
			}})
		case members["catalog_input_body_sha256"] != nil:
			catalogReads++
			selector, ok := anchor.selector()
			frame, framed := anchor.frame(selector)
			if !ok || !framed || string(raw) != anchor.StatusSelectorJSON || selector.CatalogInputBodySHA256 != bodyHash {
				t.Error("catalog lookup did not use the exact retained selector")
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if catalogReads <= protectedCreationLinkProbeSaturation+1 {
				_, _ = w.Write([]byte(`{"success":true}`)) // generic 200 is unknown
				return
			}
			item := frame.Items[0]
			var wrapper creationLinkCatalogWrapper
			_ = json.Unmarshal([]byte(selector.CreationLink), &wrapper)
			inner, _ := json.Marshal(sourceCreationLinkReceipt{
				Schema: "digitalogic.product-creation-link-receipt.v1", Namespace: protectedFixtureNamespace, FrameSHA256: wrapper.FrameSHA256,
				CatalogInputBodySHA256: bodyHash, SenderCoverageSHA256: anchor.SenderCoverageSHA256, ReceiverFloorSHA256: "sha256:" + strings.Repeat("d", 64), Catalog: frame.Catalog, Coverage: frame.Coverage,
				Items: []sourceCreationLinkReceiptItem{{EventID: item.Event.EventID, EventSHA256: item.Event.EventSHA256, ProductCode: item.ProductCode,
					RecordHash: item.RecordHash, Capture: item.Capture, State: "committed", Effect: "created_new_woo_product", ProductID: "42", MarkerID: strings.Repeat("c", 64)}},
			})
			_, _ = w.Write(fixtureCreationLinkStatusBody(t, anchor, string(inner)))
		case members["creation_link"] != nil:
			catalogWrites++
			bodyHash = "sha256:" + lifecycleHash(raw)
			if bodyHash != packet.CatalogInputBodySHA256 || !strings.HasSuffix(string(raw), "\n") || witnessReads != 2 {
				t.Error("catalog body dispatched before custody, or raw bytes changed")
			}
			w.WriteHeader(http.StatusServiceUnavailable) // unknown after commit
		default:
			t.Error("untyped write reached fixture")
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer receiver.Close()
	s, path, cfg, baseline, now := protectedRuntimeFixture(t, receiver.URL)
	clock := now
	counts := func() [4]int {
		mu.Lock()
		defer mu.Unlock()
		return [4]int{witnessWrites, catalogWrites, witnessReads, catalogReads}
	}
	open := func() *sourceDeliveryOutbox {
		t.Helper()
		o, err := newSourceDeliveryOutbox(s, path)
		if err != nil {
			t.Fatal(err)
		}
		o.productCreations.lifecycle.native.client = receiver.Client()
		o.now = func() time.Time { return clock }
		return o
	}
	o := open()
	observe := func(snapshot *canonical.Envelope) {
		t.Helper()
		at, _ := time.Parse(time.RFC3339Nano, snapshot.GeneratedAt)
		if err := o.enqueueWithObservation(cfg, sourceSnapshotEvent(recordpipe.Result{Contract: snapshot}, "kala.db", at), at, at, true); err != nil {
			t.Fatal(err)
		}
	}
	observe(baseline)
	observe(ackSnapshotAt(t, []canonical.Product{{ProductCode: "100001987"}, {ProductCode: lifecycleFixtureCode, Name: "Fixture part"}}, cfg.Canonical.SourceID, now.Add(time.Second)))
	if pending, _ := o.processOnce(); !pending || counts() != [4]int{1, 0, 0, 0} {
		t.Fatal("first write was not restricted to witness custody")
	}
	if got := o.state.Active.FailureCode; got != "witness_offer_http_503" {
		t.Fatalf("initial rejection did not survive as a bounded diagnostic: %q", got)
	}
	mu.Lock()
	anchor = o.productCreations.state.CatalogAnchors[packet.CatalogInputBodySHA256]
	mu.Unlock()
	o = open()
	for i := 0; i < 3; i++ {
		o.processOnce() // witness missing, then committed, then one catalog write
		if i == 0 && o.state.Active.FailureCode != "witness_offer_http_503" {
			t.Fatal("generic absence status replaced the retained initial rejection")
		}
		clock = clock.Add(sourceDeliveryRetryMaximum)
	}
	if counts() != [4]int{1, 1, 2, 0} || !o.state.Active.OutcomeUnknown {
		t.Fatal("a generic 404 retried a reserved write or lost unknown catalog custody")
	}
	o = open()
	for i := 0; i <= protectedCreationLinkProbeSaturation; i++ {
		if pending, _ := o.processOnce(); !pending || o.state.Active == nil {
			t.Fatal("generic success was treated as a committed catalog receipt")
		}
		if i == 0 {
			o = open()
			if pending, due := o.processOnce(); !pending || due <= 0 || counts() != [4]int{1, 1, 2, 1} {
				t.Fatal("restart discarded the stored read-only backoff")
			}
		}
		clock = clock.Add(sourceDeliveryRetryMaximum)
	}
	if o.state.Active.ProbeAttempts != protectedCreationLinkProbeSaturation {
		t.Fatal("read-only backoff counter did not saturate")
	}
	if pending, _ := o.processOnce(); pending || o.state.Active != nil || counts() != [4]int{1, 1, 2, protectedCreationLinkProbeSaturation + 2} || !o.productCreations.state.Seen[lifecycleFixtureCode].NativeWitness.CatalogOK {
		t.Fatal("exact receipt did not clear the active slot and journal once")
	}
	o = open()
	if pending, _ := o.processOnce(); pending || counts() != [4]int{1, 1, 2, protectedCreationLinkProbeSaturation + 2} {
		t.Fatal("restart replayed a completed protected write")
	}
	retainedHead, ok := o.productCreations.state.NativeHead.snapshot()
	selector, selected := anchor.selector()
	if !ok || !selected || retainedHead == nil || !retainedHead.Source.SameIdentity(selector.Source) || o.productCreations.state.NativeHead.Input.EventID != selector.EventID {
		t.Fatal("positive original marker did not durably preserve the exact raw source view before releasing Active")
	}
}

type protectedFixtureSocket struct{ received string }

func (*protectedFixtureSocket) Catalog(context.Context) (json.RawMessage, error) { return nil, nil }
func (*protectedFixtureSocket) Close() error                                     { return nil }
func (*protectedFixtureSocket) PrepareReceive(context.Context) error             { return nil }

func (s *protectedFixtureSocket) Receive(_ context.Context, raw []byte) (json.RawMessage, error) {
	s.received = string(raw)
	return nil, &pricingtransport.Error{Code: "response_failed", OutcomeUnknown: true}
}

func TestProtectedCreationLinkCommandUnknownNeverFallsBackToWrite(t *testing.T) {
	var requests atomic.Int32
	receiver := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if !strings.HasSuffix(r.URL.Path, "/receipt") || r.Header.Get(updateout.ProductSyncSecretHeader) != "test-product-sync-secret" || r.Header.Get("Authorization") != "Bearer test-owner-read" {
			t.Error("command disagreement caused a fallback write or lost authentication")
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer receiver.Close()
	s, _, cfg, baseline, _ := protectedRuntimeFixture(t, receiver.URL)
	cfg.Canonical.Pricing.Digitalogic.CommandWebSocketURL = "wss://" + strings.TrimPrefix(receiver.URL, "https://") + "/wordpress-ws"
	socket := &protectedFixtureSocket{}
	s.pricingCommands.factory = func(c pricingtransport.Config) (pricingCommandConnection, error) {
		if c.OwnerToken != "test-owner-read" || c.Secret != "test-product-sync-secret" || c.SourceID != baseline.Source.ID || c.SourceDataset != baseline.Source.Dataset {
			t.Fatal("wrong configured command socket identity")
		}
		return socket, nil
	}
	rt, err := newProtectedCreationLinkRuntime(s, cfg)
	if err != nil {
		t.Fatal(err)
	}
	rt.client = receiver.Client()
	raw, _ := json.MarshalIndent(baseline, "", "  ")
	raw = append(raw, '\n')
	if _, _, err := rt.write(context.Background(), cfg, raw, 1024); err == nil || socket.received != string(raw) || requests.Load() != 0 ||
		sourceCreationWitnessFailure(true, 0, nil, err) != "witness_offer_response_failed" {
		t.Fatal("unconfirmed command changed raw bytes or fell back to an HTTP write")
	}
	if _, status, err := rt.status(context.Background(), cfg, raw, 1024); err != nil || status != http.StatusNotFound || requests.Load() != 1 {
		t.Fatal("status did not stay on the original authenticated read path")
	}
}

func TestSourceCreationWitnessFailureNeverUsesGenericResponseText(t *testing.T) {
	for _, answer := range []string{`{"code":"private_label_should_not_escape","message":"private text"}`, `{"code":"digitalogic_patris_creation_link_bad raw text","message":"private"}`} {
		if got := sourceCreationWitnessFailure(false, 503, []byte(answer), nil); got != "witness_probe_http_503" {
			t.Fatalf("uncertified response data changed the diagnostic: %q", got)
		}
	}
	got := sourceCreationWitnessFailure(true, 503, []byte(`{"code":"digitalogic_patris_creation_link_floor_conflict","message":"private"}`), nil)
	if got != "witness_offer_digitalogic_patris_creation_link_floor_conflict" {
		t.Fatalf("expected bounded authoritative code: %q", got)
	}
}

type protectedFreshFixtureSocket struct {
	catalogRead, send, close int
	preflightError           error
	receiveError             error
}

func (s *protectedFreshFixtureSocket) Catalog(context.Context) (json.RawMessage, error) {
	s.catalogRead++
	return json.RawMessage(`{}`), nil
}
func (s *protectedFreshFixtureSocket) Close() error                         { s.close++; return nil }
func (s *protectedFreshFixtureSocket) PrepareReceive(context.Context) error { return s.preflightError }

func (s *protectedFreshFixtureSocket) Receive(_ context.Context, b []byte) (json.RawMessage, error) {
	s.send++
	if s.receiveError != nil {
		return nil, s.receiveError
	}
	if s.catalogRead > 0 {
		return nil, &pricingtransport.Error{Code: "response_failed", OutcomeUnknown: true}
	}
	return json.RawMessage(`{}`), nil
}

func TestProtectedCreationLinkConnectionFailureBeforeWitnessReservation(t *testing.T) {
	var readCount atomic.Int32
	receiver := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/receipt") {
			t.Error("unsafe fallback to HTTP write")
		}
		n := readCount.Add(1)
		if n == 2 {
			var packet sourceCreationWitnessStatus
			if json.NewDecoder(r.Body).Decode(&packet) != nil || packet.Witness.EventID != lifecycleFixtureID {
				t.Error("protected status lost its original event")
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "data": map[string]any{
				"schema": sourceCreationWitnessReceiptSchema, "namespace": protectedFixtureNamespace, "state": "committed",
				"event_id": packet.Witness.EventID, "event_sha256": packet.Witness.EventSHA256,
				"catalog_input_body_sha256": packet.Witness.CatalogInputBodySHA256, "witness_sha256": packet.Witness.WitnessSHA256,
			}})
			return
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer receiver.Close()
	s, path, cfg, baseline, now := protectedRuntimeFixture(t, receiver.URL)
	cfg.Canonical.Pricing.Digitalogic.CommandWebSocketURL = "wss" + strings.TrimPrefix(receiver.URL, "https") + "/wordpress-ws"
	if err := s.config.Replace(cfg); err != nil {
		t.Fatal(err)
	}
	var sockets []*protectedFreshFixtureSocket
	s.pricingCommands.factory = func(pricingtransport.Config) (pricingCommandConnection, error) {
		socket := &protectedFreshFixtureSocket{receiveError: &pricingtransport.Error{Code: "response_failed", OutcomeUnknown: true}}
		if len(sockets) == 0 || len(sockets) == 2 {
			socket.preflightError = &pricingtransport.Error{Code: "upgrade_auth_rejected"}
		}
		sockets = append(sockets, socket)
		return socket, nil
	}
	clock := now.Add(2 * time.Second)
	open := func() *sourceDeliveryOutbox {
		t.Helper()
		o, err := newSourceDeliveryOutbox(s, path)
		if err != nil {
			t.Fatal(err)
		}
		o.productCreations.lifecycle.native.client = receiver.Client()
		o.now = func() time.Time { return clock }
		return o
	}
	o := open()
	observeCreationStreamFixture(t, o, cfg, baseline, now)
	at := now.Add(time.Second)
	observeCreationStreamFixture(t, o, cfg, ackSnapshotAt(t, []canonical.Product{
		{ProductCode: baseline.Products[0].ProductCode}, {ProductCode: lifecycleFixtureCode, Name: "fixture"},
	}, cfg.Canonical.SourceID, at), at)
	pending, delay := o.processOnce()
	o = open()
	entry := o.state.Active
	if !pending || delay != protectedWritePreflightRetry || len(sockets) != 1 || sockets[0].send != 0 || sockets[0].close != 1 ||
		entry == nil || entry.Attempts != 0 || entry.OutcomeUnknown || entry.FailureCode != "witness_preflight_upgrade_auth_rejected" ||
		o.productCreations.state.Seen[lifecycleFixtureCode].NativeWitness != nil || readCount.Load() != 0 {
		t.Fatal("failed connection left a possible-write reservation, discarded the closed diagnostic or used a fallback")
	}
	o.processOnce()
	o = open()
	if len(sockets) != 2 || sockets[1].send != 1 || o.productCreations.state.Seen[lifecycleFixtureCode].NativeWitness == nil ||
		o.state.Active.FailureCode != "witness_offer_response_failed" {
		t.Fatal("one actual command did not leave its exact ambiguous reservation and typed diagnostic")
	}
	o.processOnce()
	if len(sockets) != 2 || readCount.Load() != 1 || o.state.Active.FailureCode != "witness_offer_response_failed" {
		t.Fatal("unknown write was retried or its first diagnostic was lost to a status read")
	}
	clock = clock.Add(sourceDeliveryRetryMaximum)
	o.processOnce()
	pending, delay = o.processOnce()
	o = open()
	entry = o.state.Active
	if !pending || delay != protectedWritePreflightRetry || len(sockets) != 3 || sockets[2].send != 0 ||
		entry == nil || entry.Attempts != 0 || entry.OutcomeUnknown || entry.FailureCode != "catalog_preflight_upgrade_auth_rejected" ||
		!o.productCreations.state.Seen[lifecycleFixtureCode].NativeWitness.WitnessOK || readCount.Load() != 2 {
		t.Fatal("failed connection reserved a catalog write or dropped the exact previously committed witness")
	}
	o.processOnce()
	o = open()
	entry = o.state.Active
	if len(sockets) != 4 || sockets[3].send != 1 || entry.Attempts != 1 || !entry.OutcomeUnknown ||
		entry.FailureCode != "catalog_offer_response_failed" {
		t.Fatal("one actual catalog receive did not preserve its typed unknown outcome")
	}
	o.processOnce()
	if len(sockets) != 4 || readCount.Load() != 3 || o.state.Active.FailureCode != "catalog_offer_response_failed" {
		t.Fatal("catalog status probe replayed the write or erased its first diagnostic")
	}
}

func TestProtectedCreationLinkUsesFreshClientWithoutReplacingReadClient(t *testing.T) {
	s, _, cfg, base, _ := protectedRuntimeFixture(t, "https://owner.invalid")
	cfg.Canonical.Pricing.Digitalogic.CommandWebSocketURL = "wss://owner.invalid/wordpress-ws"
	var sockets []*protectedFreshFixtureSocket
	s.pricingCommands.factory = func(pricingtransport.Config) (pricingCommandConnection, error) {
		v := &protectedFreshFixtureSocket{}
		sockets = append(sockets, v)
		return v, nil
	}
	read, err := s.pricingCommandClient(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = read.Catalog(t.Context()); err != nil {
		t.Fatal(err)
	}
	rt, err := newProtectedCreationLinkRuntime(s, cfg)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(base)
	for i := 0; i < 2; i++ {
		if _, code, err := rt.write(t.Context(), cfg, raw, 1024); err != nil || code != http.StatusOK {
			t.Fatal("fresh protected write not clean", err)
		}
	}
	if len(sockets) != 3 || sockets[0].send != 0 || sockets[0].close != 0 || sockets[1].send != 1 || sockets[1].close != 1 || sockets[2].send != 1 || sockets[2].close != 1 {
		t.Fatal("protected writes reused or replaced the read connection, or did not close one-shot clients")
	}
	if again, err := s.pricingCommandClient(cfg); err != nil || again != read {
		t.Fatal("ordinary read session policy was changed")
	}
}
