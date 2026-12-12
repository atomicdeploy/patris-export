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
	serveCreationStreamSocket(ctx, s.backgroundCtx, conn, outbox, hello, tracked, reorder)
}

func serveCreationStreamSocket(ctx, shutdown context.Context, conn *websocket.Conn, outbox *sourceDeliveryOutbox, hello sourceCreationStreamHello, tracked, reorder bool) {
	closeWith := func(code int, message string) {
		_ = conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(code, message), time.Now().Add(creationStreamWriteTimeout))
	}
	conn.SetReadLimit(lifecycleMaxReceiptBytes)
	if conn.SetReadDeadline(time.Now().Add(creationStreamWriteTimeout)) != nil {
		return
	}
	kind, data, err := conn.ReadMessage()
	subscription := hello.sourceCreationStreamSubscription
	subscription.Type = "subscribe"
	var got sourceCreationStreamSubscription
	if err != nil || kind != websocket.TextMessage || !creationStreamControlFields(data, "schema", "type", "consumer_id", "source_id", "dataset") ||
		json.Unmarshal(data, &got) != nil || got != subscription {
		closeWith(websocket.ClosePolicyViolation, "exact lifecycle scope required")
		return
	}
	if conn.SetWriteDeadline(time.Now().Add(creationStreamWriteTimeout)) != nil || conn.WriteJSON(hello) != nil ||
		conn.SetReadDeadline(time.Now().Add(creationStreamReadTimeout)) != nil {
		return
	}
	conn.SetPongHandler(func(string) error {
		return conn.SetReadDeadline(time.Now().Add(creationStreamReadTimeout))
	})
	acks := make(chan sourceCreationStreamAck)
	// Only this reader handles input (including pong). The output loop owns
	// all writes and closes the socket on exit to release the reader.
	go func() {
		defer close(acks)
		for {
			kind, raw, err := conn.ReadMessage()
			var ack sourceCreationStreamAck
			if err != nil {
				return
			}
			if kind != websocket.TextMessage || !creationStreamControlFields(raw, "schema", "type", "cursor", "event_id", "event_sha256", "frame_sha256", "admission_state") ||
				json.Unmarshal(raw, &ack) != nil {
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
			return err
		}
		return conn.WriteMessage(websocket.TextMessage, raw)
	}
	for {
		if !waiting {
			select {
			case <-ctx.Done():
				return
			case <-stop:
				return
			default:
			}
			raw, recovery, err := outbox.nextCreationStreamFrameForCapabilities(tracked, reorder)
			if err != nil {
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
			return
		case <-stop:
			return
		case <-outbox.streamWake:
		case <-ping.C:
			if conn.WriteControl(websocket.PingMessage, nil, time.Now().Add(creationStreamWriteTimeout)) != nil {
				return
			}
		case ack, ok := <-acks:
			if !ok {
				return
			}
			if waiting && receiptOnly && ack.Type == "resume" {
				raw, err := outbox.resumeCreationStreamFrame(ack)
				if err != nil {
					closeWith(websocket.ClosePolicyViolation, "exact unacquired lifecycle receipt required")
					return
				}
				if write(raw) != nil {
					return
				}
				receiptOnly = false
				continue
			}
			if !waiting || outbox.acknowledgeCreationStreamForCapabilities(ack, reorder) != nil {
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
			if conn.SetWriteDeadline(time.Now().Add(creationStreamWriteTimeout)) != nil || conn.WriteJSON(confirm) != nil {
				return
			}
			waiting = false
		}
	}
}
