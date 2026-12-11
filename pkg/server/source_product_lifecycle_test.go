package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/atomicdeploy/patris-export/pkg/canonical"
	"github.com/atomicdeploy/patris-export/pkg/recordpipe"
)

const lifecycleFixtureCode = "000002345"
const lifecycleFixtureID = "88ed991a1620c5ef9febfe7799f43952b60db4454eec07627c5cb4ba1cb88aec"

func lifecycleFixture(t *testing.T, binding *sourceLifecycleBinding) (*sourceDeliveryOutbox, *time.Time) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "outbox.json")
	s, _, cfg := sourceDeliveryOutboxTestServer(t, path)
	cfg.SendUpdates.CaptureProductCreations = true
	cfg.Canonical.SourceID = "fixture-office"
	if err := s.config.Replace(cfg); err != nil {
		t.Fatal(err)
	}
	outbox, err := newSourceDeliveryOutboxWithLifecycle(s, path, binding)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 1, 12, 0, 0, 123456789, time.UTC)
	outbox.now = func() time.Time { return now }
	observe := func(products ...canonical.Product) {
		t.Helper()
		snapshot := ackSnapshotAt(t, products, cfg.Canonical.SourceID, now)
		event := sourceSnapshotEvent(recordpipe.Result{Contract: snapshot}, "kala.db", now.Add(-time.Millisecond))
		if err := outbox.enqueueWithObservation(cfg, event, now, now, true); err != nil {
			t.Fatal(err)
		}
	}
	observe(canonical.Product{ProductCode: "100001987"})
	observe(canonical.Product{ProductCode: "100001987"}, canonical.Product{ProductCode: lifecycleFixtureCode})
	return outbox, &now
}

func fixtureLifecycleReceipt(t *testing.T, operation sourceLifecycleOperation, raw []byte, notification string) sourceLifecycleReply {
	t.Helper()
	var request sourceLifecycleRequest
	if err := json.Unmarshal(raw, &request); err != nil {
		t.Fatal(err)
	}
	schema, status := lifecycleStatusReceipt, http.StatusOK
	if operation == lifecycleAdmit {
		schema, status = lifecycleAdmissionReceipt, http.StatusAccepted
	}
	fields := map[string]any{"schema": schema, "ok": true, "event_id": request.EventID, "event_sha256": request.EventSHA256, "admission_state": "committed", "notification_state": notification}
	if operation == lifecycleAdmit {
		fields["disposition"] = "duplicate"
	}
	body, err := json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	return sourceLifecycleReply{Status: status, Body: body}
}

func runLifecycleOnce(t *testing.T, outbox *sourceDeliveryOutbox, wantWork bool) {
	t.Helper()
	worked, err := outbox.processProductLifecycleOnce(context.Background())
	if err != nil || worked != wantWork {
		t.Fatalf("lifecycle work=%v, error=%v; want work=%v", worked, err, wantWork)
	}
}

func TestSourceProductLifecycleWorkerWakesOnlyForDurableNewCodes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "outbox.json")
	s, _, cfg := sourceDeliveryOutboxTestServer(t, path)
	cfg.SendUpdates.CaptureProductCreations = true
	cfg.Canonical.SourceID = "fixture-office"
	if err := s.config.Replace(cfg); err != nil {
		t.Fatal(err)
	}
	called := make(chan sourceLifecycleRequest, 4)
	binding := &sourceLifecycleBinding{scope: "fixture-wp"}
	binding.exchange = func(ctx context.Context, op sourceLifecycleOperation, raw []byte) (sourceLifecycleReply, error) {
		var request sourceLifecycleRequest
		if op != lifecycleAdmit || json.Unmarshal(raw, &request) != nil {
			return sourceLifecycleReply{}, errors.New("unexpected fixture operation")
		}
		retained, err := openSourceProductCreationsWithLifecycle(path+".product-creations.json", binding)
		if err != nil {
			return sourceLifecycleReply{}, err
		}
		record := retained.state.Seen[lifecycleFixtureCode]
		if record == nil || record.Delivery == nil || record.Delivery.State != "probing" || !bytes.Equal(record.Delivery.EventBytes, request.EventBytes) {
			return sourceLifecycleReply{}, errors.New("send preceded the exact durable probing reservation")
		}
		called <- request
		return fixtureLifecycleReceipt(t, op, raw, "not_required"), nil
	}
	o, err := newSourceDeliveryOutboxWithLifecycle(s, path, binding)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	observe := func(products ...canonical.Product) {
		t.Helper()
		snapshot := ackSnapshotAt(t, products, cfg.Canonical.SourceID, now)
		if err := o.captureUnchangedProductObservation(cfg, snapshot, now, now); err != nil {
			t.Fatal(err)
		}
	}
	old := canonical.Product{ProductCode: "100001987"}
	created := canonical.Product{ProductCode: lifecycleFixtureCode}
	observe(old)
	if len(o.lifecycleWake) != 0 {
		t.Fatal("silent baseline generated a lifecycle wake")
	}
	ctx, cancel := context.WithCancel(context.Background())
	var workers sync.WaitGroup
	o.start(ctx, &workers)
	t.Cleanup(func() { cancel(); workers.Wait() })
	observe(old, created)
	select {
	case req := <-called:
		if req.EventID != lifecycleFixtureID || req.EventSHA256 != lifecycleHash(req.EventBytes) {
			t.Fatalf("unexpected exact request identity: %s %s", req.EventID, req.EventSHA256)
		}
	case <-time.After(4 * time.Second):
		t.Fatal("durable capture did not wake the bound lifecycle runner")
	}
	created.Name = "ordinary edit"
	observe(old, created)
	observe(old)
	observe(old, created)
	cancel()
	workers.Wait()
	if len(called) != 0 || o.productCreations.captured != 1 || o.state.Active != nil || o.state.Latest != nil {
		t.Fatal("ordinary update/removal/reappearance changed lifecycle or catalog custody")
	}
}

func TestSourceProductLifecycleWorkerRecoversUncertainReservationOnStart(t *testing.T) {
	const scope = "fixture-wp"
	first := &sourceLifecycleBinding{scope: scope, exchange: func(context.Context, sourceLifecycleOperation, []byte) (sourceLifecycleReply, error) {
		return sourceLifecycleReply{}, errors.New("fixture response lost")
	}}
	o, now := lifecycleFixture(t, first)
	runLifecycleOnce(t, o, true)
	record := o.productCreations.state.Seen[lifecycleFixtureCode]
	if record.Delivery.State != "probing" || record.Delivery.Admissions != 1 {
		t.Fatal("fixture did not leave an uncertain reservation")
	}
	call := make(chan sourceLifecycleOperation, 2)
	second := &sourceLifecycleBinding{scope: scope, exchange: func(ctx context.Context, op sourceLifecycleOperation, raw []byte) (sourceLifecycleReply, error) {
		var request sourceLifecycleRequest
		if json.Unmarshal(raw, &request) != nil || request.EventID != record.EventID || request.EventSHA256 != record.Delivery.EventSHA256 || len(request.EventBytes) != 0 {
			return sourceLifecycleReply{}, errors.New("startup issued a non-status request or changed the identity")
		}
		call <- op
		return fixtureLifecycleReceipt(t, op, raw, "not_required"), nil
	}}
	reopened, err := newSourceDeliveryOutboxWithLifecycle(o.server, o.path, second)
	if err != nil {
		t.Fatal(err)
	}
	reopened.now = func() time.Time { return now.Add(time.Hour) }
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); reopened.runProductLifecycle(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
	select {
	case op := <-call:
		if op != lifecycleStatus {
			t.Fatalf("startup replayed uncertain admission: %s", op)
		}
	case <-time.After(4 * time.Second):
		t.Fatal("startup did not check the durable uncertain reservation without a new observation")
	}
	cancel()
	<-done
	if len(call) != 0 || reopened.productCreations.state.Seen[lifecycleFixtureCode].Delivery.State != "committed" {
		t.Fatal("worker did not retain the exact status receipt")
	}
}

func TestSourceProductLifecycleFrozenOriginalAndStatusAfterRestart(t *testing.T) {
	var original []byte
	calls := 0
	binding := &sourceLifecycleBinding{scope: "fixture-wp", exchange: func(ctx context.Context, operation sourceLifecycleOperation, raw []byte) (sourceLifecycleReply, error) {
		calls++
		if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > lifecycleExchangeTimeout {
			t.Fatal("transport was not time-bounded")
		}
		if calls == 1 {
			if operation != lifecycleAdmit {
				t.Fatalf("first operation=%s", operation)
			}
			original = bytes.Clone(raw)
			return sourceLifecycleReply{Status: http.StatusOK}, nil // Generic response is not a receipt.
		}
		if operation != lifecycleStatus || bytes.Contains(raw, []byte("event_base64")) {
			t.Fatalf("unknown admission was not reconciled with an exact bounded status request: %s", raw)
		}
		reply := fixtureLifecycleReceipt(t, operation, raw, "not_required")
		if calls == 2 {
			reply.Body = bytes.Replace(reply.Body, []byte(lifecycleFixtureID), []byte(strings.Repeat("a", 64)), 1)
		}
		return reply, nil
	}}
	outbox, now := lifecycleFixture(t, binding)
	journal := outbox.productCreations
	before := journal.state.Seen[lifecycleFixtureCode]
	if before == nil || before.EventID != lifecycleFixtureID {
		t.Fatalf("wrong durable producer ID: %#v", before)
	}
	catalogBefore, err := os.ReadFile(outbox.path)
	if err != nil {
		t.Fatal(err)
	}
	runLifecycleOnce(t, outbox, true)
	runLifecycleOnce(t, outbox, false) // Persisted backoff, even before restart.
	reopened, err := newSourceDeliveryOutboxWithLifecycle(outbox.server, outbox.path, binding)
	if err != nil {
		t.Fatal(err)
	}
	reopened.now = outbox.now
	*now = now.Add(time.Minute)
	runLifecycleOnce(t, reopened, true)
	if got := reopened.productCreations.state.Seen[lifecycleFixtureCode].Delivery.State; got != "probing" {
		t.Fatalf("wrong ID proved admission: state=%s", got)
	}
	*now = now.Add(time.Minute)
	runLifecycleOnce(t, reopened, true)
	runLifecycleOnce(t, reopened, false)
	final := reopened.productCreations.state.Seen[lifecycleFixtureCode].Delivery
	if final.State != "committed" || final.Notification != "not_required" || final.Admissions != 1 || final.StatusProbes != 2 || calls != 3 ||
		!bytes.Equal(before.Delivery.EventBytes, final.EventBytes) || before.Delivery.EventSHA256 != final.EventSHA256 {
		t.Fatalf("state/identity drift: %#v; calls=%d", final, calls)
	}
	if catalog, err := os.ReadFile(outbox.path); err != nil || !bytes.Equal(catalogBefore, catalog) {
		t.Fatalf("lifecycle modified the existing catalog outbox: %v", err)
	}
	// This exact Go-produced wrapper is used by the frozen independent parser
	// in a source-only compatibility check. It contains only synthetic data.
	t.Logf("LIFECYCLE_FIXTURE_WRAPPER %s", original)
}

func TestSourceProductLifecycleVerifiedAbsenceOnlyAndBoundedSameBytesReplay(t *testing.T) {
	var original []byte
	var admits, probes int
	binding := &sourceLifecycleBinding{scope: "fixture-wp", exchange: func(_ context.Context, operation sourceLifecycleOperation, raw []byte) (sourceLifecycleReply, error) {
		if operation == lifecycleAdmit {
			admits++
			if original == nil {
				original = bytes.Clone(raw)
			} else if !bytes.Equal(original, raw) {
				t.Fatal("retry changed original event bytes or identity")
			}
			return sourceLifecycleReply{}, context.DeadlineExceeded
		}
		probes++
		reply := sourceLifecycleReply{Status: http.StatusNotFound}
		if probes > 1 {
			var request sourceLifecycleRequest
			if err := json.Unmarshal(raw, &request); err != nil {
				t.Fatal(err)
			}
			reply.VerifiedAbsent = &sourceLifecycleAbsence{Scope: "fixture-wp", EventID: request.EventID, EventSHA256: request.EventSHA256}
		}
		return reply, nil
	}}
	outbox, now := lifecycleFixture(t, binding)
	runLifecycleOnce(t, outbox, true)
	*now = now.Add(6 * time.Minute)
	runLifecycleOnce(t, outbox, true)
	if entry := outbox.productCreations.state.Seen[lifecycleFixtureCode].Delivery; entry.State != "probing" || entry.Admissions != 1 {
		t.Fatal("a generic 404 made the event eligible for re-admission")
	}
	for i := 0; i < 6; i++ {
		*now = now.Add(6 * time.Minute)
		wantWork := i < 5
		runLifecycleOnce(t, outbox, wantWork)
	}
	entry := outbox.productCreations.state.Seen[lifecycleFixtureCode].Delivery
	if entry.State != "held" || admits != lifecycleMaxAdmissions || probes != 4 {
		t.Fatalf("exhausted retry did not hold: %s admissions=%d probes=%d", entry.State, admits, probes)
	}
}

func TestSourceProductLifecycleAbsenceProofMustMatchReservation(t *testing.T) {
	for name, invalidate := range map[string]func(*sourceLifecycleReply){
		"wrong scope":  func(r *sourceLifecycleReply) { r.VerifiedAbsent.Scope = "another-wp" },
		"wrong ID":     func(r *sourceLifecycleReply) { r.VerifiedAbsent.EventID = strings.Repeat("a", 64) },
		"wrong hash":   func(r *sourceLifecycleReply) { r.VerifiedAbsent.EventSHA256 = strings.Repeat("a", 64) },
		"wrong status": func(r *sourceLifecycleReply) { r.Status = http.StatusServiceUnavailable },
	} {
		t.Run(name, func(t *testing.T) {
			var admits, probes int
			binding := &sourceLifecycleBinding{scope: "fixture-wp", exchange: func(_ context.Context, operation sourceLifecycleOperation, raw []byte) (sourceLifecycleReply, error) {
				if operation == lifecycleAdmit {
					admits++
					return sourceLifecycleReply{}, context.DeadlineExceeded
				}
				probes++
				var request sourceLifecycleRequest
				if err := json.Unmarshal(raw, &request); err != nil {
					t.Fatal(err)
				}
				reply := sourceLifecycleReply{Status: http.StatusNotFound,
					VerifiedAbsent: &sourceLifecycleAbsence{Scope: "fixture-wp", EventID: request.EventID, EventSHA256: request.EventSHA256}}
				invalidate(&reply)
				return reply, nil
			}}
			outbox, now := lifecycleFixture(t, binding)
			runLifecycleOnce(t, outbox, true)
			for i := 0; i < lifecycleMaxStatusProbes; i++ {
				*now = now.Add(6 * time.Minute)
				runLifecycleOnce(t, outbox, true)
			}
			runLifecycleOnce(t, outbox, false)
			if got := outbox.productCreations.state.Seen[lifecycleFixtureCode].Delivery.State; got != "held" || admits != 1 || probes != lifecycleMaxStatusProbes {
				t.Fatalf("unmatched absence permitted replay or failed to hold: state=%s admissions=%d probes=%d", got, admits, probes)
			}
		})
	}
}

func TestSourceProductLifecycleReceiptWriteFailureResumesStatus(t *testing.T) {
	var outbox *sourceDeliveryOutbox
	var journalPath string
	var calls int
	binding := &sourceLifecycleBinding{scope: "fixture-wp", channels: []string{"telegram"}, exchange: func(_ context.Context, operation sourceLifecycleOperation, raw []byte) (sourceLifecycleReply, error) {
		calls++
		if calls == 1 {
			outbox.productCreations.path = filepath.Join(outbox.path, "blocked.json")
			return fixtureLifecycleReceipt(t, operation, raw, "pending"), nil
		}
		if operation != lifecycleStatus {
			t.Fatal("receipt write failure caused blind replay")
		}
		return fixtureLifecycleReceipt(t, operation, raw, "uncertain"), nil
	}}
	outbox, _ = lifecycleFixture(t, binding)
	journalPath = outbox.productCreations.path
	if _, err := outbox.processProductLifecycleOnce(context.Background()); !errors.Is(err, errSourceProductCreations) {
		t.Fatalf("receipt write error=%v", err)
	}
	outbox.productCreations.path = journalPath
	outbox, err := newSourceDeliveryOutboxWithLifecycle(outbox.server, outbox.path, binding)
	if err != nil {
		t.Fatal(err)
	}
	runLifecycleOnce(t, outbox, true)
	if got := outbox.productCreations.state.Seen[lifecycleFixtureCode].Delivery; got.State != "committed" || got.Notification != "uncertain" || got.Admissions != 1 {
		t.Fatalf("status was not kept separate from provider delivery: %#v", got)
	}
}

func TestSourceProductLifecycleProbeLimitAndInFlightReservation(t *testing.T) {
	var admissions, probes int
	entered := make(chan struct{})
	binding := &sourceLifecycleBinding{scope: "fixture-wp", exchange: func(ctx context.Context, operation sourceLifecycleOperation, _ []byte) (sourceLifecycleReply, error) {
		if operation == lifecycleAdmit {
			admissions++
			close(entered)
			<-ctx.Done()
			return sourceLifecycleReply{}, ctx.Err()
		}
		probes++
		return sourceLifecycleReply{Status: http.StatusServiceUnavailable}, nil
	}}
	outbox, now := lifecycleFixture(t, binding)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		worked, err := outbox.processProductLifecycleOnce(ctx)
		if err == nil && !worked {
			err = errors.New("initial admission was not reserved")
		}
		done <- err
	}()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("transport was not called")
	}
	runLifecycleOnce(t, outbox, false)
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	for i := 0; i < lifecycleMaxStatusProbes; i++ {
		*now = now.Add(6 * time.Minute)
		runLifecycleOnce(t, outbox, true)
	}
	runLifecycleOnce(t, outbox, false)
	if got := outbox.productCreations.state.Seen[lifecycleFixtureCode].Delivery.State; got != "held" || admissions != 1 || probes != lifecycleMaxStatusProbes {
		t.Fatalf("unresolved outcomes were silently retried: %s admissions=%d probes=%d", got, admissions, probes)
	}
}

func TestSourceProductLifecycleNoMigrationOrRebinding(t *testing.T) {
	binding := &sourceLifecycleBinding{scope: "fixture-wp", exchange: func(context.Context, sourceLifecycleOperation, []byte) (sourceLifecycleReply, error) {
		t.Fatal("unconfigured or wrong-scope outbox called a transport")
		return sourceLifecycleReply{}, nil
	}}
	captureOnly, _ := lifecycleFixture(t, nil)
	v3, _ := lifecycleFixture(t, binding)
	runLifecycleOnce(t, captureOnly, false)
	wrong := *binding
	wrong.scope = "other-receiver"
	for _, candidate := range []struct {
		outbox  *sourceDeliveryOutbox
		binding *sourceLifecycleBinding
	}{{captureOnly, binding}, {v3, nil}, {v3, &wrong}} {
		path := candidate.outbox.productCreations.path
		before, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := newSourceDeliveryOutboxWithLifecycle(candidate.outbox.server, candidate.outbox.path, candidate.binding); !errors.Is(err, errSourceProductLifecycleScope) {
			t.Fatalf("existing journal was rebound or migrated: %v", err)
		}
		if after, err := os.ReadFile(path); err != nil || !bytes.Equal(before, after) {
			t.Fatalf("rebind changed previously committed state: %v", err)
		}
	}
	before, err := os.ReadFile(v3.productCreations.path)
	if err != nil {
		t.Fatal(err)
	}
	cfg := v3.server.Config()
	cfg.SendUpdates.CaptureProductCreations = false
	if err := v3.server.config.Replace(cfg); err != nil {
		t.Fatal(err)
	}
	rolledBack, err := newSourceDeliveryOutbox(v3.server, v3.path)
	if err != nil || rolledBack.productCreations != nil || rolledBack.state.Active == nil || rolledBack.state.Latest == nil {
		t.Fatalf("rollback did not retain the ordinary active/latest outbox: %v", err)
	}
	if after, err := os.ReadFile(v3.productCreations.path); err != nil || !bytes.Equal(before, after) {
		t.Fatalf("capture-disabled rollback changed the v3 file: %v", err)
	}
}

func TestSourceProductLifecycleStrictReceipts(t *testing.T) {
	binding := &sourceLifecycleBinding{scope: "fixture-wp", exchange: func(context.Context, sourceLifecycleOperation, []byte) (sourceLifecycleReply, error) {
		return sourceLifecycleReply{}, nil
	}}
	outbox, _ := lifecycleFixture(t, binding)
	record := outbox.productCreations.state.Seen[lifecycleFixtureCode]
	r := fixtureLifecycleReceipt(t, lifecycleAdmit, lifecycleRequest(record, lifecycleAdmit), "not_required")
	if _, ok := verifyLifecycleReceipt(record, lifecycleAdmit, r); !ok {
		t.Fatal("exact receipt rejected")
	}
	for _, body := range [][]byte{
		append([]byte(`{"ok":true,`), r.Body[1:]...),
		append(bytes.Clone(r.Body), []byte(`true`)...),
		bytes.Replace(r.Body, []byte(record.Delivery.EventSHA256), []byte(strings.Repeat("b", 64)), 1),
		bytes.Replace(r.Body, []byte(`"not_required"`), []byte(`"pending"`), 1),
	} {
		r.Body = body
		if _, ok := verifyLifecycleReceipt(record, lifecycleAdmit, r); ok {
			t.Fatalf("invalid receipt confirmed admission: %s", body)
		}
	}
}

func TestSourceProductLifecycleRejectsDuplicateJournalKeys(t *testing.T) {
	binding := &sourceLifecycleBinding{scope: "fixture-wp", exchange: func(context.Context, sourceLifecycleOperation, []byte) (sourceLifecycleReply, error) {
		t.Fatal("opening a malformed journal called a transport")
		return sourceLifecycleReply{}, nil
	}}
	outbox, _ := lifecycleFixture(t, binding)
	path := outbox.productCreations.path
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	original := string(data)
	prefix, ok := strings.CutSuffix(original, "}}")
	if !ok {
		t.Fatal("test expects a persisted seen map")
	}
	if _, err := openSourceProductCreationsWithLifecycle(path, binding); err != nil {
		t.Fatalf("unmodified journal did not open: %v", err)
	}
	for name, invalid := range map[string]string{
		// The escaped key resolves to the same exact Product Code. The second
		// value must never replace a captured, still-unadmitted event with null.
		"seen_null_overwrite": prefix + `,"\u003000002345":null}}`,
		"state_overwrite":     strings.Replace(original, `"state":"pending"`, `"state":"held","state":"pending"`, 1),
		"folded_state_alias":  strings.Replace(original, `"state":"pending"`, `"STATE":"held","state":"pending"`, 1),
	} {
		t.Run(name, func(t *testing.T) {
			if invalid == original {
				t.Fatal("fixture did not introduce a duplicate key")
			}
			bad := filepath.Join(t.TempDir(), "duplicate.json")
			if err := os.WriteFile(bad, []byte(invalid), 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := openSourceProductCreationsWithLifecycle(bad, binding); !errors.Is(err, errSourceProductCreations) {
				t.Fatalf("duplicate keys did not fail closed: %v", err)
			}
			if after, err := os.ReadFile(bad); err != nil || string(after) != invalid {
				t.Fatalf("rejecting a journal rewrote it: %v", err)
			}
		})
	}
}

func TestSourceProductLifecycleJournalPreservesUnicodeScalarKeys(t *testing.T) {
	for _, tc := range []struct {
		name string
		key  string
		want string
	}{
		{name: "lone high", key: `\ud800`},
		{name: "lone low", key: `\udfff`},
		{name: "high followed by high", key: `\ud800\udbff`},
		{name: "high followed by ordinary code unit", key: `\ud800\u0041`},
		{name: "valid surrogate pair", key: `\ud83d\ude00`, want: "😀"},
		{name: "literal replacement scalar", key: "�", want: "�"},
		{name: "escaped replacement scalar", key: `\ufffd`, want: "�"},
		{name: "escaped backslash is literal", key: `\\ud800`, want: `\ud800`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "capture.json")
			body := `{"schema":"patris.source-product-creations/v2","source_id":"fixture-office","dataset":"kala.db","seen":{"` + tc.key + `":null}}`
			if err := os.WriteFile(path, []byte(body), 0600); err != nil {
				t.Fatal(err)
			}
			journal, err := openSourceProductCreations(path)
			if tc.want == "" {
				if !errors.Is(err, errSourceProductCreations) {
					t.Fatalf("malformed code was not rejected: %v", err)
				}
			} else {
				if err != nil {
					t.Fatalf("valid code was rejected: %v", err)
				}
				if _, ok := journal.state.Seen[tc.want]; !ok || len(journal.state.Seen) != 1 {
					t.Fatalf("exact decoded code was not preserved: %#v", journal.state.Seen)
				}
			}
			if after, err := os.ReadFile(path); err != nil || string(after) != body {
				t.Fatalf("opening a companion journal modified the source file: %v", err)
			}
		})
	}
}
