package server

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/atomicdeploy/patris-export/pkg/canonical"
	"github.com/atomicdeploy/patris-export/pkg/pricingcatalog"
	"github.com/atomicdeploy/patris-export/pkg/updateout"
)

func TestCoordinatorNormalWatcherHandoffOnly(t *testing.T) {
	ctx := context.Background()
	at := time.Now().UTC().Truncate(time.Second)
	initial := coordinatorTestSnapshot(t, 1, 1, at)
	changed := coordinatorTestSnapshot(t, 50, 1, at.Add(time.Second))
	next := coordinatorTestSnapshot(t, 50, 10, at.Add(2*time.Second))
	fixtureACKKey := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{0x61}, ed25519.SeedSize))
	stockSigner := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{0x42}, ed25519.SeedSize))
	var bodies [][]byte
	var oldEvent string
	attempts := map[string]int{}
	sink := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || r.URL.Path != "/v1/handoffs" || r.Header.Get("Authorization") != "Bearer fixture-coordinator-only" {
			t.Error("wrong role, origin, or route")
			w.WriteHeader(403)
			return
		}
		body, e := io.ReadAll(r.Body)
		if e != nil {
			t.Error(e)
			return
		}
		bodies = append(bodies, body)
		var g struct {
			Kind       string                    `json:"event_type"`
			Event      string                    `json:"event_id"`
			Products   []json.RawMessage         `json:"products"`
			StockFacts []coordinatorNeutralProof `json:"stock_facts"`
		}
		if json.Unmarshal(body, &g) != nil || g.Kind != "update" || len(g.Products) != 1 {
			t.Error("not a change-only event")
			return
		}
		if len(g.StockFacts) != 1 {
			t.Error("one exact optional stock fact required")
			return
		}
		exact, decode := base64.RawURLEncoding.Strict().DecodeString(g.StockFacts[0].Payload)
		sig, decodeSig := base64.RawURLEncoding.Strict().DecodeString(g.StockFacts[0].Signature)
		var facts coordinatorNeutralStockFact
		if decode != nil || decodeSig != nil || !ed25519.Verify(stockSigner.Public().(ed25519.PublicKey), coordinatorSignedMessage(coordinatorNeutralStockDomain, exact), sig) ||
			json.Unmarshal(exact, &facts) != nil || facts.Event != g.Event || facts.Source != initial.Source.ID ||
			(facts.Product != "999900001" || facts.Quantity != 50) && (facts.Product != "999900002" || facts.Quantity != 10) ||
			bytes.Contains(exact, []byte("woo")) {
			t.Error("unbound source/destination data in neutral proof")
			return
		}
		if oldEvent == "" {
			oldEvent = g.Event
		}
		attempts[g.Event]++
		w.Header().Set("Content-Type", "application/json")
		digest := coordinatorWireDigest(body)
		idRaw, _ := json.Marshal([]string{initial.Source.ID, initial.Source.Dataset, g.Event})
		id := coordinatorWireDigest(idRaw)
		ack := coordinatorAck{Schema: coordinatorIntakeSchema, Status: "accepted", HandoffID: id, EventID: g.Event, PayloadSHA: digest, AcceptedAt: at.Format(time.RFC3339Nano), StatusURL: "/v1/handoffs/" + id}
		if g.Event == oldEvent && attempts[g.Event] == 1 {
			ack.PayloadSHA = coordinatorWireDigest([]byte("wrong but 202"))
		}
		fields, _ := json.Marshal(map[string]string{"schema": ack.Schema, "status": ack.Status, "handoff_id": ack.HandoffID, "event_id": ack.EventID, "payload_sha256": ack.PayloadSHA, "accepted_at": ack.AcceptedAt, "status_url": ack.StatusURL})
		ack.Proof = base64.RawURLEncoding.EncodeToString(ed25519.Sign(fixtureACKKey, coordinatorSignedMessage(coordinatorIntakeSchema, fields)))
		w.WriteHeader(202)
		_ = json.NewEncoder(w).Encode(ack)
	}))
	defer sink.Close()
	s, outbox, cfg := sourceDeliveryOutboxTestServer(t, filepath.Join(t.TempDir(), "legacy.json"))
	enqueueSourceDeliveryOutboxTestEvent(t, outbox, cfg, sourceDeliveryOutboxTestEvent(t, nil))
	outbox.state.Active.OutcomeUnknown = true
	original := outbox.state.Active.TransmittedContract.EventID
	cfg.SendUpdates.CoordinatorIngress = &updateout.CoordinatorIngressConfig{Enabled: true}
	if e := s.config.Replace(cfg); e != nil {
		t.Fatal(e)
	}
	now := at
	p := &coordinatorProducer{path: filepath.Join(t.TempDir(), "producer.json"), endpoint: sink.URL + "/v1/handoffs", client: sink.Client(),
		source: initial.Source.ID, dataset: initial.Source.Dataset, peer: coordinatorWireDigest([]byte("fixture pinned TLS")),
		baseline: initial.Source.Revision, token: "fixture-coordinator-only", ackPin: fixtureACKKey.Public().(ed25519.PublicKey), stockSigner: stockSigner, readToken: "fixture-source-read-only", now: func() time.Time { return now }, wake: make(chan struct{}, 1)}
	outbox.coordinator = p
	dispatch := func(snapshotRaw string, change int, when time.Time) {
		_ = snapshotRaw
		snapshot := initial
		if change == 1 {
			snapshot = changed
		}
		if change == 2 {
			snapshot = next
		}
		if e := s.dispatchUpdateObservation(updateout.Event{Type: "initial", SourceObservedAt: when, SnapshotContract: snapshot}, when, true); e != nil {
			t.Fatal(e)
		}
	}
	dispatch("", 0, at)
	q, e := p.load()
	if e != nil || len(q.Results) != 0 {
		t.Fatal("first trusted revision emitted unsolicited full snapshot", e)
	}
	dispatch("", 1, at.Add(time.Second))
	dispatch("", 2, at.Add(2*time.Second))
	now = at.Add(time.Minute)
	if e = p.step(ctx); e != nil {
		t.Fatal(e)
	}
	q, e = p.load()
	var accepted, unknown int
	for _, row := range q.Results {
		if row.Acknowledged != nil {
			accepted++
		}
		if row.Failure == "unknown" {
			unknown++
		}
	}
	if e != nil || accepted != 1 || unknown != 1 || len(bodies) != 2 || outbox.state.Active.TransmittedContract.EventID != original || !outbox.state.Active.OutcomeUnknown {
		t.Fatalf("false ACK, older block, or legacy side-effect: %d %d %v", accepted, unknown, e)
	}
	now = at.Add(2 * time.Minute)
	if e = p.step(ctx); e != nil || len(bodies) != 3 || !bytes.Equal(bodies[0], bodies[2]) {
		t.Fatal("retry not exact source-to-coordinator bytes", e)
	}
	q, e = p.load()
	for _, row := range q.Results {
		if row.Acknowledged == nil {
			t.Fatal("authentic ingest ACK absent", e)
		}
	}
	// Stop responsibility at ACK: another worker tick is silent even though Woo
	// has no state/receipt and this fixture never implements a destination.
	if e = p.step(ctx); e != nil || len(bodies) != 3 {
		t.Fatal("producer followed destination after intake ACK", e)
	}
	url := "/api/coordinator/v1/products/999900002"
	for _, tc := range []struct {
		token string
		want  int
	}{{"fixture-coordinator-only", 401}, {"fixture-source-read-only", 200}} {
		r := httptest.NewRequest(http.MethodGet, url, nil)
		r.Header.Set("Authorization", "Bearer "+tc.token)
		w := httptest.NewRecorder()
		s.handleCoordinatorSourceProduct(w, r)
		if w.Code != tc.want || (tc.want == 200 && !strings.Contains(w.Body.String(), fmt.Sprintf("%q:10", "total_stock"))) {
			t.Fatalf("read-only credential separation failed %d %s", w.Code, w.Body.String())
		}
	}
	if dst := os.Getenv("PATRIS_COORDINATOR_TEST_FIXTURE_ROOT"); dst != "" {
		for i, body := range bodies[:2] {
			if e := os.WriteFile(filepath.Join(dst, fmt.Sprintf("change-%d.json", i+1)), body, 0600); e != nil {
				t.Fatal(e)
			}
		}
		if e := os.WriteFile(filepath.Join(dst, "source-stock.pub"), stockSigner.Public().(ed25519.PublicKey), 0600); e != nil {
			t.Fatal(e)
		}
	}
}

func TestCoordinatorExternalEd25519ACKFixture(t *testing.T) {
	dir := os.Getenv("PATRIS_COORDINATOR_ED25519_TEST_ROOT")
	if dir == "" {
		t.Skip("no approved isolated Coordinator Ed25519 response samples")
	}
	read := func(name string) []byte {
		t.Helper()
		b, e := os.ReadFile(filepath.Join(dir, name))
		if e != nil {
			t.Fatal(e)
		}
		return b
	}
	body := read("paired-change-3.json")
	raw := read("coordinator-ack-ed25519-signed.json")
	pin := read("coordinator-ack-ed25519-public.raw")
	var source struct {
		Event    string `json:"event_id"`
		Identity struct {
			ID      string `json:"id"`
			Dataset string `json:"dataset"`
		} `json:"source"`
	}
	var ack coordinatorAck
	if canonical.VerifyUniqueJSONFields(raw) != nil || json.Unmarshal(raw, &ack) != nil || json.Unmarshal(body, &source) != nil {
		t.Fatal("invalid fixture files")
	}
	p := coordinatorProducer{source: source.Identity.ID, dataset: source.Identity.Dataset, ackPin: pin}
	entry := coordinatorProducerEntry{EventID: source.Event, BodySHA: coordinatorWireDigest(body)}
	if p.verifyCoordinatorAck(ack, entry) != nil {
		t.Fatal("independent Ed25519 ACK did not match source bytes")
	}
	badCases := map[string]coordinatorAck{}
	bad := ack
	bad.Proof = base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{0x61}, 32))
	badCases["no symmetric proof downgrade"] = bad
	bad = ack
	bad.PayloadSHA = coordinatorWireDigest([]byte("forged body"))
	badCases["wrong source body"] = bad
	bad = ack
	bad.StatusURL = "/v1/handoffs/swapped"
	badCases["wrong scoped receipt resource"] = bad
	for name, b := range badCases {
		t.Run(name, func(t *testing.T) {
			if p.verifyCoordinatorAck(b, entry) == nil {
				t.Fatal("accepted invalid signature or wrong binding")
			}
		})
	}
	wrongPin := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{0x62}, 32)).Public().(ed25519.PublicKey)
	p.ackPin = wrongPin
	if p.verifyCoordinatorAck(ack, entry) == nil {
		t.Fatal("wrong independently provisioned signer accepted")
	}
}

func coordinatorTestSnapshot(t *testing.T, first, second int, at time.Time) *canonical.Envelope {
	t.Helper()
	cfg := canonical.DefaultConfig()
	cfg.SourceID = "patris-office"
	cfg.Pricing.Mode = pricingcatalog.ModeDigitalogic
	cfg.Pricing.Digitalogic.BaseURL = "https://fixture.invalid"
	_, snap, e := canonical.TransformContext(context.Background(), []map[string]any{
		{"Code": "999900001", "ALLANBAR": first, "foreign_price": 5},
		{"Code": "999900002", "ALLANBAR": second, "foreign_price": 7},
	}, "kala.db", cfg, localPatrisCaptureProvider{}, at)
	if e != nil {
		t.Fatal(e)
	}
	return snap
}
