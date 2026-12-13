package server

import (
	"bytes"
	"encoding/json"
	"maps"
	"time"
)

const nativePatrisOrderStreamType = "order_created"

type nativePatrisOrderStreamAuthority struct {
	FinalNoe        string    `json:"final_noe"`
	FloorRecord     uint64    `json:"floor_record"`
	FloorObservedAt time.Time `json:"floor_observed_at"`
}

type nativePatrisOrderStreamFrame struct {
	Schema    string                           `json:"schema"`
	Type      string                           `json:"type"`
	Cursor    uint64                           `json:"cursor,string"`
	Original  sourceLifecycleRequest           `json:"original"`
	Authority nativePatrisOrderStreamAuthority `json:"authority"`
}

// The only native order offer is persisted with the existing stream cursor
// before I/O. It survives reconnect, app restart and prospective disable.
type nativePatrisOrderStreamOffer struct {
	Cursor  uint64 `json:"cursor"`
	EventID string `json:"event_id"`
	Frame   []byte `json:"frame_base64"`
}

type nativePatrisOrderStreamReceipt struct {
	Cursor   uint64 `json:"cursor"`
	FrameSHA string `json:"frame_sha256"`
}

type nativePatrisOrderStreamState struct {
	Pending  *nativePatrisOrderStreamOffer             `json:"pending,omitempty"`
	Received map[string]nativePatrisOrderStreamReceipt `json:"received,omitempty"`
}

func buildNativePatrisOrderStreamFrame(orders *nativePatrisOrderState, eventID string, cursor uint64) ([]byte, error) {
	if cursor == 0 || orders == nil {
		return nil, errNativePatrisOrderCustody
	}
	entry, ok := orders.Seen[eventID]
	if !ok || entry.Reason != "captured" || entry.Raw == "" || len(entry.Raw) > 2048 || entry.RawSHA != lifecycleHash([]byte(entry.Raw)) {
		return nil, errNativePatrisOrderCustody
	}
	return json.Marshal(nativePatrisOrderStreamFrame{
		Schema: sourceCreationStreamSchema,
		Type:   nativePatrisOrderStreamType,
		Cursor: cursor,
		Original: sourceLifecycleRequest{
			Schema: lifecycleAdmissionSchema, EventID: eventID,
			EventSHA256: entry.RawSHA, EventBytes: []byte(entry.Raw),
		},
		Authority: nativePatrisOrderStreamAuthority{
			FinalNoe: "1", FloorRecord: orders.FloorHigh, FloorObservedAt: orders.FloorAt.UTC(),
		},
	})
}

func (offer *nativePatrisOrderStreamOffer) receipt(orders *nativePatrisOrderState) (sourceCreationStreamAck, bool) {
	if offer == nil || offer.Cursor == 0 || len(offer.Frame) > 4096 {
		return sourceCreationStreamAck{}, false
	}
	exact, err := buildNativePatrisOrderStreamFrame(orders, offer.EventID, offer.Cursor)
	if err != nil || !bytes.Equal(exact, offer.Frame) {
		return sourceCreationStreamAck{}, false
	}
	entry := orders.Seen[offer.EventID]
	return sourceCreationStreamAck{sourceCreationStreamSchema, "ack", offer.Cursor, offer.EventID,
		entry.RawSHA, lifecycleHash(offer.Frame), "committed"}, true
}

func (state sourceProductCreationsState) nativePatrisOrderStreamPending() *nativePatrisOrderStreamOffer {
	if state.NativeOrderStream == nil {
		return nil
	}
	return state.NativeOrderStream.Pending
}

func (cfg *sourceCreationStreamConfig) permitsNativePatrisOrderOffer(state sourceProductCreationsState) bool {
	return cfg != nil && cfg.nativeOrderScope.valid() && state.NativeOrders != nil && state.NativeOrders.Scope == cfg.nativeOrderScope
}

// Select only a genuinely captured event; silent baselines, holds and
// corrections were never captured. Existing global cursors take priority.
// The order is deterministic across restarts without restamping the original.
func (state sourceProductCreationsState) nextNativePatrisOrder() (string, error) {
	if state.NativeOrders == nil {
		return "", nil
	}
	best := ""
	var first uint64
	for id, entry := range state.NativeOrders.Seen {
		if entry.Reason != "captured" {
			continue
		}
		if stream := state.NativeOrderStream; stream != nil {
			if _, done := stream.Received[id]; done {
				continue
			}
		}
		var event nativePatrisOrderEvent
		if json.Unmarshal([]byte(entry.Raw), &event) != nil || event.EventID != id || event.FirstRecord == 0 {
			return "", errNativePatrisOrderCustody
		}
		if best == "" || event.FirstRecord < first || (event.FirstRecord == first && id < best) {
			best, first = id, event.FirstRecord
		}
	}
	return best, nil
}

func (j *sourceProductCreations) offerNativePatrisOrder(id string) ([]byte, error) {
	next := j.state
	stream := *next.Stream
	if id == "" || stream.Acked != stream.Tail || stream.Tail == ^uint64(0) || stream.OfferedFrameSHA != "" {
		return nil, errNativePatrisOrderCustody
	}
	var order nativePatrisOrderStreamState
	if next.NativeOrderStream != nil {
		order = *next.NativeOrderStream
	}
	if _, done := order.Received[id]; order.Pending != nil || done {
		return nil, errNativePatrisOrderCustody
	}
	cursor := stream.Tail + 1
	raw, err := buildNativePatrisOrderStreamFrame(next.NativeOrders, id, cursor)
	if err != nil || len(raw) > 4096 {
		return nil, errNativePatrisOrderCustody
	}
	order.Pending = &nativePatrisOrderStreamOffer{cursor, id, raw}
	stream.Tail, stream.OfferedFrameSHA = cursor, lifecycleHash(raw)
	next.NativeOrderStream, next.Stream = &order, &stream
	if err := j.persist(next); err != nil {
		return nil, err
	}
	return bytes.Clone(raw), nil
}

func (state sourceProductCreationsState) withNativePatrisOrderAck(ack sourceCreationStreamAck) sourceProductCreationsState {
	order := *state.NativeOrderStream
	order.Received = maps.Clone(order.Received)
	if order.Received == nil {
		order.Received = make(map[string]nativePatrisOrderStreamReceipt)
	}
	order.Received[ack.EventID] = nativePatrisOrderStreamReceipt{ack.Cursor, ack.FrameSHA}
	order.Pending = nil
	state.NativeOrderStream = &order
	return state
}
