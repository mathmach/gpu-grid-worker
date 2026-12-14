package tunnel_test

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/mathmach/gpu-grid-worker/pkg/domain/trace"
	"github.com/mathmach/gpu-grid-worker/pkg/infrastructure/tunnel"
	"github.com/mathmach/gpu-grid-worker/pkg/protocol"
)

func TestBinaryStreamFrameCodecAndNilSafety(t *testing.T) {
	payload := []byte{0xde, 0xad, 0xbe, 0xef, 0x42}
	encoded := protocol.EncodeStreamFrame(987654, payload)
	sid, body, ok := protocol.DecodeStreamFrame(encoded)
	if !ok || sid != 987654 || !bytes.Equal(body, payload) {
		t.Fatalf("frame roundtrip mismatch: sid=%d ok=%v body=%x", sid, ok, body)
	}
	if _, _, ok := protocol.DecodeStreamFrame([]byte{1, 2, 3}); ok {
		t.Fatal("expected short frame < 4 bytes to be rejected")
	}

	nilConn := tunnel.NewSafeWSConn(nil)
	if err := nilConn.SendJSON(map[string]string{"type": "state"}, 10*time.Millisecond); err == nil {
		t.Fatal("expected nil SafeWSConn to return ErrSocketClosed instead of panicking")
	}
}

func TestTraceParentInjectAndExtractAcrossControlFrames(t *testing.T) {
	wantTP := "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"
	ctx := trace.WithTraceParent(context.Background(), wantTP)

	msg := protocol.ControlMsg{Type: "tunnel_open", StreamID: 42}
	protocol.InjectTraceParent(ctx, &msg)
	if msg.TraceParent != wantTP {
		t.Fatalf("expected injected traceparent %q, got %q", wantTP, msg.TraceParent)
	}

	extractedCtx := protocol.ExtractTraceParent(context.Background(), msg)
	if got := trace.TraceParentFromContext(extractedCtx); got != wantTP {
		t.Fatalf("expected domain traceparent %q, got %q", wantTP, got)
	}

	childCtx := trace.WithTraceParent(context.Background(), wantTP)
	var fromDomain protocol.ControlMsg
	protocol.InjectTraceParent(childCtx, &fromDomain)
	if fromDomain.TraceParent != wantTP {
		t.Fatalf("expected domain-context traceparent %q, got %q", wantTP, fromDomain.TraceParent)
	}
}
