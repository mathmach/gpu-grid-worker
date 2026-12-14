package wsconn_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/mathmach/gpu-grid-worker/pkg/protocol"
	"github.com/mathmach/gpu-grid-worker/pkg/wsconn"
	"github.com/mathmach/gpu-grid-worker/tests/integration/testkit"
)

type pipeAddr string

func (a pipeAddr) Network() string { return "pipe" }
func (a pipeAddr) String() string  { return string(a) }

type inMemoryPipeListener struct {
	ch     chan net.Conn
	closed chan struct{}
	once   sync.Once
}

func newInMemoryPipeListener() *inMemoryPipeListener {
	return &inMemoryPipeListener{
		ch:     make(chan net.Conn, 8),
		closed: make(chan struct{}),
	}
}

func (l *inMemoryPipeListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.ch:
		return c, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *inMemoryPipeListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

func (l *inMemoryPipeListener) Addr() net.Addr { return pipeAddr("inmemory") }

type deadlineBlockingConn struct {
	net.Conn
	blockWrites  atomic.Bool
	enteredWrite chan struct{}
	enterOnce    sync.Once
	writeBlock   chan struct{}
	mu           sync.Mutex
	writeDead    time.Time
}

func (c *deadlineBlockingConn) SetWriteDeadline(t time.Time) error {
	c.mu.Lock()
	c.writeDead = t
	c.mu.Unlock()
	return c.Conn.SetWriteDeadline(t)
}

func (c *deadlineBlockingConn) Write(p []byte) (int, error) {
	if !c.blockWrites.Load() {
		return c.Conn.Write(p)
	}
	c.enterOnce.Do(func() { close(c.enteredWrite) })
	c.mu.Lock()
	dl := c.writeDead
	c.mu.Unlock()
	var timerCh <-chan time.Time
	if !dl.IsZero() {
		wait := time.Until(dl)
		if wait <= 0 {
			return 0, os.ErrDeadlineExceeded
		}
		timer := time.NewTimer(wait)
		defer timer.Stop()
		timerCh = timer.C
	}
	select {
	case <-c.writeBlock:
		return 0, net.ErrClosed
	case <-timerCh:
		return 0, os.ErrDeadlineExceeded
	}
}

func (c *deadlineBlockingConn) Close() error {
	select {
	case <-c.writeBlock:
	default:
		close(c.writeBlock)
	}
	return c.Conn.Close()
}

func closeQuietly(c interface{ Close() error }) {
	if err := c.Close(); err != nil {
		return
	}
}

func openInMemoryWSPair(t *testing.T, wrapClient func(net.Conn) net.Conn) (*wsconn.Conn, *wsconn.Conn, func()) {
	t.Helper()
	ln := newInMemoryPipeListener()
	serverCh := make(chan *websocket.Conn, 1)
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			sc, err := upgrader.Upgrade(w, r, nil)
			if err == nil {
				serverCh <- sc
			}
		}),
	}
	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) && !errors.Is(err, net.ErrClosed) {
			return
		}
	}()

	dialer := websocket.Dialer{
		NetDialContext: func(_ context.Context, _, _ string) (net.Conn, error) {
			cSide, sSide := net.Pipe()
			ln.ch <- sSide
			if wrapClient != nil {
				return wrapClient(cSide), nil
			}
			return cSide, nil
		},
	}
	clientRaw, resp, err := dialer.Dial("ws://inmemory.local/ws", nil)
	if resp != nil && resp.Body != nil {
		closeQuietly(resp.Body)
	}
	if err != nil {
		closeQuietly(srv)
		closeQuietly(ln)
		t.Fatalf("in-memory websocket dial failed: %v", err)
	}
	serverRaw := testkit.AwaitValue(t, serverCh, 2*time.Second, "in-memory websocket server upgrade")
	clientSafe := wsconn.New(clientRaw)
	serverSafe := wsconn.New(serverRaw)
	cleanup := func() {
		closeQuietly(clientSafe)
		closeQuietly(serverSafe)
		closeQuietly(srv)
		closeQuietly(ln)
	}
	return clientSafe, serverSafe, cleanup
}

type wsRxResult struct {
	textCount int
	binCount  int
	err       error
}

func TestSafeConnSendStreamChunkFramingAndConcurrentWrites(t *testing.T) {
	client, server, cleanup := openInMemoryWSPair(t, nil)
	defer cleanup()

	go drainWSClientReads(client)

	const workers = 6
	const framesPerWorker = 8
	total := workers*framesPerWorker + workers*2

	rxDone := make(chan wsRxResult, 1)
	go collectServerWSFrames(server, total, rxDone)

	sendConcurrentWorkerFrames(t, client, workers, framesPerWorker)

	got := testkit.AwaitValue(t, rxDone, 5*time.Second, "concurrent framing receive")
	if got.err != nil || got.binCount != workers*framesPerWorker || got.textCount != workers*2 {
		t.Fatalf("unexpected concurrent framing result: %+v", got)
	}
}

func drainWSClientReads(client *wsconn.Conn) {
	for {
		if _, _, err := client.ReadFrame(); err != nil {
			return
		}
	}
}

func collectServerWSFrames(server *wsconn.Conn, total int, rxDone chan<- wsRxResult) {
	var res wsRxResult
	for range total {
		isBin, data, err := server.ReadFrame()
		if err != nil {
			res.err = err
			break
		}
		if err := validateReceivedWSFrame(isBin, data, &res); err != nil {
			res.err = err
			break
		}
	}
	rxDone <- res
}

func validateReceivedWSFrame(isBin bool, data []byte, res *wsRxResult) error {
	if isBin {
		id, payload, ok := protocol.DecodeStreamFrame(data)
		if !ok || id == 0 || !bytes.Equal(payload, []byte("chunk-data")) {
			return errors.New("corrupted binary stream frame")
		}
		res.binCount++
		return nil
	}
	var msg protocol.ControlMsg
	if uErr := json.Unmarshal(data, &msg); uErr != nil || msg.Type != protocol.ControlState {
		return errors.New("corrupted JSON text frame")
	}
	res.textCount++
	return nil
}

func sendConcurrentWorkerFrames(t *testing.T, client *wsconn.Conn, workers, framesPerWorker int) {
	t.Helper()
	var wg sync.WaitGroup
	for w := 1; w <= workers; w++ {
		wg.Add(1)
		streamID := uint32(w)
		go func() {
			defer wg.Done()
			sendSingleWorkerBurst(t, client, streamID, framesPerWorker)
		}()
	}
	wg.Wait()
}

func sendSingleWorkerBurst(t *testing.T, client *wsconn.Conn, streamID uint32, framesPerWorker int) {
	if err := client.SendPing([]byte("p"), time.Second); err != nil {
		t.Errorf("SendPing error: %v", err)
	}
	if err := client.SendJSON(protocol.ControlMsg{Type: protocol.ControlState, PoolID: "p1"}, time.Second); err != nil {
		t.Errorf("SendJSON error: %v", err)
	}
	if err := client.SendText([]byte(`{"type":"state","poolId":"p1"}`), time.Second); err != nil {
		t.Errorf("SendText error: %v", err)
	}
	for range framesPerWorker {
		if err := client.SendStreamChunk(streamID, []byte("chunk-data"), time.Second); err != nil {
			t.Errorf("SendStreamChunk error: %v", err)
			return
		}
	}
}

func TestSafeConnClosedLatchSkipsJSONMarshalAndPreLockDeadlineEnforced(t *testing.T) {
	var blocker *deadlineBlockingConn
	client, server, cleanup := openInMemoryWSPair(t, func(raw net.Conn) net.Conn {
		blocker = &deadlineBlockingConn{
			Conn:         raw,
			enteredWrite: make(chan struct{}),
			writeBlock:   make(chan struct{}),
		}
		return blocker
	})
	defer cleanup()

	go drainWSClientReads(server)

	blocker.blockWrites.Store(true)
	firstDone := make(chan error, 1)
	go func() {
		firstDone <- client.SendBinary(bytes.Repeat([]byte{'x'}, 8192), 30*time.Millisecond)
	}()

	testkit.AwaitSignal(t, blocker.enteredWrite, 2*time.Second, "blocked writer entry")
	contendedErr := client.SendJSON(protocol.ControlMsg{Type: protocol.ControlState}, 5*time.Millisecond)
	firstErr := testkit.AwaitValue(t, firstDone, 2*time.Second, "blocked SendBinary result")
	if firstErr == nil {
		t.Fatal("expected blocked SendBinary to fail on write deadline")
	}
	if !errors.Is(contendedErr, os.ErrDeadlineExceeded) && !errors.Is(contendedErr, wsconn.ErrSocketClosed) {
		t.Fatalf("expected contended SendJSON to fail with ErrDeadlineExceeded or ErrSocketClosed, got %v", contendedErr)
	}

	unmarshalable := struct {
		Fn func()
	}{Fn: func() {}}
	if err := client.SendJSON(unmarshalable, time.Second); !errors.Is(err, wsconn.ErrSocketClosed) {
		t.Fatalf("expected closed latch to return ErrSocketClosed before json.Marshal, got %v", err)
	}
	if err := client.SendStreamChunk(1, []byte("abc"), time.Second); !errors.Is(err, wsconn.ErrSocketClosed) {
		t.Fatalf("expected SendStreamChunk after write failure to return ErrSocketClosed, got %v", err)
	}
}
