package server

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"time"

	"github.com/gorilla/websocket"
)

const (
	creationStreamWriteTimeout = 5 * time.Second
	creationStreamPingInterval = 20 * time.Second
	creationStreamReadTimeout  = 45 * time.Second
	trackedUpdatesHeader       = "X-Patris-Track-Updates"
	trackedStockReorderHeader  = "X-Patris-Track-Reorder"
	nativeOrdersHeader         = "X-Patris-Track-Orders"
	nativeInvoicePDFHeader     = "X-Patris-Track-Invoice-PDF"
)

type sourceCreationStreamSubscription struct {
	Schema     string `json:"schema"`
	Type       string `json:"type"`
	ConsumerID string `json:"consumer_id"`
	SourceID   string `json:"source_id"`
	Dataset    string `json:"dataset"`
}

type sourceCreationStreamHello struct {
	sourceCreationStreamSubscription
	Cursor      uint64                   `json:"cursor,string"`
	LastReceipt *sourceCreationStreamAck `json:"last_receipt,omitempty"`
}

func (s *Server) creationStreamAvailable() bool {
	outbox := s.sourceDeliveryOutbox
	if outbox == nil {
		return false
	}
	outbox.mu.Lock()
	defer outbox.mu.Unlock()
	journal, ok := outbox.creationStreamLocked()
	return ok && journal.lifecycle.stream.token() != ""
}

func trustedCreationStreamTransport(r *http.Request) bool {
	// No forwarding-header trust. An existing TLS terminator or SSH tunnel
	// must connect to the loopback backend; plaintext LAN sockets are denied.
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	return r.TLS != nil || (err == nil && net.ParseIP(host).IsLoopback())
}

func creationStreamControlFields(raw []byte, keys ...string) bool {
	fields := lifecycleReceiptFields(raw)
	if len(fields) != len(keys) || !wellFormedSourceCreationJournalStrings(raw) {
		return false
	}
	for _, key := range keys {
		if fields[key] == nil {
			return false
		}
	}
	return true
}

func (s *Server) handleCreationStreamWebSocket(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	reject := func(status int, code string) {
		writeJSONStatus(w, status, map[string]string{"error": code})
	}
	outbox := s.sourceDeliveryOutbox
	if outbox == nil {
		reject(http.StatusServiceUnavailable, "product_creation_stream_unavailable")
		return
	}
	outbox.mu.Lock()
	journal, available := outbox.creationStreamLocked()
	if !available || journal.lifecycle.stream.token() == "" {
		outbox.mu.Unlock()
		reject(http.StatusServiceUnavailable, "product_creation_stream_unavailable")
		return
	}
	if !trustedCreationStreamTransport(r) || len(r.Header.Values("Origin")) != 0 || r.URL.RawQuery != "" || r.URL.ForceQuery {
		outbox.mu.Unlock()
		reject(http.StatusForbidden, "product_creation_stream_transport_denied")
		return
	}
	token := journal.lifecycle.stream.token()
	if token == "" || !bearerTokenAuthorized(r, token) {
		outbox.mu.Unlock()
		w.Header().Set("WWW-Authenticate", `Bearer realm="patris-lifecycle"`)
		reject(http.StatusUnauthorized, "product_creation_stream_unauthorized")
		return
	}
	if outbox.streamConnected {
		outbox.mu.Unlock()
		reject(http.StatusConflict, "product_creation_stream_consumer_connected")
		return
	}
	outbox.streamConnected = true
	values := r.Header.Values(trackedUpdatesHeader)
	tracked := len(values) == 1 && values[0] == "1"
	values = r.Header.Values(trackedStockReorderHeader)
	reorder := len(values) == 1 && values[0] == "1"
	values = r.Header.Values(nativeOrdersHeader)
	orders := len(values) == 1 && values[0] == "1"
	values = r.Header.Values(nativeInvoicePDFHeader)
	invoices := len(values) == 1 && values[0] == "1"
	hello := sourceCreationStreamHello{
		sourceCreationStreamSubscription: sourceCreationStreamSubscription{
			Schema: sourceCreationStreamSchema, Type: "hello", ConsumerID: journal.state.Stream.ConsumerID,
			SourceID: journal.state.SourceID, Dataset: journal.state.Dataset,
		},
		Cursor: journal.state.Stream.Acked, LastReceipt: journal.state.Stream.LastReceipt,
	}
	outbox.mu.Unlock()
	defer func() {
		outbox.mu.Lock()
		outbox.streamConnected = false
		outbox.mu.Unlock()
	}()

	upgrader := websocket.Upgrader{
		HandshakeTimeout: creationStreamWriteTimeout,
		Subprotocols:     []string{productLifecycleWebSocketProtocol},
		CheckOrigin:      func(req *http.Request) bool { return len(req.Header.Values("Origin")) == 0 },
	}
	conn, err := upgrader.Upgrade(w, r, w.Header())
	if err != nil {
		return
	}
	defer conn.Close()
	if conn.Subprotocol() != productLifecycleWebSocketProtocol {
		return
	}
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	serveCreationStreamSocket(ctx, s.backgroundCtx, conn, outbox, hello, tracked, reorder, orders, invoices)
}

func serveCreationStreamSocket(ctx, shutdown context.Context, conn *websocket.Conn, outbox *sourceDeliveryOutbox, hello sourceCreationStreamHello, tracked, reorder, orders, invoices bool) {
	var heartbeat sourceCreationStreamHeartbeats
	var readyAt string
	evidence := sourceCreationStreamFailure{"subscribe", "not_ready", 0}
	writtenCode := 0
	defer func() {
		row := sourceCreationStreamCloseEvidence{
			ClosedAt: time.Now().UTC(), ReadyAt: readyAt, Phase: evidence.phase, Kind: evidence.kind,
			ReceivedCode: evidence.peerCode, WrittenCode: writtenCode,
			LastPing: creationStreamClockText(heartbeat.ping.Load()), LastPong: creationStreamClockText(heartbeat.pong.Load()),
			LastPeerPing: creationStreamClockText(heartbeat.peerPing.Load()), LastPongWrite: creationStreamClockText(heartbeat.pongWrite.Load()),
		}
		if failed := heartbeat.pongFailure.Load(); failed != nil {
			row.LastPongFailure = failed.at.Format(time.RFC3339Nano)
			row.PongFailureKind = failed.kind
		}
		outbox.streamCloseHistory.record(row)
	}()
	closeWith := func(code int, message string) {
		if conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(code, message), time.Now().Add(creationStreamWriteTimeout)) == nil {
			writtenCode = code
		}
	}
	conn.SetReadLimit(lifecycleMaxReceiptBytes)
	if err := conn.SetReadDeadline(time.Now().Add(creationStreamWriteTimeout)); err != nil {
		evidence = creationStreamFailure("subscribe_deadline", err)
		return
	}
	kind, data, err := conn.ReadMessage()
	subscription := hello.sourceCreationStreamSubscription
	subscription.Type = "subscribe"
	var got sourceCreationStreamSubscription
	if err != nil || kind != websocket.TextMessage || !creationStreamControlFields(data, "schema", "type", "consumer_id", "source_id", "dataset") ||
		json.Unmarshal(data, &got) != nil || got != subscription {
		evidence = sourceCreationStreamFailure{"subscribe", "invalid_subscription", 0}
		if err != nil {
			evidence = creationStreamFailure("subscribe_read", err)
		}
		closeWith(websocket.ClosePolicyViolation, "exact lifecycle scope required")
		return
	}
	if err := conn.SetWriteDeadline(time.Now().Add(creationStreamWriteTimeout)); err != nil {
		evidence = creationStreamFailure("hello_deadline", err)
		return
	}
	if err := conn.WriteJSON(hello); err != nil {
		evidence = creationStreamFailure("hello_write", err)
		return
	}
	if err := conn.SetReadDeadline(time.Now().Add(creationStreamReadTimeout)); err != nil {
		evidence = creationStreamFailure("stream_deadline", err)
		return
	}
	readyAt = time.Now().UTC().Format(time.RFC3339Nano)
	conn.SetPingHandler(func(data string) error {
		// The pinned Gorilla default answers with the same bytes and a
		// one-second control-write budget. Capture the typed result before
		// the default suppression of temporary errors.
		return heartbeat.handlePing(func() error {
			return conn.WriteControl(websocket.PongMessage, []byte(data), time.Now().Add(time.Second))
		})
	})
	conn.SetPongHandler(func(string) error {
		heartbeat.pong.Store(time.Now().UnixNano())
		return conn.SetReadDeadline(time.Now().Add(creationStreamReadTimeout))
	})
	acks := make(chan sourceCreationStreamAck)
	readerExit := make(chan sourceCreationStreamFailure, 1)
	// Only this reader handles input (including pong). The output loop owns
	// all writes and closes the socket on exit to release the reader.
	go func() {
		failure := sourceCreationStreamFailure{"stream_read", "request_cancelled", 0}
		defer func() {
			readerExit <- failure
			close(acks)
		}()
		for {
			kind, raw, err := conn.ReadMessage()
			var ack sourceCreationStreamAck
			if err != nil {
				failure = creationStreamFailure("stream_read", err)
				return
			}
			if kind != websocket.TextMessage || !creationStreamControlFields(raw, "schema", "type", "cursor", "event_id", "event_sha256", "frame_sha256", "admission_state") ||
				json.Unmarshal(raw, &ack) != nil {
				failure = sourceCreationStreamFailure{"stream_read", "invalid_control", 0}
				return
			}
			select {
			case acks <- ack:
			case <-ctx.Done():
				return
			}
		}
	}()
	ping := time.NewTicker(creationStreamPingInterval)
	defer ping.Stop()
	var stop <-chan struct{}
	if shutdown != nil {
		stop = shutdown.Done()
	}
	waiting := false
	receiptOnly := false
	write := func(raw []byte) error {
		if err := conn.SetWriteDeadline(time.Now().Add(creationStreamWriteTimeout)); err != nil {
			evidence = creationStreamFailure("frame_deadline", err)
			return err
		}
		err := conn.WriteMessage(websocket.TextMessage, raw)
		if err != nil {
			evidence = creationStreamFailure("frame_write", err)
		}
		return err
	}
	for {
		if !waiting {
			select {
			case <-ctx.Done():
				evidence = sourceCreationStreamFailure{"stream", "request_cancelled", 0}
				return
			case <-stop:
				evidence = sourceCreationStreamFailure{"stream", "server_shutdown", 0}
				return
			default:
			}
			raw, recovery, err := outbox.nextCreationStreamFrameWithInvoices(tracked, reorder, orders, invoices)
			if err != nil {
				evidence = sourceCreationStreamFailure{"outbox", "persistence_unavailable", 0}
				closeWith(websocket.CloseInternalServerErr, "lifecycle persistence unavailable")
				return
			}
			if raw != nil {
				if write(raw) != nil {
					return
				}
				waiting, receiptOnly = true, recovery
			}
		}
		select {
		case <-ctx.Done():
			evidence = sourceCreationStreamFailure{"stream", "request_cancelled", 0}
			return
		case <-stop:
			evidence = sourceCreationStreamFailure{"stream", "server_shutdown", 0}
			return
		case <-outbox.streamWake:
		case <-ping.C:
			if err := conn.WriteControl(websocket.PingMessage, nil, time.Now().Add(creationStreamWriteTimeout)); err != nil {
				evidence = creationStreamFailure("ping_write", err)
				return
			}
			heartbeat.ping.Store(time.Now().UnixNano())
		case ack, ok := <-acks:
			if !ok {
				evidence = <-readerExit
				return
			}
			if waiting && receiptOnly && ack.Type == "resume" {
				raw, err := outbox.resumeCreationStreamFrameWithInvoices(ack, orders, invoices)
				if err != nil {
					evidence = sourceCreationStreamFailure{"receipt", "resume_denied", 0}
					closeWith(websocket.ClosePolicyViolation, "exact unacquired lifecycle receipt required")
					return
				}
				if write(raw) != nil {
					return
				}
				receiptOnly = false
				continue
			}
			if !waiting || outbox.acknowledgeCreationStreamFrameWithInvoices(ack, reorder, orders, invoices) != nil {
				evidence = sourceCreationStreamFailure{"receipt", "ack_denied", 0}
				closeWith(websocket.ClosePolicyViolation, "exact committed lifecycle receipt required")
				return
			}
			// A persisted ACK can always be read from hello after reconnect.
			// An explicit confirmation also lets the live client retire it.
			confirm := struct {
				Schema   string `json:"schema"`
				Type     string `json:"type"`
				Cursor   uint64 `json:"cursor,string"`
				FrameSHA string `json:"frame_sha256"`
			}{sourceCreationStreamSchema, "acknowledged", ack.Cursor, ack.FrameSHA}
			if err := conn.SetWriteDeadline(time.Now().Add(creationStreamWriteTimeout)); err != nil {
				evidence = creationStreamFailure("acknowledged_deadline", err)
				return
			}
			if err := conn.WriteJSON(confirm); err != nil {
				evidence = creationStreamFailure("acknowledged_write", err)
				return
			}
			waiting = false
		}
	}
}
