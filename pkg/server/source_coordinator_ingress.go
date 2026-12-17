package server

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/atomicdeploy/patris-export/pkg/appconfig"
	"github.com/atomicdeploy/patris-export/pkg/canonical"
	"github.com/atomicdeploy/patris-export/pkg/recorddiff"
	"github.com/atomicdeploy/patris-export/pkg/updateout"
)

const coordinatorIntakeSchema = "digitalogic.coordinator-intake.v1"
const coordinatorProducerSchema = "digitalogic.patris-coordinator-producer.v1"
const coordinatorProducerLimit = 48 << 20

var errCoordinatorProducer = errors.New("protected coordinator handoff unavailable")
var coordinatorEnvName = regexp.MustCompile("^[A-Z_][A-Z0-9_]*$")
var coordinatorSourceAtom = regexp.MustCompile("^[A-Za-z0-9._:-]{1,128}$")

type coordinatorAck struct {
	Schema     string `json:"schema"`
	Status     string `json:"status"`
	HandoffID  string `json:"handoff_id"`
	EventID    string `json:"event_id"`
	PayloadSHA string `json:"payload_sha256"`
	AcceptedAt string `json:"accepted_at"`
	StatusURL  string `json:"status_url"`
	Proof      string `json:"proof"`
}
type coordinatorProducerEntry struct {
	EventID, Revision, BodySHA string
	Body                       []byte
	ObservedAt                 time.Time
	Acknowledged               *coordinatorAck
	Failure                    string
	RetryAt                    time.Time
}
type coordinatorProducerState struct {
	Schema, Source, Dataset, Peer string
	ObservedAt                    time.Time
	SnapshotID, Revision          string
	Rows                          map[string]string
	Results                       map[string]coordinatorProducerEntry
}
type coordinatorProducer struct {
	mu                              sync.Mutex
	path                            string
	endpoint, token, readToken      string
	ackPin                          ed25519.PublicKey
	stockSigner                     ed25519.PrivateKey
	source, dataset, peer, baseline string
	client                          *http.Client
	now                             func() time.Time
	wake                            chan struct{}
	snapshot                        *canonical.Envelope // query-only current admitted local observation
}

func makeCoordinatorProducer(cfg appconfig.Config, path string) (*coordinatorProducer, error) {
	c := cfg.SendUpdates.CoordinatorIngress
	if c == nil || !c.Enabled {
		return nil, nil
	}
	u, e := url.Parse(c.URL)
	if e != nil || !protectedCreationLinkHTTPS(u) || u.Path != "/v1/handoffs" ||
		(cfg.SendUpdates.LifecycleStream != nil && (cfg.SendUpdates.LifecycleStream.StageTrackedWoo || cfg.SendUpdates.LifecycleStream.TrackWooEvidence)) ||
		!cfg.SendUpdates.Enabled || !cfg.Server.Watch || !cfg.Canonical.Enabled || !cfg.Canonical.HashesEnabled() || cfg.Database.Raw || cfg.Convert.Raw ||
		cfg.Canonical.SourceID != c.SourceID || !coordinatorSourceAtom.MatchString(c.SourceID) || !coordinatorSourceAtom.MatchString(c.Dataset) || !validDiscoveryDigest(c.InitialRevision) || !validDiscoveryDigest(c.TLSSPKISHA256) ||
		!coordinatorEnvName.MatchString(c.TokenEnv) || !coordinatorEnvName.MatchString(c.ReadTokenEnv) || c.TokenEnv == c.ReadTokenEnv ||
		c.TokenEnv == cfg.SendUpdates.ProductSyncSecretEnv || c.ReadTokenEnv == cfg.SendUpdates.ProductSyncSecretEnv || !filepath.IsAbs(path) {
		return nil, errCoordinatorProducer
	}
	token, readToken := strings.TrimSpace(os.Getenv(c.TokenEnv)), strings.TrimSpace(os.Getenv(c.ReadTokenEnv))
	rawAck, ackDecode := base64.RawURLEncoding.Strict().DecodeString(c.AckPublicKey)
	if ackDecode != nil || len(rawAck) != ed25519.PublicKeySize || token == "" || readToken == "" || token == readToken || strings.ContainsAny(token+readToken, "\r\n") {
		return nil, errCoordinatorProducer
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	transport.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12, ServerName: u.Hostname(), VerifyConnection: func(s tls.ConnectionState) error {
		if len(s.VerifiedChains) == 0 || len(s.PeerCertificates) == 0 || fmt.Sprintf("sha256:%x", sha256.Sum256(s.PeerCertificates[0].RawSubjectPublicKeyInfo)) != c.TLSSPKISHA256 {
			return errCoordinatorProducer
		}
		return nil
	}}
	if c.TLSClientIdentityFileEnv != "" {
		identityEnv := c.TLSClientIdentityFileEnv
		if !coordinatorEnvName.MatchString(identityEnv) || identityEnv == c.TokenEnv || identityEnv == c.ReadTokenEnv ||
			identityEnv == c.StockFactSignerFileEnv || identityEnv == cfg.SendUpdates.ProductSyncSecretEnv {
			return nil, errCoordinatorProducer
		}
		cert, err := loadCoordinatorClientIdentity(os.Getenv(identityEnv))
		if err != nil {
			return nil, err
		}
		transport.TLSClientConfig.Certificates = []tls.Certificate{cert}
	}
	peer := coordinatorWireDigest([]byte(c.URL + "\x00" + c.TLSSPKISHA256 + "\x00" + c.AckPublicKey))
	p := &coordinatorProducer{path: path, endpoint: c.URL, token: token, readToken: readToken, ackPin: bytes.Clone(rawAck), source: c.SourceID, dataset: c.Dataset, peer: peer, baseline: c.InitialRevision,
		client: &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}, now: time.Now, wake: make(chan struct{}, 1)}
	if c.StockFactSignerFileEnv != "" || c.StockFactPublicKey != "" {
		if !coordinatorEnvName.MatchString(c.StockFactSignerFileEnv) || c.StockFactSignerFileEnv == c.TokenEnv || c.StockFactSignerFileEnv == c.ReadTokenEnv ||
			c.StockFactSignerFileEnv == cfg.SendUpdates.ProductSyncSecretEnv {
			return nil, errCoordinatorProducer
		}
		p.stockSigner, e = openCoordinatorStockFactSigner(os.Getenv(c.StockFactSignerFileEnv), c.StockFactPublicKey, p.ackPin)
		if e != nil {
			return nil, e
		}
	}
	if _, e = p.load(); e != nil {
		return nil, e
	}
	return p, nil
}
func (p *coordinatorProducer) load() (coordinatorProducerState, error) {
	zero := coordinatorProducerState{Schema: coordinatorProducerSchema, Source: p.source, Dataset: p.dataset, Peer: p.peer, Rows: map[string]string{}, Results: map[string]coordinatorProducerEntry{}}
	f, e := os.Open(p.path)
	if errors.Is(e, os.ErrNotExist) {
		return zero, nil
	}
	if e != nil {
		return zero, e
	}
	defer f.Close()
	raw, e := io.ReadAll(io.LimitReader(f, coordinatorProducerLimit+1))
	var got coordinatorProducerState
	if e != nil || len(raw) > coordinatorProducerLimit || canonical.VerifyUniqueJSONFields(raw) != nil || json.Unmarshal(raw, &got) != nil ||
		got.Schema != zero.Schema || got.Source != p.source || got.Dataset != p.dataset || got.Peer != p.peer || got.Rows == nil || got.Results == nil ||
		got.ObservedAt.IsZero() || !validDiscoveryDigest(got.SnapshotID) || !validDiscoveryDigest(got.Revision) {
		return zero, errCoordinatorProducer
	}
	for key, r := range got.Results {
		if key != r.EventID || !validDiscoveryDigest(key) || !validDiscoveryDigest(r.Revision) || (!validDiscoveryDigest(r.BodySHA) || (r.Acknowledged == nil && r.BodySHA != coordinatorWireDigest(r.Body))) ||
			(r.Acknowledged != nil && p.verifyCoordinatorAck(*r.Acknowledged, r) != nil) {
			return zero, errCoordinatorProducer
		}
	}
	return got, nil
}
func (p *coordinatorProducer) save(s coordinatorProducerState) error {
	return persistSourceDeliveryState(p.path, ".patris-coordinator-*.tmp", s, coordinatorProducerLimit, errCoordinatorProducer)
}

// observe compares the admitted source facts against their own durable prior
// index, not against Woo. A restart can reproduce missed product changes
// without emitting a full initial snapshot. Missing/excluded rows never infer
// a remote deletion: that requires a separately agreed explicit tombstone API.
func (p *coordinatorProducer) observe(snapshot *canonical.Envelope, at time.Time) error {
	if at.IsZero() || canonical.ValidateEnvelopeIdentity(snapshot) != nil || snapshot.InputMode != canonical.InputModePatrisInputs ||
		snapshot.Source.ID != p.source || snapshot.Source.Dataset != p.dataset {
		return errCoordinatorProducer
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	state, e := p.load()
	if e != nil {
		return e
	}
	initial := state.ObservedAt.IsZero()
	if initial && snapshot.Source.Revision != p.baseline {
		return errCoordinatorProducer
	}
	if !initial && !at.After(state.ObservedAt) {
		if at.Equal(state.ObservedAt) && snapshot.EventID == state.SnapshotID {
			p.snapshot = snapshot
			return nil
		}
		return errCoordinatorProducer
	}
	changes := recorddiff.ChangeSet{KeyField: "product_code"}
	for _, row := range snapshot.Products {
		if !initial && state.Rows[row.ProductCode] != row.RecordHash {
			changes.Added = append(changes.Added, map[string]any{"product_code": row.ProductCode})
		}
		state.Rows[row.ProductCode] = row.RecordHash
	}
	if len(changes.Added) > 0 {
		out := canonical.ChangeEnvelope(snapshot, &changes)
		body, e := encodeCoordinatorProducerBody(out, p.stockSigner)
		if e != nil {
			return e
		}
		candidate := coordinatorProducerEntry{EventID: out.EventID, Revision: out.Source.Revision, BodySHA: coordinatorWireDigest(body), Body: body, ObservedAt: at.UTC()}
		if old, ok := state.Results[out.EventID]; ok && old.BodySHA != candidate.BodySHA {
			return errCoordinatorProducer
		}
		if _, ok := state.Results[out.EventID]; !ok {
			state.Results[out.EventID] = candidate
		}
	}
	state.ObservedAt = at.UTC()
	state.SnapshotID = snapshot.EventID
	state.Revision = snapshot.Source.Revision
	if e = p.save(state); e != nil {
		return e
	}
	p.snapshot = snapshot
	select {
	case p.wake <- struct{}{}:
	default:
	}
	return nil
}

func (p *coordinatorProducer) verifyCoordinatorAck(a coordinatorAck, e coordinatorProducerEntry) error {
	idBytes, _ := json.Marshal([]string{p.source, p.dataset, e.EventID})
	if a.HandoffID != coordinatorWireDigest(idBytes) || len(p.ackPin) != ed25519.PublicKeySize {
		return errCoordinatorProducer
	}
	proof, decodeErr := base64.RawURLEncoding.Strict().DecodeString(a.Proof)
	fields := map[string]string{"schema": a.Schema, "status": a.Status, "handoff_id": a.HandoffID, "event_id": a.EventID,
		"payload_sha256": a.PayloadSHA, "accepted_at": a.AcceptedAt, "status_url": a.StatusURL}
	wire, _ := json.Marshal(fields)
	if decodeErr != nil || len(proof) != ed25519.SignatureSize ||
		!ed25519.Verify(p.ackPin, coordinatorSignedMessage(coordinatorIntakeSchema, wire), proof) {
		return errCoordinatorProducer
	}
	if a.Schema != coordinatorIntakeSchema || a.Status != "accepted" || a.EventID != e.EventID || a.PayloadSHA != e.BodySHA ||
		!validDiscoveryDigest(a.HandoffID) || a.StatusURL != "/v1/handoffs/"+a.HandoffID {
		return errCoordinatorProducer
	}
	t, err := time.Parse(time.RFC3339Nano, a.AcceptedAt)
	if err != nil || t.IsZero() || !strings.HasSuffix(a.AcceptedAt, "Z") {
		return errCoordinatorProducer
	}
	return nil
}

func (p *coordinatorProducer) deliver(ctx context.Context, e coordinatorProducerEntry) (coordinatorAck, string) {
	var a coordinatorAck
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.endpoint, bytes.NewReader(e.Body))
	if err != nil {
		return a, "unavailable"
	}
	req.Header.Set("Authorization", "Bearer "+p.token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	res, err := p.client.Do(req)
	if err != nil {
		return a, "unknown"
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusConflict {
		return a, "identity_conflict"
	}
	if res.StatusCode == http.StatusTooManyRequests || res.StatusCode == http.StatusServiceUnavailable {
		return a, "insufficient"
	}
	media, _, err := mime.ParseMediaType(res.Header.Get("Content-Type"))
	if err != nil || media != "application/json" || res.StatusCode != http.StatusAccepted {
		return a, "unavailable"
	}
	body, err := io.ReadAll(io.LimitReader(res.Body, 4097))
	if err != nil || len(body) > 4096 || canonical.VerifyUniqueJSONFields(body) != nil || json.Unmarshal(body, &a) != nil || p.verifyCoordinatorAck(a, e) != nil {
		return a, "unknown"
	}
	return a, ""
}

// Failed or lost ACKs do not delete the source record. A retry sends that same
// byte entity to the same coordinator only. Its exact-replay contract avoids
// duplicate handoffs even when the previous HTTP response was lost.
func (p *coordinatorProducer) step(ctx context.Context) error {
	p.mu.Lock()
	s, e := p.load()
	p.mu.Unlock()
	if e != nil {
		return e
	}
	var ready []coordinatorProducerEntry
	now := p.now()
	for _, r := range s.Results {
		if r.Acknowledged == nil && r.Failure != "identity_conflict" && !r.RetryAt.After(now) {
			ready = append(ready, r)
		}
	}
	sort.Slice(ready, func(a, b int) bool { return ready[a].ObservedAt.Before(ready[b].ObservedAt) })
	// One queue per authenticated producer. Each iteration advances after a
	// bounded retry delay, allowing independent newer observations to proceed.
	for _, r := range ready {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		ack, failure := p.deliver(ctx, r)
		p.mu.Lock()
		current, err := p.load()
		if err == nil {
			item, ok := current.Results[r.EventID]
			if ok && item.BodySHA == r.BodySHA && item.Acknowledged == nil {
				item.Failure = failure
				if failure == "" {
					item.Acknowledged = &ack
					item.Body = nil // coordinator now owns the durable source body; retain compact proof only
					item.RetryAt = time.Time{}
				} else {
					item.RetryAt = p.now().Add(20 * time.Second)
				}
				current.Results[r.EventID] = item
				err = p.save(current)
			}
		}
		p.mu.Unlock()
		if err != nil {
			return err
		}
	}
	return nil
}

func (p *coordinatorProducer) run(ctx context.Context) {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	_ = p.step(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-p.wake:
			_ = p.step(ctx)
		case <-ticker.C:
			_ = p.step(ctx)
		}
	}
}

var coordinatorSourceSKU = regexp.MustCompile("^(?:[0-9]{6}|[0-9]{9})$")

func (p *coordinatorProducer) readProduct(ctx context.Context, sku string) (*canonical.Product, canonical.Source, bool) {
	if ctx.Err() != nil || !coordinatorSourceSKU.MatchString(sku) {
		return nil, canonical.Source{}, false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.snapshot == nil {
		return nil, canonical.Source{}, false
	}
	n := sort.Search(len(p.snapshot.Products), func(n int) bool { return p.snapshot.Products[n].ProductCode >= sku })
	if n >= len(p.snapshot.Products) || p.snapshot.Products[n].ProductCode != sku {
		return nil, p.snapshot.Source, true
	}
	row := p.snapshot.Products[n]
	return &row, p.snapshot.Source, true
}
func (s *Server) handleCoordinatorSourceProduct(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	if s.sourceDeliveryOutbox == nil || s.sourceDeliveryOutbox.coordinator == nil {
		http.NotFound(w, r)
		return
	}
	p := s.sourceDeliveryOutbox.coordinator
	token := r.Header.Get("Authorization")
	if !strings.HasPrefix(token, "Bearer ") || subtle.ConstantTimeCompare([]byte(strings.TrimPrefix(token, "Bearer ")), []byte(p.readToken)) != 1 {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	sku := strings.TrimPrefix(r.URL.Path, "/api/coordinator/v1/products/")
	if !coordinatorSourceSKU.MatchString(sku) || r.URL.RawQuery != "" {
		http.NotFound(w, r)
		return
	}
	row, src, ready := p.readProduct(r.Context(), sku)
	if !ready {
		http.Error(w, "Source observation unavailable", http.StatusServiceUnavailable)
		return
	}
	if row == nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(struct {
		Source  canonical.Source   `json:"source"`
		Product *canonical.Product `json:"product"`
	}{src, row})
}

type coordinatorProducerStatus struct {
	State            string `json:"state"`
	Pending          int    `json:"pending"`
	Accepted         int    `json:"accepted"`
	Unknown          int    `json:"unknown"`
	Insufficient     int    `json:"insufficient"`
	IdentityConflict int    `json:"identity_conflict"`
	Critical         int    `json:"critical"`
}

func (p *coordinatorProducer) status() coordinatorProducerStatus {
	p.mu.Lock()
	defer p.mu.Unlock()
	var v coordinatorProducerStatus
	s, e := p.load()
	if e != nil {
		v.State = "storage_unavailable"
		return v
	}
	if s.ObservedAt.IsZero() {
		v.State = "waiting_for_exact_source_baseline"
		return v
	}
	v.State = "coordinator_handoff_only"
	for _, row := range s.Results {
		if row.Acknowledged != nil {
			v.Accepted++
			continue
		}
		v.Pending++
		switch row.Failure {
		case "unknown":
			v.Unknown++
		case "insufficient":
			v.Insufficient++
		case "identity_conflict":
			v.IdentityConflict++
		}
		if row.Failure == "identity_conflict" || !row.ObservedAt.Add(5*time.Minute).After(p.now()) {
			v.Critical++
		}
	}
	return v
}

func sameCoordinatorEnrollment(a, b *updateout.CoordinatorIngressConfig) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}
func coordinatorWireDigest(raw []byte) string { return fmt.Sprintf("sha256:%x", sha256.Sum256(raw)) }
func coordinatorSignedMessage(domain string, raw []byte) []byte {
	return append([]byte(domain+"\x00"), raw...)
}
func coordinatorReadBoundedFile(path string, limit int64) ([]byte, error) {
	before, e := os.Lstat(path)
	if e != nil || !before.Mode().IsRegular() || before.Size() > limit {
		return nil, errCoordinatorProducer
	}
	f, e := os.Open(path)
	if e != nil {
		return nil, errCoordinatorProducer
	}
	defer f.Close()
	held, e := f.Stat()
	if e != nil || !os.SameFile(before, held) {
		return nil, errCoordinatorProducer
	}
	raw, e := io.ReadAll(io.LimitReader(f, limit+1))
	if e != nil || int64(len(raw)) > limit {
		return nil, errCoordinatorProducer
	}
	return raw, nil
}
