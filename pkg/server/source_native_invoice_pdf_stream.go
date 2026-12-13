package server

import (
	"bytes"
	"encoding/json"
	"maps"
	"time"
)

const nativeInvoicePDFStreamType = "invoice_pdf_ready"

// The same exact four-field carrier as the other admitted native types.
// Only metadata bytes are offered; neither a PDF nor a source path is read
// for transport. The original captured candidate is never re-encoded.
type nativeInvoicePDFStreamFrame struct {
	Schema   string                 `json:"schema"`
	Type     string                 `json:"type"`
	Cursor   uint64                 `json:"cursor,string"`
	Original sourceLifecycleRequest `json:"original"`
}

type nativeInvoicePDFStreamOffer struct {
	Cursor uint64 `json:"cursor"`
	Digest string `json:"digest"`
	Frame  []byte `json:"frame_base64"`
}

type nativeInvoicePDFStreamState struct {
	Pending  *nativeInvoicePDFStreamOffer              `json:"pending,omitempty"`
	Received map[string]nativePatrisOrderStreamReceipt `json:"received,omitempty"`
}

func nativePDFReadyEvent(scope *nativeInvoicePDFState, source, digest string) (nativeInvoicePDFEvent, string, bool) {
	var event nativeInvoicePDFEvent
	if scope == nil || !validDiscoveryDigest("sha256:"+digest) {
		return event, "", false
	}
	raw := scope.Digests[digest]
	ok := readExactNativePDFReadyEvent(scope, source, digest, raw, &event)
	return event, raw, ok
}

func readExactNativePDFReadyEvent(scope *nativeInvoicePDFState, source, digest, raw string, event *nativeInvoicePDFEvent) bool {
	return raw != "" && len(raw) <= 1024 && json.Unmarshal([]byte(raw), event) == nil &&
		event.Kind == nativeInvoicePDFKind && event.SourceID == source &&
		event.ScopeSHA == scope.ScopeSHA && event.FileSHA == "sha256:"+digest &&
		event.EventID == nativePDFID(source, scope.ScopeSHA, event.FileSHA) &&
		event.ByteLength > 0 && event.ByteLength <= nativeInvoicePDFLimit && event.ObservedAt.After(scope.FloorAt)
}

func buildNativeInvoicePDFStreamFrame(state *nativeInvoicePDFState, source, digest string, cursor uint64) ([]byte, error) {
	event, raw, ok := nativePDFReadyEvent(state, source, digest)
	if !ok || cursor == 0 {
		return nil, errNativeInvoicePDF
	}
	return json.Marshal(nativeInvoicePDFStreamFrame{sourceCreationStreamSchema, nativeInvoicePDFStreamType, cursor,
		sourceLifecycleRequest{lifecycleAdmissionSchema, event.EventID, lifecycleHash([]byte(raw)), []byte(raw)}})
}

func (offer *nativeInvoicePDFStreamOffer) receipt(state sourceProductCreationsState) (sourceCreationStreamAck, bool) {
	if offer == nil || len(offer.Frame) > 4096 {
		return sourceCreationStreamAck{}, false
	}
	exact, err := buildNativeInvoicePDFStreamFrame(state.NativeInvoicePDFs, state.SourceID, offer.Digest, offer.Cursor)
	if err != nil || !bytes.Equal(offer.Frame, exact) {
		return sourceCreationStreamAck{}, false
	}
	event, raw, ok := nativePDFReadyEvent(state.NativeInvoicePDFs, state.SourceID, offer.Digest)
	return sourceCreationStreamAck{sourceCreationStreamSchema, "ack", offer.Cursor, event.EventID, lifecycleHash([]byte(raw)),
		lifecycleHash(offer.Frame), "committed"}, ok
}

func (state sourceProductCreationsState) nativeInvoicePDFStreamPending() *nativeInvoicePDFStreamOffer {
	if state.NativeInvoicePDFStream == nil {
		return nil
	}
	return state.NativeInvoicePDFStream.Pending
}

func (cfg *sourceCreationStreamConfig) permitsInvoicePDFOffer(state sourceProductCreationsState) bool {
	return cfg != nil && cfg.nativeInvoicePDFScope != "" && state.NativeInvoicePDFs != nil &&
		state.NativeInvoicePDFs.ScopeSHA == cfg.nativeInvoicePDFScope
}

func (state sourceProductCreationsState) nextNativeInvoicePDF() (string, error) {
	if state.NativeInvoicePDFs == nil {
		return "", nil
	}
	best := ""
	var first time.Time
	for digest, raw := range state.NativeInvoicePDFs.Digests {
		if raw == "" {
			continue // the silent baseline is never an event
		}
		if stream := state.NativeInvoicePDFStream; stream != nil {
			if _, done := stream.Received[digest]; done {
				continue
			}
		}
		event, _, ok := nativePDFReadyEvent(state.NativeInvoicePDFs, state.SourceID, digest)
		if !ok {
			return "", errNativeInvoicePDF
		}
		if best == "" || event.ObservedAt.Before(first) || (event.ObservedAt.Equal(first) && digest < best) {
			best, first = digest, event.ObservedAt
		}
	}
	return best, nil
}

func (j *sourceProductCreations) offerNativeInvoicePDF(digest string) ([]byte, error) {
	next := j.state
	stream := *next.Stream
	if !j.lifecycle.stream.permitsInvoicePDFOffer(next) || digest == "" || stream.Acked != stream.Tail ||
		stream.Tail == ^uint64(0) || stream.OfferedFrameSHA != "" {
		return nil, errNativeInvoicePDF
	}
	var pdf nativeInvoicePDFStreamState
	if next.NativeInvoicePDFStream != nil {
		pdf = *next.NativeInvoicePDFStream
	}
	if _, done := pdf.Received[digest]; pdf.Pending != nil || done {
		return nil, errNativeInvoicePDF
	}
	cursor := stream.Tail + 1
	raw, err := buildNativeInvoicePDFStreamFrame(next.NativeInvoicePDFs, next.SourceID, digest, cursor)
	if err != nil || len(raw) > 4096 {
		return nil, errNativeInvoicePDF
	}
	pdf.Pending = &nativeInvoicePDFStreamOffer{cursor, digest, raw}
	stream.Tail, stream.OfferedFrameSHA = cursor, lifecycleHash(raw)
	next.NativeInvoicePDFStream, next.Stream = &pdf, &stream
	if err := j.persist(next); err != nil {
		return nil, err
	}
	return bytes.Clone(raw), nil
}

func (state sourceProductCreationsState) withNativeInvoicePDFAck(ack sourceCreationStreamAck) sourceProductCreationsState {
	pdf := *state.NativeInvoicePDFStream
	pdf.Received = maps.Clone(pdf.Received)
	if pdf.Received == nil {
		pdf.Received = make(map[string]nativePatrisOrderStreamReceipt)
	}
	pdf.Received[pdf.Pending.Digest] = nativePatrisOrderStreamReceipt{ack.Cursor, ack.FrameSHA}
	pdf.Pending = nil
	state.NativeInvoicePDFStream = &pdf
	return state
}
