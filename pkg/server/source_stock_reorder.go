package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"maps"
	"math"
	"time"

	"github.com/atomicdeploy/patris-export/pkg/canonical"
)

const (
	sourceStockReorderType    = "stock_below_reorder"
	sourceStockReorderSchema  = "patris.stock-below-reorder.v1"
	sourceStockReorderBacklog = 4096
)

var errSourceStockReorder = errors.New("source_stock_reorder_unavailable")

// The observer and its immutable queue share the existing V4 journal, locks
// and subscriber. Map keys are lowercase hashes and opaque event bytes are
// strings so this stays within the journal's closed, object-only JSON schema.
type sourceStockReorderState struct {
	ObservedAt string                   `json:"observed_at"`
	Observed   map[string]string        `json:"observed"`
	Queued     map[string]string        `json:"queued,omitempty"`
	Pending    *sourceStockReorderOffer `json:"pending,omitempty"`
	AckCount   uint64                   `json:"ack_count,omitempty"`
	LastAck    *sourceCreationStreamAck `json:"last_ack,omitempty"`
}

type sourceStockReorderPair struct {
	Stock float64 `json:"total_stock"`
	Point float64 `json:"minimum_stock"`
}

func (p sourceStockReorderPair) valid() bool {
	return !math.IsNaN(p.Stock) && !math.IsInf(p.Stock, 0) && !math.IsNaN(p.Point) && !math.IsInf(p.Point, 0)
}

type sourceStockReorderEvent struct {
	Schema      string                 `json:"schema"`
	SourceID    string                 `json:"source_id"`
	Dataset     string                 `json:"dataset"`
	ProductCode string                 `json:"product_code"`
	ProductName string                 `json:"product_name,omitempty"`
	ObservedAt  string                 `json:"observed_at"`
	SnapshotID  string                 `json:"capture_snapshot_id"`
	Revision    string                 `json:"source_revision"`
	RecordHash  string                 `json:"record_hash"`
	Previous    sourceStockReorderPair `json:"previous"`
	Current     sourceStockReorderPair `json:"current"`
}

type sourceStockReorderFrame struct {
	Schema   string                 `json:"schema"`
	Type     string                 `json:"type"`
	Cursor   uint64                 `json:"cursor,string"`
	Original sourceLifecycleRequest `json:"original"`
}

type sourceStockReorderOffer struct {
	Cursor uint64 `json:"cursor"`
	Frame  []byte `json:"frame_base64"`
}

func stockReorderID(raw []byte) string {
	return lifecycleHash(append([]byte(sourceStockReorderSchema+"\x00"), raw...))
}

func decodeStockReorderEvent(raw []byte, state sourceProductCreationsState) (sourceStockReorderEvent, bool) {
	var e sourceStockReorderEvent
	if len(raw) > 2048 || json.Unmarshal(raw, &e) != nil || e.Schema != sourceStockReorderSchema ||
		e.SourceID != state.SourceID || e.Dataset != state.Dataset || !validDiscoveryKey(e.ProductCode) ||
		(e.ProductName != "" && !validSourceCreationFactText(e.ProductName, 256)) ||
		!validDiscoveryDigest(e.SnapshotID) || !validDiscoveryDigest(e.Revision) || !validDiscoveryDigest(e.RecordHash) ||
		!e.Previous.valid() || !e.Current.valid() || e.Previous.Stock < e.Previous.Point || e.Current.Stock >= e.Current.Point {
		return e, false
	}
	at, err := time.Parse(time.RFC3339Nano, e.ObservedAt)
	canonical, marshalErr := json.Marshal(e)
	return e, err == nil && !at.IsZero() && marshalErr == nil && bytes.Equal(canonical, raw)
}

func buildStockReorderFrame(raw []byte, cursor uint64) ([]byte, error) {
	return json.Marshal(sourceStockReorderFrame{sourceCreationStreamSchema, sourceStockReorderType, cursor,
		sourceLifecycleRequest{lifecycleAdmissionSchema, stockReorderID(raw), lifecycleHash(raw), raw}})
}

func (p *sourceStockReorderOffer) receipt() (sourceCreationStreamAck, []byte, bool) {
	var frame sourceStockReorderFrame
	if p == nil || p.Cursor == 0 || len(p.Frame) > 4096 || json.Unmarshal(p.Frame, &frame) != nil ||
		frame.Cursor != p.Cursor || frame.Schema != sourceCreationStreamSchema || frame.Type != sourceStockReorderType {
		return sourceCreationStreamAck{}, nil, false
	}
	raw := frame.Original.EventBytes
	exact, err := buildStockReorderFrame(raw, p.Cursor)
	if err != nil || !bytes.Equal(exact, p.Frame) {
		return sourceCreationStreamAck{}, nil, false
	}
	return sourceCreationStreamAck{sourceCreationStreamSchema, "ack", p.Cursor, frame.Original.EventID,
		frame.Original.EventSHA256, lifecycleHash(p.Frame), "committed"}, raw, true
}

func stockReorderPair(raw string) (p sourceStockReorderPair, ok bool) {
	if json.Unmarshal([]byte(raw), &p) != nil || !p.valid() {
		return p, false
	}
	fixed, err := json.Marshal(p)
	return p, err == nil && string(fixed) == raw
}

// Stock comes only from exact numeric Patris ALLANBAR and Sefaresh, checked
// against the same eligible canonical row. A positive warehouse sum, mapping
// fallback or duplicate raw row cannot manufacture threshold evidence.
func stockReorderRows(raw []map[string]interface{}, snapshot *canonical.Envelope) map[string]sourceStockReorderPair {
	rawPairs, seen := make(map[string]sourceStockReorderPair), make(map[string]bool)
	for _, row := range raw {
		code, stock, point := canonical.NativeKalaStockPoint(row)
		if !validDiscoveryKey(code) {
			continue
		}
		if seen[code] {
			delete(rawPairs, code)
			continue
		}
		seen[code] = true
		if stock != nil && point != nil {
			rawPairs[code] = sourceStockReorderPair{*stock, *point}
		}
	}
	for _, codes := range [][]string{snapshot.ExcludedCodes, snapshot.QuarantinedCodes} {
		for _, code := range codes {
			delete(rawPairs, code)
		}
	}
	eligible := make(map[string]sourceStockReorderPair)
	for _, row := range snapshot.Products {
		pair, ok := rawPairs[row.ProductCode]
		if ok && row.TotalStock != nil && row.MinimumStock != nil && *row.TotalStock == pair.Stock &&
			*row.MinimumStock == pair.Point && validDiscoveryDigest(row.RecordHash) {
			eligible[row.ProductCode] = pair
		}
	}
	return eligible
}

func (j *sourceProductCreations) observeStockReorder(raw []map[string]interface{}, snapshot *canonical.Envelope, observedAt time.Time, allowEvent bool) (bool, error) {
	if j.lifecycle == nil || j.lifecycle.stream == nil || !j.lifecycle.stream.trackStockReorder {
		return false, nil
	}
	state := j.state
	if state.Stream == nil || observedAt.IsZero() || snapshot == nil || snapshot.EventType != "snapshot" ||
		snapshot.Source.ID != state.SourceID || snapshot.Source.Dataset != state.Dataset || snapshot.InputMode != canonical.InputModePatrisInputs {
		return false, errSourceStockReorder
	}
	before := state.StockReorder
	allowEvent = allowEvent && j.stockReorderObserved
	next := sourceStockReorderState{ObservedAt: observedAt.UTC().Format(time.RFC3339Nano)}
	if before != nil {
		last, err := time.Parse(time.RFC3339Nano, before.ObservedAt)
		if err != nil || !observedAt.After(last) {
			return false, nil
		}
		next = *before
		next.ObservedAt = observedAt.UTC().Format(time.RFC3339Nano)
	}
	pairs := stockReorderRows(raw, snapshot)
	next.Observed = make(map[string]string, len(pairs))
	queued := false
	for _, row := range snapshot.Products {
		p, ok := pairs[row.ProductCode]
		if !ok {
			continue
		}
		key := lifecycleHash([]byte(row.ProductCode))
		value, err := json.Marshal(p)
		if err != nil {
			return false, errSourceStockReorder
		}
		next.Observed[key] = string(value)
		if !allowEvent || before == nil || p.Stock >= p.Point {
			continue
		}
		previous, known := stockReorderPair(before.Observed[key])
		if !known || previous.Stock < previous.Point {
			continue
		}
		name := row.Name
		if !validSourceCreationFactText(name, 256) {
			name = ""
		}
		rawEvent, err := json.Marshal(sourceStockReorderEvent{sourceStockReorderSchema, state.SourceID, state.Dataset,
			row.ProductCode, name, next.ObservedAt, snapshot.EventID, snapshot.Source.Revision, row.RecordHash, previous, p})
		if err != nil || len(rawEvent) > 2048 || len(next.Queued) >= sourceStockReorderBacklog {
			return false, errSourceStockReorder // no overwrite or drop of an already accepted episode
		}
		if !queued {
			next.Queued = maps.Clone(next.Queued)
			if next.Queued == nil {
				next.Queued = make(map[string]string)
			}
		}
		next.Queued[stockReorderID(rawEvent)] = string(rawEvent)
		queued = true
	}
	state.StockReorder = &next
	if err := j.persist(state); err != nil {
		return false, err
	}
	j.stockReorderObserved = true
	return queued, nil
}

func (stock *sourceStockReorderState) valid(state sourceProductCreationsState) bool {
	if state.Stream == nil || state.Schema != sourceProductCreationLinkSchema || stock.Observed == nil ||
		len(stock.Queued) > sourceStockReorderBacklog || stock.AckCount > state.Stream.Acked || (stock.AckCount == 0) != (stock.LastAck == nil) {
		return false
	}
	t, err := time.Parse(time.RFC3339Nano, stock.ObservedAt)
	if err != nil || t.IsZero() {
		return false
	}
	for key, raw := range stock.Observed {
		if _, ok := stockReorderPair(raw); !ok || !validDiscoveryDigest("sha256:"+key) {
			return false
		}
	}
	for key, raw := range stock.Queued {
		if e, ok := decodeStockReorderEvent([]byte(raw), state); !ok || key != stockReorderID([]byte(raw)) || newerStockReorderTime(e.ObservedAt, stock.ObservedAt) {
			return false
		}
	}
	if p := stock.Pending; p != nil {
		ack, raw, ok := p.receipt()
		if _, valid := decodeStockReorderEvent(raw, state); !ok || !valid || stock.Queued[ack.EventID] != string(raw) ||
			p.Cursor != state.Stream.Acked+1 || p.Cursor > state.Stream.Tail || state.Stream.OfferedFrameSHA != ack.FrameSHA {
			return false
		}
	}
	if a := stock.LastAck; a != nil {
		if a.Cursor < stock.AckCount || a.Cursor > state.Stream.Acked || a.Schema != sourceCreationStreamSchema ||
			a.Type != "ack" || a.AdmissionState != "committed" || !validDiscoveryDigest("sha256:"+a.EventID) ||
			!validDiscoveryDigest("sha256:"+a.EventSHA) || !validDiscoveryDigest("sha256:"+a.FrameSHA) {
			return false
		}
	}
	return true
}

func newerStockReorderTime(a, b string) bool {
	at, _ := time.Parse(time.RFC3339Nano, a)
	bt, _ := time.Parse(time.RFC3339Nano, b)
	return at.After(bt)
}

// Allocate on the SAME global cursor only if the existing authenticated peer
// opted into this closed frame type. Assignment and write reservation are one
// persistence; unsupported peers don't stall creation/update when no reorder
// cursor has been assigned. A previously offered cursor is never skipped.
func (j *sourceProductCreations) offerStockReorder() ([]byte, error) {
	stock := *j.state.StockReorder
	var best sourceStockReorderEvent
	var selected []byte
	for _, raw := range stock.Queued {
		event, ok := decodeStockReorderEvent([]byte(raw), j.state)
		if !ok {
			return nil, errSourceStockReorder
		}
		if selected == nil || newerStockReorderTime(best.ObservedAt, event.ObservedAt) ||
			(event.ObservedAt == best.ObservedAt && event.ProductCode < best.ProductCode) {
			selected, best = []byte(raw), event
		}
	}
	if selected == nil {
		return nil, nil
	}
	next := j.state
	stream := *next.Stream
	if stream.Tail == ^uint64(0) {
		return nil, errSourceStockReorder
	}
	frame, err := buildStockReorderFrame(selected, stream.Tail+1)
	if err != nil || len(frame) > 4096 {
		return nil, errSourceStockReorder
	}
	stream.Tail++
	stream.OfferedFrameSHA = lifecycleHash(frame)
	stock.Pending = &sourceStockReorderOffer{stream.Tail, frame}
	next.Stream, next.StockReorder = &stream, &stock
	if err := j.persist(next); err != nil {
		return nil, err
	}
	return frame, nil
}
