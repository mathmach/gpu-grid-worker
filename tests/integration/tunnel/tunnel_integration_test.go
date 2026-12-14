package tunnel_test

import (
	"bytes"
	"errors"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mathmach/gpu-grid-worker/pkg/infrastructure/tunnel"
	"github.com/mathmach/gpu-grid-worker/pkg/protocol"
	"github.com/mathmach/gpu-grid-worker/tests/integration/testkit"
)

type stalledWriteCloser struct {
	unblock chan struct{}
	closed  atomic.Bool
}

func newStalledWriteCloser() *stalledWriteCloser {
	return &stalledWriteCloser{unblock: make(chan struct{})}
}

func (s *stalledWriteCloser) Write(p []byte) (int, error) {
	<-s.unblock
	if s.closed.Load() {
		return 0, io.ErrClosedPipe
	}
	return len(p), nil
}

func (s *stalledWriteCloser) Close() error {
	if s.closed.CompareAndSwap(false, true) {
		close(s.unblock)
	}
	return nil
}

type collectorWriteCloser struct {
	mu     sync.Mutex
	buf    bytes.Buffer
	doneCh chan struct{}
	once   sync.Once
}

func newCollectorWriteCloser() *collectorWriteCloser {
	return &collectorWriteCloser{doneCh: make(chan struct{})}
}

func (c *collectorWriteCloser) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.Write(p)
}

func (c *collectorWriteCloser) Close() error {
	c.once.Do(func() {
		close(c.doneCh)
	})
	return nil
}

func (c *collectorWriteCloser) String() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.String()
}

func TestStreamDemuxerEliminatesHeadOfLineBlockingAndEvictsOverflow(t *testing.T) {
	var evictedID atomic.Uint32
	evictedCh := make(chan error, 1)

	demux := tunnel.NewStreamDemuxer(tunnel.DemuxerOptions{
		BufferCapacity: 8,
		EnqueueTimeout: 5 * time.Millisecond,
		WriteTimeout:   500 * time.Millisecond,
		OnStreamEvict: func(streamID uint32, reason error) {
			evictedID.Store(streamID)
			select {
			case evictedCh <- reason:
			default:
			}
		},
	})
	defer demux.CloseAll()

	stalled := newStalledWriteCloser()
	fast := newCollectorWriteCloser()
	demux.Register(1, stalled)
	demux.Register(2, fast)

	assertFastStreamBypassesStalledPeer(t, demux, fast)
	assertStalledStreamEvictedOnOverflow(t, demux, &evictedID, evictedCh)
}

func assertFastStreamBypassesStalledPeer(t *testing.T, demux *tunnel.StreamDemuxer, fast *collectorWriteCloser) {
	t.Helper()
	dispatchRepeatedFrames(t, demux, 1, 6, []byte("stalled-rpc-tensor"))
	dispatchRepeatedFrames(t, demux, 2, 20, []byte("fast|"))
	demux.CloseStream(2)

	testkit.AwaitSignal(t, fast.doneCh, 2*time.Second, "fast stream completion")
	wantFast := string(bytes.Repeat([]byte("fast|"), 20))
	if fast.String() != wantFast {
		t.Fatalf("expected FIFO payload %q, got %q", wantFast, fast.String())
	}
}

func dispatchRepeatedFrames(t *testing.T, demux *tunnel.StreamDemuxer, streamID uint32, count int, body []byte) {
	t.Helper()
	for range count {
		if !demux.DispatchFrame(protocol.EncodeStreamFrame(streamID, body)) {
			t.Fatalf("expected stream %d frame to enqueue without blocking", streamID)
		}
	}
}

func assertStalledStreamEvictedOnOverflow(t *testing.T, demux *tunnel.StreamDemuxer, evictedID *atomic.Uint32, evictedCh <-chan error) {
	t.Helper()
	for range 10 {
		demux.DispatchFrame(protocol.EncodeStreamFrame(1, []byte("overflow")))
	}
	reason := testkit.AwaitValue(t, evictedCh, 2*time.Second, "stalled stream eviction")
	if !errors.Is(reason, tunnel.ErrStreamBufferFull) || evictedID.Load() != 1 {
		t.Fatalf("expected stream 1 evicted with ErrStreamBufferFull, got id=%d reason=%v", evictedID.Load(), reason)
	}
	if demux.HasStream(1) {
		t.Fatal("expected evicted stream 1 removed from active streams")
	}
}

func TestStreamDemuxerHalfCloseDrainsQueuedFramesOverNetPipe(t *testing.T) {
	readerConn, writerConn := net.Pipe()
	t.Cleanup(func() { testkit.MustClose(t, readerConn, "net.Pipe reader") })

	demux := tunnel.NewStreamDemuxer(tunnel.DemuxerOptions{
		BufferCapacity: 16,
		EnqueueTimeout: 20 * time.Millisecond,
		WriteTimeout:   time.Second,
	})
	defer demux.CloseAll()

	demux.Register(77, writerConn)
	chunks := [][]byte{
		[]byte("HTTP/1.1 200 OK\r\n\r\n"),
		[]byte("data: {\"delta\":\"a\"}\n\n"),
		[]byte("data: [DONE]\n\n"),
	}
	for _, ch := range chunks {
		if !demux.Enqueue(77, ch) {
			t.Fatal("expected Enqueue before CloseStream to succeed")
		}
	}
	demux.CloseStream(77)
	if demux.Enqueue(77, []byte("post-close-frame")) {
		t.Fatal("expected Enqueue after CloseStream to return false")
	}

	readDone := make(chan []byte, 1)
	readErrCh := make(chan error, 1)
	go func() {
		all, err := io.ReadAll(readerConn)
		if err != nil {
			readErrCh <- err
			return
		}
		readDone <- all
	}()

	timer := time.NewTimer(2 * time.Second)
	defer timer.Stop()
	select {
	case err := <-readErrCh:
		t.Fatalf("unexpected net.Pipe read error: %v", err)
	case got := <-readDone:
		want := string(bytes.Join(chunks, nil))
		if string(got) != want {
			t.Fatalf("expected half-close drain to deliver all queued chunks %q, got %q", want, string(got))
		}
	case <-timer.C:
		t.Fatal("timed out waiting for half-close stream drain")
	}
}

func TestStreamDemuxerDispatchOwnedFrameAndReserveLoopbackPort(t *testing.T) {
	demux := tunnel.NewStreamDemuxer(tunnel.DemuxerOptions{BufferCapacity: 4})
	defer demux.CloseAll()

	dst := newCollectorWriteCloser()
	demux.Register(9, dst)
	owned := protocol.EncodeStreamFrame(9, []byte("zero-copy-payload"))
	if !demux.DispatchOwnedFrame(owned) {
		t.Fatal("expected DispatchOwnedFrame to succeed")
	}
	demux.CloseStream(9)
	testkit.AwaitSignal(t, dst.doneCh, 2*time.Second, "DispatchOwnedFrame delivery")
	if got := dst.String(); got != "zero-copy-payload" {
		t.Fatalf("unexpected DispatchOwnedFrame payload %q", got)
	}

	port, err := tunnel.ReserveLoopbackPort()
	if err != nil || port <= 0 || port > 65535 {
		t.Fatalf("expected valid loopback port, got port=%d err=%v", port, err)
	}
}
