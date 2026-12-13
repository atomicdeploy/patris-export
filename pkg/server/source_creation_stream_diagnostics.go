package server

import (
	"errors"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/gorilla/websocket"
)

const sourceCreationStreamCloseHistoryLimit = 8

// Keep only bounded, process-local operational evidence. No peer reasons,
// request/response data, identifiers, address, headers, or credentials.
type sourceCreationStreamCloseEvidence struct {
	ClosedAt        time.Time `json:"closed_at"`
	ReadyAt         string    `json:"ready_at,omitempty"`
	Phase           string    `json:"phase"`
	Kind            string    `json:"kind"`
	ReceivedCode    int       `json:"close_received_code,omitempty"`
	WrittenCode     int       `json:"close_write_completed_code,omitempty"`
	LastPing        string    `json:"last_ping_written_at,omitempty"`
	LastPong        string    `json:"last_pong_received_at,omitempty"`
	LastPeerPing    string    `json:"last_peer_ping_received_at,omitempty"`
	LastPongWrite   string    `json:"last_pong_write_completed_at,omitempty"`
	LastPongFailure string    `json:"last_pong_write_failed_at,omitempty"`
	PongFailureKind string    `json:"last_pong_write_failure_kind,omitempty"`
}

type sourceCreationStreamCloseHistory struct {
	mu     sync.Mutex
	latest []sourceCreationStreamCloseEvidence
}

func (h *sourceCreationStreamCloseHistory) record(row sourceCreationStreamCloseEvidence) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.latest) == sourceCreationStreamCloseHistoryLimit {
		copy(h.latest, h.latest[1:])
		h.latest = h.latest[:len(h.latest)-1]
	}
	h.latest = append(h.latest, row)
}

func (h *sourceCreationStreamCloseHistory) snapshot() []sourceCreationStreamCloseEvidence {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]sourceCreationStreamCloseEvidence(nil), h.latest...)
}

type sourceCreationStreamFailure struct {
	phase, kind string
	peerCode    int
}

func creationStreamFailure(phase string, err error) sourceCreationStreamFailure {
	var closeErr *websocket.CloseError
	var netErr net.Error
	switch {
	case errors.As(err, &closeErr):
		switch closeErr.Code {
		case websocket.CloseNoStatusReceived:
			return sourceCreationStreamFailure{phase, "peer_close_no_status", 0}
		case websocket.CloseAbnormalClosure, websocket.CloseTLSHandshake:
			// 1006 and 1015 are local sentinels, never a valid peer frame.
			return sourceCreationStreamFailure{phase, "abnormal_end", 0}
		default:
			return sourceCreationStreamFailure{phase, "peer_close", closeErr.Code}
		}
	case errors.As(err, &netErr) && netErr.Timeout():
		return sourceCreationStreamFailure{phase, "timeout", 0}
	case errors.Is(err, syscall.ECONNRESET), errors.Is(err, syscall.Errno(10054)): // WSAECONNRESET
		return sourceCreationStreamFailure{phase, "connection_reset", 0}
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		return sourceCreationStreamFailure{phase, "eof", 0}
	case errors.Is(err, net.ErrClosed):
		return sourceCreationStreamFailure{phase, "local_closed", 0}
	case errors.Is(err, websocket.ErrReadLimit):
		return sourceCreationStreamFailure{phase, "read_limit", 0}
	default:
		return sourceCreationStreamFailure{phase, "io_error", 0}
	}
}

type sourceCreationStreamHeartbeats struct {
	ping, pong, peerPing, pongWrite atomic.Int64
	pongFailure                     atomic.Pointer[sourceCreationStreamPongFailure]
}

type sourceCreationStreamPongFailure struct {
	at   time.Time
	kind string
}

func (h *sourceCreationStreamHeartbeats) handlePing(writePong func() error) error {
	h.peerPing.Store(time.Now().UnixNano())
	err := writePong()
	if err == nil {
		h.pongWrite.Store(time.Now().UnixNano())
		return nil
	}
	h.pongFailure.Store(&sourceCreationStreamPongFailure{time.Now().UTC(), creationStreamFailure("pong_write", err).kind})
	// Match Gorilla's default Ping handler: it suppresses ErrCloseSent and
	// direct temporary net errors, returning everything else to its reader.
	if err == websocket.ErrCloseSent {
		return nil
	}
	if netErr, ok := err.(net.Error); ok && netErr.Temporary() {
		return nil
	}
	return err
}

func creationStreamClockText(unixNano int64) string {
	if unixNano == 0 {
		return ""
	}
	return time.Unix(0, unixNano).UTC().Format(time.RFC3339Nano)
}
