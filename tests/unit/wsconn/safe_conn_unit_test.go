package wsconn_test

import (
	"errors"
	"testing"
	"time"

	"github.com/mathmach/gpu-grid-worker/pkg/protocol"
	"github.com/mathmach/gpu-grid-worker/pkg/wsconn"
)

func TestNilSafeConnRejectsOperationsWithoutPanicking(t *testing.T) {
	var nilConn *wsconn.Conn
	if err := nilConn.SendJSON(protocol.ControlMsg{Type: protocol.ControlState}, time.Millisecond); !errors.Is(err, wsconn.ErrSocketClosed) {
		t.Fatalf("expected ErrSocketClosed on nil Conn.SendJSON, got %v", err)
	}
	if err := nilConn.SendText([]byte(`{"type":"state"}`), time.Millisecond); !errors.Is(err, wsconn.ErrSocketClosed) {
		t.Fatalf("expected ErrSocketClosed on nil Conn.SendText, got %v", err)
	}
	if err := nilConn.SendBinary([]byte("abc"), time.Millisecond); !errors.Is(err, wsconn.ErrSocketClosed) {
		t.Fatalf("expected ErrSocketClosed on nil Conn.SendBinary, got %v", err)
	}
	if err := nilConn.SendStreamChunk(1, []byte("abc"), time.Millisecond); !errors.Is(err, wsconn.ErrSocketClosed) {
		t.Fatalf("expected ErrSocketClosed on nil Conn.SendStreamChunk, got %v", err)
	}
	if err := nilConn.SendPing([]byte("p"), time.Millisecond); !errors.Is(err, wsconn.ErrSocketClosed) {
		t.Fatalf("expected ErrSocketClosed on nil Conn.SendPing, got %v", err)
	}
	if _, _, err := nilConn.ReadFrame(); !errors.Is(err, wsconn.ErrSocketClosed) {
		t.Fatalf("expected ErrSocketClosed on nil Conn.ReadFrame, got %v", err)
	}
	if err := nilConn.Close(); err != nil {
		t.Fatalf("expected nil Conn.Close to return nil, got %v", err)
	}

	wrappedNil := wsconn.New(nil)
	if err := wrappedNil.SendJSON(struct{ Fn func() }{Fn: func() {}}, time.Millisecond); !errors.Is(err, wsconn.ErrSocketClosed) {
		t.Fatalf("expected New(nil).SendJSON to fail with ErrSocketClosed before marshal, got %v", err)
	}
}
