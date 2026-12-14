package testkit

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mathmach/gpu-grid-worker/pkg/application/worker"
	"github.com/mathmach/gpu-grid-worker/pkg/infrastructure/cas"
	"github.com/mathmach/gpu-grid-worker/pkg/infrastructure/tunnel"
	"github.com/mathmach/gpu-grid-worker/pkg/infrastructure/workerconfig"
	"github.com/mathmach/gpu-grid-worker/pkg/protocol"
)

type IsolatedRuntimeFS struct {
	worker.RuntimeFS
}

func (f IsolatedRuntimeFS) FindExistingRuntime(dataDir, binaryName string) string {
	if dataDir == "" || binaryName == "" {
		return ""
	}
	direct := filepath.Join(dataDir, binaryName)
	if st, err := os.Stat(direct); err == nil && !st.IsDir() {
		return filepath.Dir(direct)
	}
	var found string
	walkErr := filepath.WalkDir(filepath.Join(dataDir, "runtime-"+runtime.GOOS), func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() && d.Name() == binaryName {
			found = filepath.Dir(p)
			return io.EOF
		}
		return nil
	})
	if walkErr != nil && !errors.Is(walkErr, io.EOF) && !errors.Is(walkErr, os.ErrNotExist) {
		return ""
	}
	return found
}

func BaseWorkerDeps(dir, cfgPath string) worker.Dependencies {
	if cfgPath == "" {
		cfgPath = filepath.Join(dir, "config.json")
	}
	casAdapter := cas.NewWorkerCASAdapter(cas.NewRuntimeArchiveVerifier(), nil)
	gwClient := cas.NewGatewayClient()
	loopback := tunnel.NewLoopbackTransport()
	return worker.Dependencies{
		Boot: worker.BootConfig{
			DataDir: dir,
		},
		Hardware:       FakeHardware{},
		Archive:        casAdapter,
		ModelCache:     casAdapter,
		CacheInventory: casAdapter,
		ConfigStore:    workerconfig.NewWorkerConfigStore(dir, cfgPath),
		GatewayClient:  gwClient,
		Portal:         gwClient,
		RuntimeFS:      IsolatedRuntimeFS{RuntimeFS: cas.NewRuntimeFS()},
		Loopback:       loopback,
		LoopbackRelay:  loopback,
		Logger:         slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
}

func WriteFakeRuntimeDir(tb testing.TB, dataDir string) {
	tb.Helper()
	binName := "ggml-rpc-server"
	if runtime.GOOS == "windows" {
		binName = "ggml-rpc-server.exe"
	}
	rtDir := filepath.Join(dataDir, "runtime-"+runtime.GOOS)
	if err := os.MkdirAll(rtDir, 0o755); err != nil {
		tb.Fatalf("mkdir runtime: %v", err)
	}
	if err := os.WriteFile(filepath.Join(rtDir, binName), []byte("stub"), 0o755); err != nil {
		tb.Fatalf("write stub rpc binary: %v", err)
	}
}

type FakeRPCProc struct {
	Stopped atomic.Int32
	done    chan struct{}
}

func NewFakeRPCProc() *FakeRPCProc {
	return &FakeRPCProc{done: make(chan struct{})}
}

func (p *FakeRPCProc) Stop() {
	if p.Stopped.CompareAndSwap(0, 1) {
		close(p.done)
	}
}

func (p *FakeRPCProc) Done() <-chan struct{} { return p.done }

type FakeRPCSupervisor struct {
	mu         sync.Mutex
	SpawnCount atomic.Int32
	lastProc   *FakeRPCProc
}

func (s *FakeRPCSupervisor) SpawnRPC(_ context.Context, _, _ string, _ []protocol.GpuInfo, _ int) (worker.RunningRPCProcess, error) {
	s.SpawnCount.Add(1)
	proc := NewFakeRPCProc()
	s.mu.Lock()
	s.lastProc = proc
	s.mu.Unlock()
	return proc, nil
}

func (s *FakeRPCSupervisor) CurrentProc() *FakeRPCProc {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastProc
}

type FakeIdleDetector struct {
	Sec atomic.Int32
}

func (d *FakeIdleDetector) UserIdleSeconds() int {
	return int(d.Sec.Load())
}

type FakeHardware struct{}

func (FakeHardware) MachineFingerprint() string {
	return "m-111122223333444455556666777788889999aaaabbbbccccddddeeeeffff1111"
}

func (FakeHardware) ProbeGPUs(_ context.Context, _ string) ([]protocol.GpuInfo, error) {
	return []protocol.GpuInfo{
		{DeviceID: "Vulkan0", Name: "NVIDIA RTX 4090", VramTotalMiB: 24576, VramFreeMiB: 24000},
	}, nil
}

func (FakeHardware) IsDedicatedGPU(_ string) bool { return true }

type FakeTunnelSocket struct {
	mu      sync.Mutex
	sent    []protocol.ControlMsg
	inbound chan []byte
	closed  chan struct{}
	once    sync.Once
}

func NewFakeTunnelSocket() *FakeTunnelSocket {
	return &FakeTunnelSocket{
		inbound: make(chan []byte, 32),
		closed:  make(chan struct{}),
	}
}

func (s *FakeTunnelSocket) ReadFrame() (bool, []byte, error) {
	select {
	case raw := <-s.inbound:
		return false, raw, nil
	case <-s.closed:
		return false, nil, io.EOF
	}
}

func (s *FakeTunnelSocket) SendJSON(v any, _ time.Duration) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	var msg protocol.ControlMsg
	if err := json.Unmarshal(raw, &msg); err != nil {
		return err
	}
	s.mu.Lock()
	s.sent = append(s.sent, msg)
	s.mu.Unlock()
	return nil
}

func (s *FakeTunnelSocket) SendStreamChunk(_ uint32, _ []byte, _ time.Duration) error {
	return nil
}

func (s *FakeTunnelSocket) Close() error {
	s.once.Do(func() {
		close(s.closed)
	})
	return nil
}

func (s *FakeTunnelSocket) PushControl(tb testing.TB, msg protocol.ControlMsg) {
	tb.Helper()
	raw, err := json.Marshal(msg)
	if err != nil {
		tb.Fatalf("marshal control: %v", err)
	}
	s.inbound <- raw
}

func (s *FakeTunnelSocket) SentMessages() []protocol.ControlMsg {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]protocol.ControlMsg(nil), s.sent...)
}

type FakeTunnelDialer struct {
	mu      sync.Mutex
	sockets []*FakeTunnelSocket
	Dialed  chan *FakeTunnelSocket
}

func NewFakeTunnelDialer() *FakeTunnelDialer {
	return &FakeTunnelDialer{Dialed: make(chan *FakeTunnelSocket, 16)}
}

func (d *FakeTunnelDialer) Dial(_ context.Context, _ string) (worker.TunnelSocket, error) {
	sock := NewFakeTunnelSocket()
	d.mu.Lock()
	d.sockets = append(d.sockets, sock)
	d.mu.Unlock()
	d.Dialed <- sock
	return sock, nil
}

type DuplexFrame struct {
	Binary bool
	Data   []byte
}

type DuplexTunnelSocket struct {
	mu          sync.Mutex
	sent        []protocol.ControlMsg
	streamBytes map[uint32][]byte
	inbound     chan DuplexFrame
	closed      chan struct{}
	once        sync.Once
}

func NewDuplexTunnelSocket() *DuplexTunnelSocket {
	return &DuplexTunnelSocket{
		streamBytes: make(map[uint32][]byte),
		inbound:     make(chan DuplexFrame, 256),
		closed:      make(chan struct{}),
	}
}

func (s *DuplexTunnelSocket) ReadFrame() (bool, []byte, error) {
	select {
	case fr := <-s.inbound:
		return fr.Binary, fr.Data, nil
	case <-s.closed:
		return false, nil, io.EOF
	}
}

func (s *DuplexTunnelSocket) SendJSON(v any, _ time.Duration) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	var msg protocol.ControlMsg
	if err := json.Unmarshal(raw, &msg); err != nil {
		return err
	}
	s.mu.Lock()
	s.sent = append(s.sent, msg)
	s.mu.Unlock()
	return nil
}

func (s *DuplexTunnelSocket) SendStreamChunk(streamID uint32, payload []byte, _ time.Duration) error {
	s.mu.Lock()
	s.streamBytes[streamID] = append(s.streamBytes[streamID], payload...)
	s.mu.Unlock()
	return nil
}

func (s *DuplexTunnelSocket) Close() error {
	s.once.Do(func() {
		close(s.closed)
	})
	return nil
}

func (s *DuplexTunnelSocket) PushControl(tb testing.TB, msg protocol.ControlMsg) {
	tb.Helper()
	raw, err := json.Marshal(msg)
	if err != nil {
		tb.Fatalf("marshal control: %v", err)
	}
	s.inbound <- DuplexFrame{Binary: false, Data: raw}
}

func (s *DuplexTunnelSocket) PushStream(sid uint32, payload []byte) {
	s.inbound <- DuplexFrame{Binary: true, Data: protocol.EncodeStreamFrame(sid, payload)}
}

func (s *DuplexTunnelSocket) SentMessages() []protocol.ControlMsg {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]protocol.ControlMsg(nil), s.sent...)
}

func (s *DuplexTunnelSocket) ReceivedStreamData(sid uint32) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return string(s.streamBytes[sid])
}

type DuplexTunnelDialer struct {
	Dialed chan *DuplexTunnelSocket
}

func NewDuplexTunnelDialer() *DuplexTunnelDialer {
	return &DuplexTunnelDialer{Dialed: make(chan *DuplexTunnelSocket, 8)}
}

func (d *DuplexTunnelDialer) Dial(_ context.Context, _ string) (worker.TunnelSocket, error) {
	sock := NewDuplexTunnelSocket()
	d.Dialed <- sock
	return sock, nil
}

type FakeHTTPServerSoloProc struct {
	tb      testing.TB
	srv     *http.Server
	done    chan struct{}
	Stopped atomic.Int32
	once    sync.Once
}

func (p *FakeHTTPServerSoloProc) Stop() {
	p.once.Do(func() {
		p.Stopped.Store(1)
		if err := p.srv.Close(); err != nil && !errors.Is(err, http.ErrServerClosed) && !errors.Is(err, net.ErrClosed) && p.tb != nil {
			p.tb.Logf("close fake solo http server: %v", err)
		}
		close(p.done)
	})
}

func (p *FakeHTTPServerSoloProc) Done() <-chan struct{} { return p.done }

type FakeSoloSupervisor struct {
	TB       testing.TB
	Backends []string
	mu       sync.Mutex
	lastSpec worker.SoloEngineSpec
	lastProc *FakeHTTPServerSoloProc
}

func (f *FakeSoloSupervisor) SupportedBackends(_ string) []string {
	return append([]string(nil), f.Backends...)
}

func (f *FakeSoloSupervisor) SpawnSolo(_ context.Context, spec worker.SoloEngineSpec) (worker.RunningRPCProcess, error) {
	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", spec.ListenPort))
	if err != nil {
		return nil, err
	}
	srv := &http.Server{Handler: f.buildHandler(spec.ModelID)}
	proc := &FakeHTTPServerSoloProc{tb: f.TB, srv: srv, done: make(chan struct{})}
	go f.serveProc(srv, ln)
	f.mu.Lock()
	f.lastSpec = spec
	f.lastProc = proc
	f.mu.Unlock()
	return proc, nil
}

func (f *FakeSoloSupervisor) buildHandler(modelID any) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		if _, wErr := w.Write([]byte(`{"status":"ok"}`)); wErr != nil && f.TB != nil {
			f.TB.Errorf("write health response: %v", wErr)
		}
	})
	mux.HandleFunc("/v1/chat/completions", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Connection", "close")
		w.WriteHeader(http.StatusOK)
		body := fmt.Sprintf(`{"id":"solo-resp","model":"%v"}`, modelID)
		if _, wErr := w.Write([]byte(body)); wErr != nil && f.TB != nil {
			f.TB.Errorf("write chat response: %v", wErr)
		}
	})
	return mux
}

func (f *FakeSoloSupervisor) serveProc(srv *http.Server, ln net.Listener) {
	if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) && !errors.Is(err, net.ErrClosed) && f.TB != nil {
		f.TB.Logf("serve fake solo http: %v", err)
	}
}

func (f *FakeSoloSupervisor) SnapshotLast() (worker.SoloEngineSpec, *FakeHTTPServerSoloProc) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.lastSpec, f.lastProc
}

type ListenerRPCProc struct {
	tb      testing.TB
	ln      net.Listener
	done    chan struct{}
	Stopped atomic.Int32
	once    sync.Once
}

func (p *ListenerRPCProc) Stop() {
	p.once.Do(func() {
		p.Stopped.Store(1)
		if err := p.ln.Close(); err != nil && !errors.Is(err, net.ErrClosed) && p.tb != nil {
			p.tb.Logf("close rpc listener: %v", err)
		}
		close(p.done)
	})
}

func (p *ListenerRPCProc) Done() <-chan struct{} { return p.done }

type PortBoundRPCSupervisor struct {
	TB      testing.TB
	Handler func(connIndex int, c net.Conn)
	procs   []*ListenerRPCProc
	mu      sync.Mutex
}

func (s *PortBoundRPCSupervisor) SpawnRPC(_ context.Context, _, _ string, _ []protocol.GpuInfo, port int) (worker.RunningRPCProcess, error) {
	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		return nil, err
	}
	proc := &ListenerRPCProc{tb: s.TB, ln: ln, done: make(chan struct{})}
	s.mu.Lock()
	s.procs = append(s.procs, proc)
	s.mu.Unlock()
	go s.acceptLoop(ln)
	return proc, nil
}

func (s *PortBoundRPCSupervisor) acceptLoop(ln net.Listener) {
	var idx atomic.Int32
	for {
		c, acceptErr := ln.Accept()
		if acceptErr != nil {
			return
		}
		connNum := int(idx.Add(1))
		go s.Handler(connNum, c)
	}
}

func (s *PortBoundRPCSupervisor) LatestProc() *ListenerRPCProc {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.procs) == 0 {
		return nil
	}
	return s.procs[len(s.procs)-1]
}

func OfflineWorkerDeps(dir, cfgPath string) worker.Dependencies {
	deps := BaseWorkerDeps(dir, cfgPath)
	deps.GatewayClient = nil
	deps.Portal = nil
	return deps
}

func StartConnectedTestEngine(tb testing.TB) (*worker.Engine, string, *FakeRPCSupervisor, *FakeIdleDetector, *FakeTunnelDialer, *FakeTunnelSocket) {
	tb.Helper()
	dir := tb.TempDir()
	WriteFakeRuntimeDir(tb, dir)
	rpcSup := &FakeRPCSupervisor{}
	idleDet := &FakeIdleDetector{}
	idleDet.Sec.Store(300)
	dialer := NewFakeTunnelDialer()

	deps := OfflineWorkerDeps(dir, filepath.Join(dir, "config.json"))
	deps.Boot = worker.BootConfig{
		GatewayURL:       "http://127.0.0.1:8000",
		Token:            "wk_test_token",
		WorkerName:       "TestNode",
		Devices:          []string{"Vulkan0"},
		DataDir:          dir,
		ReconnectDelay:   15 * time.Millisecond,
		IdlePollInterval: 15 * time.Millisecond,
	}
	deps.Idle = idleDet
	deps.RPC = rpcSup
	deps.Tunnel = dialer

	eng := worker.NewEngine(deps)
	if err := eng.Start(worker.StartParams{}); err != nil {
		tb.Fatalf("Start failed: %v", err)
	}
	tb.Cleanup(func() { eng.Stop("cleanup") })

	sock := AwaitValue(tb, dialer.Dialed, 2*time.Second, "TunnelDialer.Dial")
	WaitUntil(tb, 2*time.Second, "worker hello", func() bool {
		msgs := sock.SentMessages()
		return len(msgs) >= 1 && msgs[0].Type == "hello"
	})
	return eng, dir, rpcSup, idleDet, dialer, sock
}
