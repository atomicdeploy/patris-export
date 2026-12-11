package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/atomicdeploy/patris-export/pkg/appconfig"
	"github.com/atomicdeploy/patris-export/pkg/canonical"
	"github.com/atomicdeploy/patris-export/pkg/recordpipe"
	"github.com/atomicdeploy/patris-export/pkg/updateout"
	"github.com/gorilla/websocket"
)

const streamTestToken = "fixture-only-long-generated-token-not-a-secret"
const streamTestTokenEnv = "PATRIS_FIXTURE_LIFECYCLE_STREAM"
const streamTestConsumer = "fixture-office-broker"

func creationStreamFixture(t *testing.T) (*Server, string, appconfig.Config, *canonical.Envelope, time.Time) {
	t.Helper()
	s, path, cfg, baseline, start := protectedRuntimeFixture(t, "https://owner.invalid")
	cfg.SendUpdates.LifecycleStream = &updateout.LifecycleStreamConfig{Enabled: true, ConsumerID: streamTestConsumer, TokenEnv: streamTestTokenEnv}
	t.Setenv(streamTestTokenEnv, streamTestToken)
	if err := s.config.Replace(cfg); err != nil {
		t.Fatal(err)
	}
	o, err := newSourceDeliveryOutbox(s, path)
	if err != nil {
		t.Fatal(err)
	}
	s.sourceDeliveryOutbox = o
	return s, path, cfg, baseline, start
}

func observeCreationStreamFixture(t *testing.T, o *sourceDeliveryOutbox, cfg appconfig.Config, snapshot *canonical.Envelope, at time.Time) {
	t.Helper()
	event := sourceSnapshotEvent(recordpipe.Result{Contract: snapshot}, "kala.db", at)
	if err := o.enqueueWithObservation(cfg, event, at, at, true); err != nil {
		t.Fatal(err)
	}
}

func creationStreamTestDial(t *testing.T, url string, header http.Header, status int) *websocket.Conn {
	t.Helper()
	dialer := websocket.Dialer{Subprotocols: []string{productLifecycleWebSocketProtocol}, HandshakeTimeout: 2 * time.Second}
	conn, res, err := dialer.Dial(url, header)
	if status != http.StatusSwitchingProtocols {
		if conn != nil {
			_ = conn.Close()
		}
		if err == nil || res == nil || res.StatusCode != status {
			t.Fatalf("want HTTP %d: response %v, err %v", status, res, err)
		}
		_ = res.Body.Close()
		return nil
	}
	if err != nil || conn.Subprotocol() != productLifecycleWebSocketProtocol {
		t.Fatalf("failed lifecycle upgrade: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func subscribeCreationStreamFixture(t *testing.T, conn *websocket.Conn, sourceID string) sourceCreationStreamHello {
	t.Helper()
	if err := conn.WriteJSON(sourceCreationStreamSubscription{sourceCreationStreamSchema, "subscribe", streamTestConsumer, sourceID, "kala.db"}); err != nil {
		t.Fatal(err)
	}
	raw := readCreationStreamFixture(t, conn)
	var hello sourceCreationStreamHello
	if err := json.Unmarshal(raw, &hello); err != nil || hello.Type != "hello" || hello.SourceID != sourceID || hello.ConsumerID != streamTestConsumer {
		t.Fatalf("bad hello: %s (%v)", raw, err)
	}
	return hello
}

func readCreationStreamFixture(t *testing.T, conn *websocket.Conn) []byte {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	kind, data, err := conn.ReadMessage()
	if kind != websocket.TextMessage || err != nil {
		t.Fatalf("read text frame: %v", err)
	}
	return data
}

func waitCreationStreamClosed(t *testing.T, conn *websocket.Conn, o *sourceDeliveryOutbox) {
	t.Helper()
	_ = conn.Close()
	deadline := time.Now().Add(3 * time.Second)
	for {
		o.mu.Lock()
		busy := o.streamConnected
		o.mu.Unlock()
		if !busy {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("connection never released")
		}
		time.Sleep(time.Millisecond)
	}
}

func TestCreationStreamNativeCaptureBeforeWooAndReadOnlyReconnect(t *testing.T) {
	s, path, cfg, baseline, start := creationStreamFixture(t)
	o := s.sourceDeliveryOutbox
	h := httptest.NewServer(http.HandlerFunc(s.handleWebSocket))
	defer h.Close()
	url := "ws" + strings.TrimPrefix(h.URL, "http") + "/ws"
	auth := http.Header{"Authorization": {"Bearer " + streamTestToken}}
	creationStreamTestDial(t, url, auth, http.StatusServiceUnavailable) // never expose a pre-baseline projection
	observeCreationStreamFixture(t, o, cfg, baseline, start)
	if !s.creationStreamAvailable() || o.state.Active != nil || o.productCreations.state.Stream.Tail != 0 {
		t.Fatal("silent baseline created work or failed to enroll the stream")
	}
	creationStreamTestDial(t, url, nil, http.StatusUnauthorized)
	browser := auth.Clone()
	browser.Set("Origin", "https://other.invalid")
	creationStreamTestDial(t, url, browser, http.StatusForbidden)
	creationStreamTestDial(t, url+"?cursor=0", auth, http.StatusForbidden)
	badScope := creationStreamTestDial(t, url, auth, http.StatusSwitchingProtocols)
	if err := badScope.WriteJSON(sourceCreationStreamSubscription{sourceCreationStreamSchema, "subscribe", streamTestConsumer, "other-source", "kala.db"}); err != nil {
		t.Fatal(err)
	}
	_ = badScope.SetReadDeadline(time.Now().Add(time.Second))
	if _, _, err := badScope.ReadMessage(); !websocket.IsCloseError(err, websocket.ClosePolicyViolation) {
		t.Fatalf("wrong scope obtained stream: %v", err)
	}
	waitCreationStreamClosed(t, badScope, o)
	conn := creationStreamTestDial(t, url, auth, http.StatusSwitchingProtocols)
	if hello := subscribeCreationStreamFixture(t, conn, baseline.Source.ID); hello.Cursor != 0 || hello.LastReceipt != nil {
		t.Fatal("cursor advanced before a creation")
	}
	creationStreamTestDial(t, url, auth, http.StatusConflict)

	part := canonical.Product{ProductCode: lifecycleFixtureCode, Name: "برد نسخهٔ اصلی", Unit: "عدد"}
	future := canonical.Product{ProductCode: "000023456", Name: "fixture two"}
	first := ackSnapshotAt(t, []canonical.Product{future, part, baseline.Products[0]}, cfg.Canonical.SourceID, start.Add(time.Second))
	observeCreationStreamFixture(t, o, cfg, first, start.Add(time.Second))
	readOffer := readCreationStreamFixture(t, conn)
	var offer sourceCreationStreamFrame
	if json.Unmarshal(readOffer, &offer) != nil || offer.Type != "creation" || offer.Cursor != 1 ||
		offer.Original.EventID != lifecycleFixtureID || offer.Original.EventSHA256 != lifecycleHash(offer.Original.EventBytes) ||
		offer.Capture.SnapshotID != first.EventID || offer.Capture.GeneratedAt != first.GeneratedAt ||
		offer.Product.Title != part.Name || bytes.Contains(readOffer, []byte("private_first_row")) ||
		bytes.Contains(readOffer, []byte("catalog_anchor")) || bytes.Contains(readOffer, []byte("fixture two")) {
		t.Fatalf("bad direct first capture or leaked other projection: %s", readOffer)
	}
	o.mu.Lock()
	event := o.productCreations.state.Seen[part.ProductCode]
	active := o.state.Active
	if event.CatalogAnchor != "" || active == nil || active.Attempts != 0 ||
		o.productCreations.state.Stream.OfferedFrameSHA != lifecycleHash(readOffer) {
		t.Error("offer needed WordPress or was not reserved before writing")
	}
	o.mu.Unlock()
	// Latest catalog reuse/edits do not replace the first event/facts.
	part.Name = "changed after first capture"
	next := ackSnapshotAt(t, []canonical.Product{part, baseline.Products[0]}, cfg.Canonical.SourceID, start.Add(2*time.Second))
	observeCreationStreamFixture(t, o, cfg, next, start.Add(2*time.Second))
	reappeared := ackSnapshotAt(t, []canonical.Product{part, future, baseline.Products[0]}, cfg.Canonical.SourceID, start.Add(3*time.Second))
	observeCreationStreamFixture(t, o, cfg, reappeared, start.Add(3*time.Second))
	wrong := sourceCreationStreamAck{sourceCreationStreamSchema, "ack", 1, offer.Original.EventID, offer.Original.EventSHA256, strings.Repeat("a", 64), "committed"}
	if err := conn.WriteJSON(wrong); err != nil {
		t.Fatal(err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(time.Second))
	if _, _, err := conn.ReadMessage(); !websocket.IsCloseError(err, websocket.ClosePolicyViolation) {
		t.Fatalf("wrong ACK was accepted: %v", err)
	}
	waitCreationStreamClosed(t, conn, o)

	reopened, err := newSourceDeliveryOutbox(s, path)
	if err != nil {
		t.Fatal(err)
	}
	// A fresh server owns the reopened state; no handler sees a switched
	// outbox pointer and the production restart path uses the same opener.
	restored := &Server{sourceDeliveryOutbox: reopened}
	restarted := httptest.NewServer(http.HandlerFunc(restored.handleWebSocket))
	defer restarted.Close()
	restartedURL := "ws" + strings.TrimPrefix(restarted.URL, "http") + "/ws"
	conn = creationStreamTestDial(t, restartedURL, auth, http.StatusSwitchingProtocols)
	if hello := subscribeCreationStreamFixture(t, conn, baseline.Source.ID); hello.Cursor != 0 {
		t.Fatal("unknown delivery advanced the cursor on restart")
	}
	statusBytes := readCreationStreamFixture(t, conn)
	var selector sourceCreationStreamStatus
	if json.Unmarshal(statusBytes, &selector) != nil || selector.Type != "receipt_required" || selector.Cursor != 1 ||
		selector.EventID != offer.Original.EventID || selector.EventSHA != offer.Original.EventSHA256 ||
		selector.FrameSHA != lifecycleHash(readOffer) || bytes.Contains(statusBytes, []byte("event_base64")) {
		t.Fatalf("unknown delivery replayed its original bytes: %s", statusBytes)
	}
	ack := sourceCreationStreamAck{sourceCreationStreamSchema, "ack", selector.Cursor, selector.EventID, selector.EventSHA, selector.FrameSHA, "committed"}
	if err := conn.WriteJSON(ack); err != nil {
		t.Fatal(err)
	}
	if raw := readCreationStreamFixture(t, conn); !bytes.Contains(raw, []byte(`"type":"acknowledged"`)) {
		t.Fatalf("missing commit confirmation: %s", raw)
	}
	second := readCreationStreamFixture(t, conn)
	if json.Unmarshal(second, &offer) != nil || offer.Type != "creation" || offer.Cursor != 2 || offer.Original.EventID == lifecycleFixtureID {
		t.Fatalf("second product didn't advance exactly once: %s", second)
	}
	ack2 := sourceCreationStreamAck{sourceCreationStreamSchema, "ack", 2, offer.Original.EventID, offer.Original.EventSHA256, lifecycleHash(second), "committed"}
	if err := conn.WriteJSON(ack2); err != nil {
		t.Fatal(err)
	}
	readCreationStreamFixture(t, conn)
	waitCreationStreamClosed(t, conn, reopened)
	final, err := newSourceDeliveryOutbox(s, path)
	if err != nil {
		t.Fatal(err)
	}
	state := final.productCreations.state
	if state.Stream.Acked != 2 || *state.Stream.LastReceipt != ack2 || state.Stream.Tail != 2 ||
		state.Seen[part.ProductCode].Witness.PublicFactsJSON == "" || strings.Contains(state.Seen[part.ProductCode].Witness.PublicFactsJSON, part.Name) ||
		state.Seen[part.ProductCode].CatalogAnchor != "" || final.state.Active.Attempts != 0 || final.state.Latest == nil {
		t.Fatal("stream advanced or rewrote unrelated Woo/capture state")
	}
	if raw, _, err := final.nextCreationStreamFrame(); err != nil || raw != nil {
		t.Fatal("already acknowledged event was reoffered")
	}
}

func TestCreationStreamValidationAndFailedAtomicReservation(t *testing.T) {
	s, path, cfg, baseline, start := creationStreamFixture(t)
	o := s.sourceDeliveryOutbox
	r := httptest.NewRequest(http.MethodGet, "/ws", nil)
	r.RemoteAddr = "172.16.0.20:12345"
	r.Header.Set("X-Forwarded-Proto", "https")
	if trustedCreationStreamTransport(r) {
		t.Fatal("plaintext LAN or spoofable forwarded header trusted")
	}
	r = httptest.NewRequest(http.MethodGet, "https://fixture.invalid/ws", nil)
	if !trustedCreationStreamTransport(r) {
		t.Fatal("TLS rejected")
	}
	if browserConfig(cfg).Config.SendUpdates.LifecycleStream != nil {
		t.Fatal("private stream config exposed to viewer")
	}
	for _, update := range []func(*appconfig.Config){
		func(c *appconfig.Config) { c.SendUpdates.LifecycleStream.TokenEnv = sourceDeliveryOutboxTestSecretEnv },
		func(c *appconfig.Config) { c.SendUpdates.LifecycleStream.TokenEnv = "PATRIS_FIXTURE_UNSET_CREATION" },
		func(c *appconfig.Config) { c.SendUpdates.LifecycleStream.ConsumerID = "" },
	} {
		cloned := s.Config()
		update(&cloned)
		if _, err := protectedCreationStreamConfig(cloned); !errors.Is(err, errSourceProductLifecycleScope) {
			t.Fatalf("invalid stream config accepted: %v", err)
		}
	}
	observeCreationStreamFixture(t, o, cfg, baseline, start)
	newProduct := ackSnapshotAt(t, append(baseline.Products, canonical.Product{ProductCode: lifecycleFixtureCode}), cfg.Canonical.SourceID, start.Add(time.Second))
	observeCreationStreamFixture(t, o, cfg, newProduct, start.Add(time.Second))
	original := o.productCreations.path
	originalBytes, err := os.ReadFile(original)
	if err != nil {
		t.Fatal(err)
	}
	blockedDir := filepath.Join(t.TempDir(), "no-file-here")
	if err := os.Mkdir(blockedDir, 0700); err != nil {
		t.Fatal(err)
	}
	o.productCreations.path = blockedDir
	if raw, _, err := o.nextCreationStreamFrame(); err == nil || raw != nil || o.productCreations.state.Stream.OfferedFrameSHA != "" {
		t.Fatal("failed persistence did not prevent the original offer")
	}
	currentBytes, err := os.ReadFile(original)
	if err != nil || !bytes.Equal(originalBytes, currentBytes) {
		t.Fatal("failed persistence overwrote startup custody")
	}
	o.productCreations.path = original
	raw, recovery, err := o.nextCreationStreamFrame()
	if err != nil || raw == nil || recovery {
		t.Fatal("qualified offer failed after custody restored", err)
	}
	record := o.productCreations.state.Seen[lifecycleFixtureCode]
	ack := sourceCreationStreamAck{sourceCreationStreamSchema, "ack", 1, record.EventID, record.Delivery.EventSHA256, lifecycleHash(raw), "committed"}
	o.productCreations.path = blockedDir
	if err := o.acknowledgeCreationStream(ack); err == nil || o.productCreations.state.Stream.Acked != 0 {
		t.Fatal("failed ACK persistence advanced the cursor")
	}
	reopened, err := newSourceDeliveryOutbox(s, path)
	if err != nil {
		t.Fatal(err)
	}
	if pending, recovery, err := reopened.nextCreationStreamFrame(); err != nil || !recovery || !bytes.Contains(pending, []byte("receipt_required")) {
		t.Fatal("restart did not preserve the original unresolved offer", err)
	}
	// The first process reserved the offer but no client ever received its
	// bytes. Exact broker-proven absence can read the original on reconnect.
	restored := &Server{sourceDeliveryOutbox: reopened}
	h := httptest.NewServer(http.HandlerFunc(restored.handleWebSocket))
	defer h.Close()
	url := "ws" + strings.TrimPrefix(h.URL, "http") + "/ws"
	auth := http.Header{"Authorization": {"Bearer " + streamTestToken}}
	conn := creationStreamTestDial(t, url, auth, http.StatusSwitchingProtocols)
	subscribeCreationStreamFixture(t, conn, baseline.Source.ID)
	readCreationStreamFixture(t, conn)
	unacquired := ack
	unacquired.Type, unacquired.AdmissionState = "resume", "absent"
	bad := unacquired
	bad.EventSHA = strings.Repeat("a", 64)
	if _, err := reopened.resumeCreationStreamFrame(bad); !errors.Is(err, errSourceCreationStreamAck) {
		t.Fatal("changed original identity received resume")
	}
	if err := conn.WriteJSON(unacquired); err != nil {
		t.Fatal(err)
	}
	if recovered := readCreationStreamFixture(t, conn); !bytes.Equal(recovered, raw) {
		t.Fatal("crash-before-receive recovery did not preserve exact bytes")
	}
	if err := conn.WriteJSON(unacquired); err != nil {
		t.Fatal(err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(time.Second))
	if _, _, err := conn.ReadMessage(); !websocket.IsCloseError(err, websocket.ClosePolicyViolation) {
		t.Fatalf("resume was not bounded per connection: %v", err)
	}
	waitCreationStreamClosed(t, conn, reopened)
	conn = creationStreamTestDial(t, url, auth, http.StatusSwitchingProtocols)
	subscribeCreationStreamFixture(t, conn, baseline.Source.ID)
	readCreationStreamFixture(t, conn)
	if err := conn.WriteJSON(ack); err != nil {
		t.Fatal(err)
	}
	readCreationStreamFixture(t, conn)
	waitCreationStreamClosed(t, conn, reopened)
	if reopened.productCreations.state.Stream.Acked != 1 {
		t.Fatal("recovering never-received bytes did not allow an exact eventual ACK")
	}
	// Old binaries cannot consume the extended state with capture enabled;
	// the new server also refuses to promote a different consumer over it.
	other := s.Config()
	other.SendUpdates.LifecycleStream.ConsumerID = "other-fixture"
	if err := s.config.Replace(other); err != nil {
		t.Fatal(err)
	}
	if _, err := newSourceDeliveryOutbox(s, path); !errors.Is(err, errSourceProductLifecycleScope) {
		t.Fatalf("different consumer replaced the journal epoch: %v", err)
	}
}

func TestCreationStreamTelegramGrantIsExplicitAndImmutable(t *testing.T) {
	for _, telegram := range []bool{false, true} {
		name := "notifications-off"
		if telegram {
			name = "telegram-opt-in"
		}
		t.Run(name, func(t *testing.T) {
			s, path, _, baseline, start := creationStreamFixture(t)
			cfg := s.Config()
			cfg.SendUpdates.LifecycleStream.NotifyTelegram = telegram
			if err := s.config.Replace(cfg); err != nil {
				t.Fatal(err)
			}
			// Exercise the exact production constructor before baseline/capture.
			outbox, err := newSourceDeliveryOutbox(s, path)
			if err != nil {
				t.Fatal(err)
			}
			observeCreationStreamFixture(t, outbox, cfg, baseline, start)
			if outbox.productCreations.state.Stream.TelegramGranted != telegram || outbox.productCreations.state.Stream.Tail != 0 {
				t.Fatal("baseline did not pin the explicit grant silently")
			}
			current := ackSnapshotAt(t, append(baseline.Products, canonical.Product{ProductCode: lifecycleFixtureCode}), cfg.Canonical.SourceID, start.Add(time.Second))
			observeCreationStreamFixture(t, outbox, cfg, current, start.Add(time.Second))
			raw, receiptOnly, err := outbox.nextCreationStreamFrame()
			var offer sourceCreationStreamFrame
			var event sourceLifecycleEvent
			if err != nil || receiptOnly || json.Unmarshal(raw, &offer) != nil ||
				json.Unmarshal(offer.Original.EventBytes, &event) != nil ||
				!creationStreamChannelsMatch(event.Channels, telegram) || event.Channels == nil ||
				event.EventID != lifecycleFixtureID || offer.Original.EventSHA256 != lifecycleHash(offer.Original.EventBytes) {
				t.Fatalf("unexpected immutable direct creation: %s (%v)", raw, err)
			}
			journal := outbox.productCreations.path
			original, err := os.ReadFile(journal)
			if err != nil {
				t.Fatal(err)
			}
			restarted, err := newSourceDeliveryOutbox(s, path)
			if err != nil {
				t.Fatal(err)
			}
			recovered := restarted.productCreations.state.Seen[lifecycleFixtureCode]
			if !bytes.Equal(recovered.Delivery.EventBytes, offer.Original.EventBytes) {
				t.Fatal("restart rewrote original event bytes")
			}
			changed := s.Config()
			changed.SendUpdates.LifecycleStream.NotifyTelegram = !telegram
			if err := validateRuntimeConfigTransition(cfg, changed, true); err == nil {
				t.Fatal("hot reload changed the channel policy")
			}
			if err := s.config.Replace(changed); err != nil {
				t.Fatal(err)
			}
			if _, err := newSourceDeliveryOutbox(s, path); !errors.Is(err, errSourceProductLifecycleScope) {
				t.Fatalf("different grant took existing epoch custody: %v", err)
			}
			if telegram {
				changed.SendUpdates.LifecycleStream = nil
				if err := s.config.Replace(changed); err != nil {
					t.Fatal(err)
				}
				if _, err := newSourceDeliveryOutbox(s, path); !errors.Is(err, errSourceProductLifecycleScope) {
					t.Fatalf("granted epoch fell back to silent capture: %v", err)
				}
			}
			if after, err := os.ReadFile(journal); err != nil || !bytes.Equal(after, original) {
				t.Fatal("rejected enrollment rewrote the prior event or receipt")
			}
		})
	}
}

func TestCreationStreamTelegramGrantRequiresProtectedStream(t *testing.T) {
	s, path, _, _, _ := creationStreamFixture(t)
	for _, hasCreationLink := range []bool{true, false} {
		cfg := s.Config()
		if !hasCreationLink {
			cfg.SendUpdates.CreationLink = nil
		}
		cfg.SendUpdates.LifecycleStream.Enabled = false
		cfg.SendUpdates.LifecycleStream.NotifyTelegram = true
		if err := s.config.Replace(cfg); err != nil {
			t.Fatal(err)
		}
		if _, err := newSourceDeliveryOutbox(s, path); !errors.Is(err, errSourceProductLifecycleScope) {
			t.Fatalf("notification grant without an active protected stream was accepted: %v", err)
		}
	}
	if _, err := os.Stat(path + ".product-creations.json"); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("rejected deployment created a journal")
	}
}
