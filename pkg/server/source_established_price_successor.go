package server

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"io"
	"maps"
	"mime"
	"net/http"
	"os"
	"strings"

	"github.com/atomicdeploy/patris-export/pkg/canonical"
	"github.com/atomicdeploy/patris-export/pkg/updateout"
)

const (
	establishedSuccessorPurpose        = "digitalogic.patris-established-source-successor.v1"
	establishedSuccessorReceiptPurpose = "digitalogic.patris-established-owner-successor.v1"
)

type establishedPriceSuccessor struct {
	Purpose          string `json:"purpose"`
	SourceID         string `json:"source_id"`
	Dataset          string `json:"dataset"`
	Generation       string `json:"owner_generation"`
	Code             string `json:"product_code"`
	Sequence         uint64 `json:"source_sequence"`
	FastRequestID    string `json:"fast_request_id"`
	OrdinaryEventID  string `json:"ordinary_event_id"`
	OrdinaryRevision string `json:"ordinary_input_source_revision"`
}
type establishedPriceSuccessorWork struct {
	Body      establishedPriceSuccessor `json:"body"`
	Attempted bool                      `json:"attempted"`
	Admitted  bool                      `json:"admitted,omitempty"`
}
type establishedPriceSuccessorReceipt struct {
	Purpose             string `json:"purpose"`
	State               string `json:"state"`
	Origin              string `json:"origin"`
	Generation          string `json:"owner_generation"`
	Code                string `json:"owner_code"`
	WooID               int64  `json:"woo_id"`
	Sequence            uint64 `json:"source_sequence"`
	FastRequestID       string `json:"fast_request_id"`
	OrdinaryEventID     string `json:"ordinary_event_id"`
	OrdinaryRevision    string `json:"ordinary_input_source_revision"`
	ProjectedRecordHash string `json:"projected_record_hash"`
}
type establishedPriceSuccessorTransport interface {
	SuccessorReady() bool
	Successor(context.Context, establishedPriceSuccessor, bool) (establishedPriceSuccessorReceipt, error)
}

func qualifiedEstablishedSuccessor(w establishedPriceSuccessor, h establishedPriceHead) bool {
	o := h.Owner
	return w.Purpose == establishedSuccessorPurpose && w.SourceID == o.SourceID && w.Dataset == o.Dataset && w.Generation == o.Generation &&
		w.Code == o.Code && w.Sequence == o.Sequence && w.Sequence > 0 && w.FastRequestID == h.LastFastRequest && bareEstablishedPriceHash.MatchString(w.FastRequestID) &&
		validDiscoveryDigest(w.OrdinaryEventID) && validDiscoveryDigest(w.OrdinaryRevision)
}

// Called on the exact immutable outbound ordinary input, never a generic
// latest snapshot or generated_at-only witness. Admission is not a commit.
// No whole catalog or financial facts leave this sidecar message.
func (lane *establishedPriceLane) stageSuccessors(input *canonical.Envelope) error {
	t, ok := lane.transport.(establishedPriceSuccessorTransport)
	if !ok || !t.SuccessorReady() || input == nil || input.InputMode != canonical.InputModePatrisInputs ||
		!validDiscoveryDigest(input.EventID) || !validDiscoveryDigest(input.Source.Revision) {
		return nil
	}
	lane.mu.Lock()
	defer lane.mu.Unlock()
	state := lane.state
	state.Heads = maps.Clone(state.Heads)
	excluded := map[string]bool{}
	for _, set := range [][]string{input.ExcludedCodes, input.QuarantinedCodes} {
		for _, sku := range set {
			excluded[sku] = true
		}
	}
	rows := map[string]canonical.Product{}
	for _, row := range input.Products {
		if _, ok := state.Heads[row.ProductCode]; !ok {
			continue
		}
		if _, dup := rows[row.ProductCode]; dup {
			return errEstablishedPrice
		}
		rows[row.ProductCode] = row
	}
	dirty := false
	for sku, h := range state.Heads {
		p, ok := rows[sku]
		f, good := establishedPriceFactsFor(p)
		if !ok || !good || excluded[sku] || f != h.Current || h.Work != nil || h.Pending != nil || h.Successor != nil ||
			h.LastFastRequest == "" || h.RebasedRequestID == h.LastFastRequest ||
			h.Owner.SourceID != input.Source.ID || h.Owner.Dataset != input.Source.Dataset {
			continue
		}
		w := establishedPriceSuccessor{establishedSuccessorPurpose, h.Owner.SourceID, h.Owner.Dataset, h.Owner.Generation, sku, h.Owner.Sequence, h.LastFastRequest, input.EventID, input.Source.Revision}
		if !qualifiedEstablishedSuccessor(w, h) {
			return errEstablishedPrice
		}
		h.Successor = &establishedPriceSuccessorWork{Body: w}
		state.Heads[sku] = h
		dirty = true
	}
	if !dirty {
		return nil
	}
	return lane.commit(state)
}

// A known active fast overlay may be included in an ordinary offer only
// after authentic admission for the *same* event and sequence.
func (lane *establishedPriceLane) ordinarySuccessorReady(input *canonical.Envelope) bool {
	if input == nil {
		return true
	}
	lane.mu.Lock()
	defer lane.mu.Unlock()
	for _, p := range input.Products {
		h, ok := lane.state.Heads[p.ProductCode]
		if !ok || h.LastFastRequest == "" || h.RebasedRequestID == h.LastFastRequest || h.Owner.SourceID != input.Source.ID || h.Owner.Dataset != input.Source.Dataset {
			continue
		}
		if h.Successor == nil || !h.Successor.Admitted || h.Successor.Body.OrdinaryEventID != input.EventID ||
			h.Successor.Body.OrdinaryRevision != input.Source.Revision || !qualifiedEstablishedSuccessor(h.Successor.Body, h) {
			return false
		}
	}
	return true
}
func (lane *establishedPriceLane) stepSuccessor(ctx context.Context, sku string) (bool, error) {
	t, ok := lane.transport.(establishedPriceSuccessorTransport)
	if !ok || !t.SuccessorReady() {
		return false, nil
	}
	lane.mu.Lock()
	h, ok := lane.state.Heads[sku]
	if !ok || h.Successor == nil {
		lane.mu.Unlock()
		return false, nil
	}
	if lane.busy[sku] || !qualifiedEstablishedSuccessor(h.Successor.Body, h) {
		lane.mu.Unlock()
		return true, errEstablishedPrice
	}
	if lane.busy == nil {
		lane.busy = map[string]bool{}
	}
	lane.busy[sku] = true
	defer func() { lane.mu.Lock(); delete(lane.busy, sku); lane.mu.Unlock() }()
	w := *h.Successor
	if !w.Attempted {
		h.Successor = &establishedPriceSuccessorWork{Body: w.Body, Attempted: true}
		state := lane.state
		state.Heads = maps.Clone(state.Heads)
		state.Heads[sku] = h
		if e := lane.commit(state); e != nil {
			lane.mu.Unlock()
			return true, e
		}
	}
	lane.mu.Unlock()
	a, e := t.Successor(ctx, w.Body, w.Attempted)
	if e != nil {
		return true, e
	}
	if !validEstablishedSuccessorReceipt(a, w.Body, h.Owner.WooID) {
		return true, errEstablishedPrice
	}
	lane.mu.Lock()
	defer lane.mu.Unlock()
	state := lane.state
	h = state.Heads[sku]
	if h.Successor == nil || h.Successor.Body != w.Body || !qualifiedEstablishedSuccessor(w.Body, h) {
		return true, errEstablishedPrice
	}
	if a.State == "admitted" {
		if h.Successor.Admitted {
			return true, nil
		}
		h.Successor = &establishedPriceSuccessorWork{Body: w.Body, Attempted: true, Admitted: true}
		state.Heads = maps.Clone(state.Heads)
		state.Heads[sku] = h
		return true, lane.commit(state)
	}
	h.Successor = nil
	h.RebasedRequestID = w.Body.FastRequestID
	h.SuccessorReceipt = &a
	state.Heads = maps.Clone(state.Heads)
	state.Heads[sku] = h
	return true, lane.commit(state)
}
func validEstablishedSuccessorReceipt(a establishedPriceSuccessorReceipt, w establishedPriceSuccessor, wooID int64) bool {
	return a.Purpose == establishedSuccessorReceiptPurpose && (a.State == "rebased" && validDiscoveryDigest(a.ProjectedRecordHash) || a.State == "admitted" && a.ProjectedRecordHash == "") && a.Generation == w.Generation && a.Code == w.Code &&
		a.WooID == wooID && a.Sequence == w.Sequence && a.FastRequestID == w.FastRequestID && a.OrdinaryEventID == w.OrdinaryEventID &&
		a.OrdinaryRevision == w.OrdinaryRevision
}
func loadEstablishedSuccessorKey() ed25519.PrivateKey {
	path := strings.TrimSpace(os.Getenv("PATRIS_ESTABLISHED_PRICE_SOURCE_SIGNER_FILE"))
	if path == "" {
		return nil
	}
	bytes, e := establishedReadFile(path, 256)
	if e != nil {
		return nil
	}
	seed, e := base64.RawURLEncoding.Strict().DecodeString(strings.TrimSpace(string(bytes)))
	if e != nil || len(seed) != ed25519.SeedSize {
		return nil
	}
	return ed25519.NewKeyFromSeed(seed)
}
func (t *establishedPriceHTTP) SuccessorReady() bool {
	return len(t.sourceKey) == ed25519.PrivateKeySize
}
func (t *establishedPriceHTTP) Successor(ctx context.Context, w establishedPriceSuccessor, status bool) (establishedPriceSuccessorReceipt, error) {
	cfg := t.cfg()
	origin, e := establishedPriceOrigin(cfg)
	seed, ok := t.scope.Heads[w.Code]
	if !t.SuccessorReady() || e != nil || !ok || origin != t.base || t.now().Before(t.scope.NotBefore) || !t.now().Before(t.scope.ExpiresAt) ||
		sourceDeliveryDestinationKey(cfg) != t.scope.Destination || w.Purpose != establishedSuccessorPurpose || w.SourceID != t.scope.SourceID ||
		w.Dataset != t.scope.Dataset || w.Generation != t.scope.Generation || w.Sequence <= seed.Owner.Sequence ||
		!bareEstablishedPriceHash.MatchString(w.FastRequestID) || !validDiscoveryDigest(w.OrdinaryEventID) || !validDiscoveryDigest(w.OrdinaryRevision) {
		return establishedPriceSuccessorReceipt{}, errEstablishedPrice
	}
	secret, bearer, ok := protectedCreationLinkCredentials(cfg)
	if !ok {
		return establishedPriceSuccessorReceipt{}, errEstablishedPrice
	}
	body, e := json.Marshal(w)
	if e != nil {
		return establishedPriceSuccessorReceipt{}, errEstablishedPrice
	}
	sig := ed25519.Sign(t.sourceKey, append([]byte(establishedSuccessorPurpose+"\x00"), body...))
	envelope, e := json.Marshal(establishedPriceSigned{base64.RawURLEncoding.EncodeToString(body), base64.RawURLEncoding.EncodeToString(sig)})
	if e != nil {
		return establishedPriceSuccessorReceipt{}, errEstablishedPrice
	}
	target := t.base + establishedEndpointPath + "/successor"
	if status {
		target += "/status"
	}
	req, e := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(envelope))
	if e != nil {
		return establishedPriceSuccessorReceipt{}, errEstablishedPrice
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+bearer)
	req.Header.Set(updateout.ProductSyncSecretHeader, secret)
	res, e := t.client.Do(req)
	if e != nil {
		return establishedPriceSuccessorReceipt{}, errEstablishedPrice
	}
	defer res.Body.Close()
	media, _, e := mime.ParseMediaType(res.Header.Get("Content-Type"))
	if e != nil || media != "application/json" || res.StatusCode != http.StatusOK {
		return establishedPriceSuccessorReceipt{}, errEstablishedPrice
	}
	raw, e := io.ReadAll(io.LimitReader(res.Body, establishedEnrollmentLimit+1))
	if e != nil {
		return establishedPriceSuccessorReceipt{}, errEstablishedPrice
	}
	var a establishedPriceSuccessorReceipt
	if establishedSignedOpen(raw, t.key, establishedSuccessorReceiptPurpose, &a) != nil || a.Origin != origin ||
		!validEstablishedSuccessorReceipt(a, w, seed.Owner.WooID) {
		return establishedPriceSuccessorReceipt{}, errEstablishedPrice
	}
	return a, nil
}
