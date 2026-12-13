package server

import (
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestCreationStreamCloseEvidenceOnOwnedNativeSocket(t *testing.T) {
	server, _, cfg, baseline, start := creationStreamFixture(t)
	outbox := server.sourceDeliveryOutbox
	observeCreationStreamFixture(t, outbox, cfg, baseline, start)
	listener := httptest.NewServer(http.HandlerFunc(server.handleWebSocket))
	defer listener.Close()
	dial := func() *websocket.Conn {
		t.Helper()
		c := creationStreamTestDial(t, "ws"+strings.TrimPrefix(listener.URL, "http")+"/ws",
			http.Header{"Authorization": {"Bearer " + streamTestToken}}, http.StatusSwitchingProtocols)
		hello := subscribeCreationStreamFixture(t, c, baseline.Source.ID)
		if hello.Cursor != 0 || hello.LastReceipt != nil {
			t.Fatal("opening an idle diagnostic fixture changed the silent floor")
		}
		return c
	}

	first := dial()
	deadline := time.Now().Add(time.Second)
	if first.WriteControl(websocket.PingMessage, []byte("fixture-ping-bytes-do-not-retain"), deadline) != nil ||
		first.WriteControl(websocket.PongMessage, []byte("fixture-pong-bytes-do-not-retain"), deadline) != nil ||
		first.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseGoingAway,
			"fixture-close-reason-do-not-retain"), deadline) != nil {
		t.Fatal("bounded control writes failed")
	}
	_ = first.SetReadDeadline(deadline)
	_, _, _ = first.ReadMessage() // allow the standard close reply; no data frame
	waitCreationStreamClosed(t, first, outbox)

	second := dial()
	if err := second.UnderlyingConn().Close(); err != nil {
		t.Fatal(err)
	}
	waitCreationStreamClosed(t, second, outbox)
	projection := outbox.status()
	rows, exact := projection["lifecycle_stream_recent_closes"].([]sourceCreationStreamCloseEvidence)
	if !exact || len(rows) != 2 || rows[0].Phase != "stream_read" || rows[0].Kind != "peer_close" ||
		rows[0].ReceivedCode != websocket.CloseGoingAway || rows[0].ReadyAt == "" ||
		rows[0].LastPong == "" || rows[0].LastPeerPing == "" || rows[0].LastPongWrite == "" || rows[0].LastPongFailure != "" ||
		rows[1].Kind != "abnormal_end" || rows[1].ReceivedCode != 0 || rows[1].ClosedAt.Before(rows[0].ClosedAt) {
		t.Fatalf("transport did not distinguish an actual peer close frame from an abnormal end: %#v", rows)
	}
	encoded, err := json.Marshal(rows)
	if err != nil || strings.Contains(string(encoded), "do-not-retain") || strings.Contains(string(encoded), streamTestToken) {
		t.Fatal("raw peer data entered the operational evidence")
	}
	state := outbox.productCreations.state.Stream
	if state.Acked != 0 || state.Tail != 0 || state.OfferedFrameSHA != "" || state.LastReceipt != nil || outbox.state.Active != nil {
		t.Fatal("connection evidence changed durable cursor or ordinary queue")
	}
}

func TestCreationStreamPongEvidenceKeepsDefaultSuppression(t *testing.T) {
	var heartbeat sourceCreationStreamHeartbeats
	if err := heartbeat.handlePing(func() error { return websocket.ErrCloseSent }); err != nil {
		t.Fatal("sent-close suppression changed")
	}
	stop := &net.OpError{Op: "write", Err: os.ErrDeadlineExceeded}
	if err := heartbeat.handlePing(func() error { return stop }); err != nil {
		t.Fatal("temporary error suppression changed")
	}
	seen := heartbeat.pongFailure.Load()
	if seen == nil || seen.kind != "timeout" || heartbeat.pongWrite.Load() != 0 {
		t.Fatal("temporary Pong write failure was confused with a successful Pong")
	}
	other := errors.New("fixture-pong-other-error-do-not-retain")
	if err := heartbeat.handlePing(func() error { return other }); err != other {
		t.Fatal("failure no longer reaches the existing reader")
	}
}

func TestCreationStreamCloseClassificationAndHistoryAreBounded(t *testing.T) {
	cases := []struct {
		err  error
		kind string
	}{
		{&net.OpError{Op: "read", Err: os.ErrDeadlineExceeded}, "timeout"},
		{&net.OpError{Op: "read", Err: syscall.ECONNRESET}, "connection_reset"},
		{&net.OpError{Op: "read", Err: syscall.Errno(10054)}, "connection_reset"},
		{io.EOF, "eof"}, {net.ErrClosed, "local_closed"}, {websocket.ErrReadLimit, "read_limit"},
		{&websocket.CloseError{Code: websocket.CloseNoStatusReceived, Text: "never propagated"}, "peer_close_no_status"},
		{errors.New("never propagated"), "io_error"},
	}
	for _, test := range cases {
		got := creationStreamFailure("stream_read", test.err)
		if got.phase != "stream_read" || got.kind != test.kind || got.peerCode != 0 {
			t.Fatalf("classification %q: %#v", test.kind, got)
		}
	}
	var history sourceCreationStreamCloseHistory
	for i := 1; i <= 2*sourceCreationStreamCloseHistoryLimit; i++ {
		history.record(sourceCreationStreamCloseEvidence{ClosedAt: time.Unix(int64(i), 0).UTC(), Kind: "timeout"})
	}
	rows := history.snapshot()
	if len(rows) != sourceCreationStreamCloseHistoryLimit || rows[0].ClosedAt.Unix() != sourceCreationStreamCloseHistoryLimit+1 {
		t.Fatal("expected last bounded chronological evidence")
	}
	rows[0].Kind = "caller mutation"
	if got := history.snapshot()[0].Kind; got != "timeout" {
		t.Fatalf("snapshot shared writable history: %q", got)
	}
}
