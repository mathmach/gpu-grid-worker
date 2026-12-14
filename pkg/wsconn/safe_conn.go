package wsconn

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
)

var ErrSocketClosed = errors.New("websocket connection is closed")

const (
	ctrlWriteQueueCap = 64
	dataWriteQueueCap = 256
)

type writeKind uint8

const (
	writeControlPing writeKind = iota
	writeTextOrJSON
	writeBinary
	writeStreamChunk
)

type outboundWriteReq struct {
	kind     writeKind
	msgType  int
	streamID uint32
	payload  []byte
	deadline time.Time
	done     chan error
}

type Conn struct {
	conn      *websocket.Conn
	ctrlCh    chan outboundWriteReq
	dataCh    chan outboundWriteReq
	stopCh    chan struct{}
	closeOnce sync.Once
	closed    atomic.Bool
}

func New(conn *websocket.Conn) *Conn {
	c := &Conn{
		conn:   conn,
		ctrlCh: make(chan outboundWriteReq, ctrlWriteQueueCap),
		dataCh: make(chan outboundWriteReq, dataWriteQueueCap),
		stopCh: make(chan struct{}),
	}
	if conn != nil {
		go c.writeLoop()
	}
	return c
}

func (s *Conn) ReadFrame() (bool, []byte, error) {
	if s == nil || s.conn == nil || s.closed.Load() {
		return false, nil, ErrSocketClosed
	}
	msgType, data, err := s.conn.ReadMessage()
	if err != nil {
		return false, nil, err
	}
	return msgType == websocket.BinaryMessage, data, nil
}

func (s *Conn) SendJSON(v any, timeout time.Duration) error {
	if s == nil || s.conn == nil || s.closed.Load() {
		return ErrSocketClosed
	}
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return s.enqueueWrite(outboundWriteReq{
		kind:     writeTextOrJSON,
		msgType:  websocket.TextMessage,
		payload:  b,
		deadline: time.Now().Add(resolveTimeout(timeout, 10*time.Second)),
		done:     make(chan error, 1),
	})
}

func (s *Conn) SendText(payload []byte, timeout time.Duration) error {
	return s.enqueueWrite(outboundWriteReq{
		kind:     writeTextOrJSON,
		msgType:  websocket.TextMessage,
		payload:  payload,
		deadline: time.Now().Add(resolveTimeout(timeout, 10*time.Second)),
		done:     make(chan error, 1),
	})
}

func (s *Conn) SendBinary(frame []byte, timeout time.Duration) error {
	return s.enqueueWrite(outboundWriteReq{
		kind:     writeBinary,
		msgType:  websocket.BinaryMessage,
		payload:  frame,
		deadline: time.Now().Add(resolveTimeout(timeout, 30*time.Second)),
		done:     make(chan error, 1),
	})
}

func (s *Conn) SendStreamChunk(streamID uint32, payload []byte, timeout time.Duration) error {
	cp := append([]byte(nil), payload...)
	return s.enqueueWrite(outboundWriteReq{
		kind:     writeStreamChunk,
		streamID: streamID,
		payload:  cp,
		deadline: time.Now().Add(resolveTimeout(timeout, 30*time.Second)),
		done:     make(chan error, 1),
	})
}

func (s *Conn) SendPing(payload []byte, timeout time.Duration) error {
	return s.enqueueWrite(outboundWriteReq{
		kind:     writeControlPing,
		payload:  payload,
		deadline: time.Now().Add(resolveTimeout(timeout, 5*time.Second)),
		done:     make(chan error, 1),
	})
}

func (s *Conn) SetReadDeadline(t time.Time) error {
	if s == nil || s.conn == nil || s.closed.Load() {
		return ErrSocketClosed
	}
	return s.conn.SetReadDeadline(t)
}

func (s *Conn) EnablePongDeadlineRefresh(readTimeout time.Duration) error {
	if s == nil || s.conn == nil || s.closed.Load() {
		return ErrSocketClosed
	}
	if readTimeout <= 0 {
		return nil
	}
	s.conn.SetPongHandler(func(_ string) error {
		return s.conn.SetReadDeadline(time.Now().Add(readTimeout))
	})
	return s.conn.SetReadDeadline(time.Now().Add(readTimeout))
}

func (s *Conn) Close() error {
	if s == nil || s.conn == nil {
		return nil
	}
	var closeErr error
	s.closeOnce.Do(func() {
		s.closed.Store(true)
		if s.stopCh != nil {
			close(s.stopCh)
		}
		closeErr = s.conn.Close()
	})
	return closeErr
}

func (s *Conn) enqueueWrite(req outboundWriteReq) error {
	if s == nil || s.conn == nil || s.closed.Load() {
		return ErrSocketClosed
	}
	waitDur := time.Until(req.deadline)
	if waitDur <= 0 {
		return os.ErrDeadlineExceeded
	}
	timer := time.NewTimer(waitDur)
	defer timer.Stop()

	ch := s.dataCh
	if req.kind == writeControlPing || req.kind == writeTextOrJSON {
		ch = s.ctrlCh
	}
	select {
	case <-s.stopCh:
		return ErrSocketClosed
	case ch <- req:
	case <-timer.C:
		s.markClosedAndShutdown()
		return os.ErrDeadlineExceeded
	}

	select {
	case err := <-req.done:
		return err
	case <-s.stopCh:
		return s.resolveStoppedWriteResult(req.done)
	case <-timer.C:
		s.markClosedAndShutdown()
		return os.ErrDeadlineExceeded
	}
}

func (s *Conn) resolveStoppedWriteResult(done <-chan error) error {
	select {
	case err := <-done:
		if err != nil {
			return err
		}
		return ErrSocketClosed
	default:
		return ErrSocketClosed
	}
}

func (s *Conn) writeLoop() {
	for {
		req, ok := s.nextWriteRequest()
		if !ok {
			return
		}
		err := s.executeWrite(req)
		req.done <- err
		if err != nil {
			s.markClosedAndShutdown()
			return
		}
	}
}

func (s *Conn) nextWriteRequest() (outboundWriteReq, bool) {
	select {
	case <-s.stopCh:
		return outboundWriteReq{}, false
	case req := <-s.ctrlCh:
		return req, true
	default:
	}
	select {
	case <-s.stopCh:
		return outboundWriteReq{}, false
	case req := <-s.ctrlCh:
		return req, true
	case req := <-s.dataCh:
		return req, true
	}
}

func (s *Conn) executeWrite(req outboundWriteReq) error {
	if s.closed.Load() {
		return ErrSocketClosed
	}
	if !time.Now().Before(req.deadline) {
		return os.ErrDeadlineExceeded
	}
	if req.kind == writeControlPing {
		return s.conn.WriteControl(websocket.PingMessage, req.payload, req.deadline)
	}
	if err := s.conn.SetWriteDeadline(req.deadline); err != nil {
		return err
	}
	if req.kind == writeStreamChunk {
		return s.writeStreamFrames(req.streamID, req.payload)
	}
	return s.conn.WriteMessage(req.msgType, req.payload)
}

func (s *Conn) writeStreamFrames(streamID uint32, payload []byte) error {
	w, err := s.conn.NextWriter(websocket.BinaryMessage)
	if err != nil {
		return err
	}
	var hdr [4]byte
	binary.BigEndian.PutUint32(hdr[:], streamID)
	if _, err := w.Write(hdr[:]); err != nil {
		return closeFrameWriter(w, err)
	}
	if len(payload) > 0 {
		if _, err := w.Write(payload); err != nil {
			return closeFrameWriter(w, err)
		}
	}
	return w.Close()
}

func closeFrameWriter(w interface{ Close() error }, writeErr error) error {
	closeErr := w.Close()
	if writeErr != nil {
		return writeErr
	}
	return closeErr
}

func (s *Conn) markClosedAndShutdown() {
	if err := s.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
		return
	}
}

func resolveTimeout(timeout, fallback time.Duration) time.Duration {
	if timeout <= 0 {
		return fallback
	}
	return timeout
}
