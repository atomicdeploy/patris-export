package server

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/atomicdeploy/patris-export/pkg/canonical"
)

const establishedPriceSchema = "digitalogic.patris-established-update.v1"

var (
	bareEstablishedPriceHash = regexp.MustCompile("^[0-9a-f]{64}$")
	errEstablishedPrice      = errors.New("established Patris price lane not qualified")
	establishedSKU           = regexp.MustCompile("^[0-9]{9}$")
	establishedPositive      = regexp.MustCompile("[1-9]")
	establishedDecimal       = regexp.MustCompile("^(0|[1-9][0-9]{0,12})([.][0-9]{1,6})?$")
)

// These are the only facts this lane owns. In particular no stock, lifecycle,
// title, final price, and no global catalog/source revision are applied here.
type establishedPriceFacts struct {
	Currency string `json:"foreign_currency"`
	Foreign  string `json:"foreign_price"`
	Weight   string `json:"weight_grams"`
}
type establishedPriceOwner struct {
	SourceID   string `json:"source_id"`
	Dataset    string `json:"dataset"`
	Code       string `json:"product_code"`
	Generation string `json:"owner_generation"`
	WooID      int64  `json:"woo_id"`
	Sequence   uint64 `json:"source_sequence"`
	RecordHash string `json:"record_hash"`
	// The owner transport attests this exact enrolled baseline, not a local SKU lookup.
}
type establishedPriceObservation struct {
	Facts      establishedPriceFacts `json:"patch"`
	RecordHash string                `json:"record_hash"`
}
type establishedPriceRequest struct {
	Schema             string                `json:"schema"`
	RequestID          string                `json:"request_id"`
	SourceID           string                `json:"source_id"`
	Dataset            string                `json:"dataset"`
	Generation         string                `json:"owner_generation"`
	Code               string                `json:"product_code"`
	SourceSequence     uint64                `json:"source_sequence"`
	ExpectedRecordHash string                `json:"expected_record_hash"`
	CanonicalInputHash string                `json:"canonical_input_hash"`
	Patch              establishedPriceFacts `json:"patch"`
}
type establishedPriceWork struct {
	Body      establishedPriceRequest `json:"body"`
	Attempted bool                    `json:"attempted"`
}
type establishedPriceHead struct {
	LastFastRequest  string                            `json:"last_fast_request,omitempty"`
	RebasedRequestID string                            `json:"rebased_request_id,omitempty"`
	Successor        *establishedPriceSuccessorWork    `json:"successor,omitempty"`
	SuccessorReceipt *establishedPriceSuccessorReceipt `json:"successor_receipt,omitempty"`
	LastObserved     time.Time                         `json:"last_observed"`
	Owner            establishedPriceOwner             `json:"owner"`
	Current          establishedPriceFacts             `json:"current"`
	Pending          *establishedPriceObservation      `json:"pending,omitempty"`
	Work             *establishedPriceWork             `json:"work,omitempty"`
}
type establishedPriceState struct {
	Schema string                          `json:"schema"`
	Heads  map[string]establishedPriceHead `json:"heads"`
}

// An actual bound transport must authenticate the same owner generation and
// exact body. A generic product-sync receipt must never implement this port.
type establishedPriceTransport interface {
	Offer(context.Context, establishedPriceRequest) (establishedPriceReceipt, error)
	Status(context.Context, establishedPriceRequest) (establishedPriceReceipt, error)
}
type establishedPriceReceipt struct {
	Outcome       string
	ExactProof    bool // verified by bound transport, not from unchecked response JSON
	RequestSHA256 string
	EffectSHA256  string
	Owner         establishedPriceOwner
}
type establishedPriceLane struct {
	mu        sync.Mutex
	state     establishedPriceState
	busy      map[string]bool
	persist   func(establishedPriceState) error
	transport establishedPriceTransport
	// Distinct scheduler and state file; never hold global catalog mutex during HTTP.
}

func (lane *establishedPriceLane) commit(s establishedPriceState) error {
	if err := lane.persist(s); err != nil {
		return err
	}
	lane.state = s
	return nil
}
func establishedPriceFactsFor(p canonical.Product) (establishedPriceFacts, bool) {
	if p.WeightGrams == nil || p.ForeignPrice == nil || p.ForeignCurrency != "CNY" {
		return establishedPriceFacts{}, false
	}
	f := establishedPriceFacts{p.ForeignCurrency, string(*p.ForeignPrice), string(*p.WeightGrams)}
	if !validDiscoveryDigest(p.RecordHash) || !establishedDecimal.MatchString(f.Weight) || !establishedDecimal.MatchString(f.Foreign) {
		return establishedPriceFacts{}, false
	}
	if !establishedPositive.MatchString(f.Weight) || !establishedPositive.MatchString(f.Foreign) {
		return establishedPriceFacts{}, false
	}
	return f, true
}

// capture accepts only the native outbox's genuine filesystem snapshot, and
// only a unique established owner. Observations never change owner identity.
func (lane *establishedPriceLane) capture(snapshot *canonical.Envelope, observedAt time.Time) error {
	if observedAt.IsZero() || snapshot == nil || snapshot.EventType != "snapshot" || snapshot.InputMode != canonical.InputModePatrisInputs {
		return errEstablishedPrice
	}
	lane.mu.Lock()
	defer lane.mu.Unlock()
	state := lane.state
	state.Heads = maps.Clone(state.Heads)
	excluded := map[string]bool{}
	for _, set := range [][]string{snapshot.ExcludedCodes, snapshot.QuarantinedCodes} {
		for _, sku := range set {
			excluded[sku] = true
		}
	}
	rows := map[string]canonical.Product{}
	for _, p := range snapshot.Products {
		if _, ok := state.Heads[p.ProductCode]; !ok {
			continue
		}
		if _, dup := rows[p.ProductCode]; dup {
			return errEstablishedPrice
		}
		rows[p.ProductCode] = p
	}
	changed := false
	for sku, h := range state.Heads {
		if h.Owner.SourceID != snapshot.Source.ID || h.Owner.Dataset != snapshot.Source.Dataset {
			continue
		}
		if !observedAt.After(h.LastObserved) {
			continue
		}
		h.LastObserved = observedAt
		state.Heads[sku] = h
		changed = true
		p, ok := rows[sku]
		f, valid := establishedPriceFactsFor(p)
		if !ok || !valid || excluded[sku] {
			if h.Pending != nil {
				h.Pending = nil
				state.Heads[sku] = h
				changed = true
			}
			continue
		}
		baseline := h.Current
		if h.Work != nil {
			baseline = h.Work.Body.Patch
		}
		if f == baseline {
			if h.Pending != nil {
				h.Pending = nil
				state.Heads[sku] = h
				changed = true
			}
			continue
		}
		v := establishedPriceObservation{f, p.RecordHash}
		if h.Pending != nil && *h.Pending == v {
			continue
		}
		h.Pending = &v
		state.Heads[sku] = h
		changed = true
	}
	if !changed {
		return nil
	}
	return lane.commit(state)
}
func bareEstablishedPriceDigest(value any) string {
	b, _ := json.Marshal(value)
	return lifecycleHash(b)
}
func establishedPriceRequestID(body establishedPriceRequest) string {
	return lifecycleHash([]byte(strings.Join([]string{body.Schema, body.SourceID, body.Dataset, body.Generation, body.Code, strconv.FormatUint(body.SourceSequence, 10), body.ExpectedRecordHash, body.CanonicalInputHash}, "\n")))
}
func (lane *establishedPriceLane) step(ctx context.Context, sku string) error {
	if used, e := lane.stepSuccessor(ctx, sku); used {
		return e
	}
	lane.mu.Lock()
	h, ok := lane.state.Heads[sku]
	if !ok || lane.busy[sku] || (!establishedSKU.MatchString(sku)) || h.Owner.Code != sku || h.Owner.WooID <= 0 || !bareEstablishedPriceHash.MatchString(h.Owner.RecordHash) || h.Owner.Generation == "" || len(h.Owner.Generation) > 128 || strings.ContainsAny(h.Owner.Generation, "\r\n") || h.Owner.Sequence >= uint64(1<<63-1) {
		lane.mu.Unlock()
		return errEstablishedPrice
	}
	if h.Work == nil && h.Pending == nil {
		lane.mu.Unlock()
		return nil
	}
	if lane.busy == nil {
		lane.busy = map[string]bool{}
	}
	lane.busy[sku] = true
	defer func() { lane.mu.Lock(); delete(lane.busy, sku); lane.mu.Unlock() }()
	offer := h.Work == nil
	if offer {
		o, p := h.Owner, h.Pending
		body := establishedPriceRequest{Schema: establishedPriceSchema, SourceID: o.SourceID, Dataset: o.Dataset, Generation: o.Generation, Code: sku, SourceSequence: o.Sequence + 1, ExpectedRecordHash: o.RecordHash, CanonicalInputHash: bareEstablishedPriceDigest(p.Facts), Patch: p.Facts}
		body.RequestID = establishedPriceRequestID(body)

		h.Work = &establishedPriceWork{Body: body, Attempted: true}
		h.Pending = nil
		state := lane.state
		state.Heads = maps.Clone(state.Heads)
		state.Heads[sku] = h
		// Write before offer. A process death between this and network may leave
		// a held SKU until authoritative recovery; never send an ambiguous retry.
		if err := lane.commit(state); err != nil {
			lane.mu.Unlock()
			return err
		}
	}
	body := h.Work.Body
	lane.mu.Unlock()
	var ack establishedPriceReceipt
	var err error
	if offer {
		ack, err = lane.transport.Offer(ctx, body)
	} else {
		ack, err = lane.transport.Status(ctx, body)
	}
	if err != nil {
		return err
	}
	if ack.Outcome != "committed" || !ack.ExactProof || ack.RequestSHA256 != body.RequestID || !bareEstablishedPriceHash.MatchString(ack.EffectSHA256) {
		return errEstablishedPrice
	}
	lane.mu.Lock()
	defer lane.mu.Unlock()
	state := lane.state
	h = state.Heads[sku]
	if h.Work == nil || h.Work.Body != body {
		return errEstablishedPrice
	}
	expected := h.Owner
	expected.Sequence = body.SourceSequence
	expected.RecordHash = ack.Owner.RecordHash
	if !bareEstablishedPriceHash.MatchString(expected.RecordHash) {
		return errEstablishedPrice
	}
	if expected != ack.Owner {
		return errEstablishedPrice
	}
	h.Owner, h.Current, h.Work = expected, body.Patch, nil
	h.LastFastRequest = body.RequestID
	state.Heads = maps.Clone(state.Heads)
	state.Heads[sku] = h
	return lane.commit(state)
}

// The independent worker never waits on the active catalog outbox.
// The caller installs exactly one qualified lane before start; nil retains
// legacy runtime. Bound total work and network time; use trusted transport.
func (lane *establishedPriceLane) run(ctx context.Context) {
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	next := 0
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			lane.mu.Lock()
			var keys []string
			for sku, h := range lane.state.Heads {
				if h.Pending != nil || h.Work != nil || h.Successor != nil {
					keys = append(keys, sku)
				}
			}
			lane.mu.Unlock()
			if len(keys) == 0 {
				continue
			}
			slices.Sort(keys)
			for i := 0; i < min(len(keys), 4); i++ {
				if ctx.Err() != nil {
					return
				}
				call, cancel := context.WithTimeout(ctx, 2*time.Second)
				_ = lane.step(call, keys[(next+i)%len(keys)])
				cancel()
			}
			next = (next + min(len(keys), 4)) % len(keys)
		}
	}
}
