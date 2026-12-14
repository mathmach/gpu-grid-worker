package worker_test

import (
	"bytes"
	"errors"
	"net"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mathmach/gpu-grid-worker/pkg/application/worker"
	"github.com/mathmach/gpu-grid-worker/pkg/protocol"
	"github.com/mathmach/gpu-grid-worker/tests/integration/testkit"
)

func TestPerStreamRouterEliminatesHeadOfLineBlocking(t *testing.T) {
	dir := t.TempDir()
	testkit.WriteFakeRuntimeDir(t, dir)
	dialer := testkit.NewDuplexTunnelDialer()

	blockCh := make(chan struct{})
	var closeBlockOnce sync.Once
	unblockConn1 := func() {
		closeBlockOnce.Do(func() { close(blockCh) })
	}
	conn1Accepted := make(chan struct{})

	rpcSup := &testkit.PortBoundRPCSupervisor{
		TB: t,
		Handler: func(connIndex int, c net.Conn) {
			defer closeRPCConnQuietly(t, c)
			if connIndex == 1 {
				close(conn1Accepted)
				<-blockCh
				return
			}
			echoPong(t, c)
		},
	}

	holDeps := testkit.OfflineWorkerDeps(dir, filepath.Join(dir, "config.json"))
	holDeps.Boot = worker.BootConfig{
		GatewayURL:     "http://127.0.0.1:8000",
		Token:          "wk_hol_test",
		WorkerName:     "HoLNode",
		Devices:        []string{"Vulkan0"},
		DataDir:        dir,
		ReconnectDelay: 20 * time.Millisecond,
	}
	holDeps.Idle = &testkit.FakeIdleDetector{}
	holDeps.RPC = rpcSup
	holDeps.Tunnel = dialer
	eng := worker.NewEngine(holDeps)
	if err := eng.Start(worker.StartParams{}); err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	t.Cleanup(func() {
		unblockConn1()
		eng.Stop("cleanup")
	})

	sock := testkit.AwaitValue(t, dialer.Dialed, 2*time.Second, "HoL tunnel dial")
	waitUntil(t, func() bool { return len(sock.SentMessages()) >= 1 })

	sock.PushControl(t, protocol.ControlMsg{Type: "tunnel_open", StreamID: 1, TunnelTarget: protocol.TunnelTargetRPC})
	testkit.AwaitSignal(t, conn1Accepted, 2*time.Second, "conn1 accepted")
	sock.PushControl(t, protocol.ControlMsg{Type: "tunnel_open", StreamID: 2, TunnelTarget: protocol.TunnelTargetRPC})

	stalledPayload := bytes.Repeat([]byte("X"), 64*1024)
	for range 40 {
		sock.PushStream(1, stalledPayload)
	}
	sock.PushStream(2, []byte("fast"))
	sock.PushControl(t, protocol.ControlMsg{
		Type:   "state",
		PoolID: "pool-fast",
		Worker: &protocol.WorkerView{Status: "READY", PoolID: "pool-fast"},
	})

	waitUntil(t, func() bool {
		return strings.Contains(sock.ReceivedStreamData(2), "pong:fast") && eng.Snapshot().PoolID == "pool-fast"
	})
}

func closeRPCConnQuietly(t *testing.T, c net.Conn) {
	if err := c.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
		t.Logf("close rpc conn: %v", err)
	}
}

func echoPong(t *testing.T, c net.Conn) {
	buf := make([]byte, 64)
	n, err := c.Read(buf)
	if err == nil && n > 0 {
		if _, wErr := c.Write([]byte("pong:" + string(buf[:n]))); wErr != nil {
			t.Errorf("write rpc pong: %v", wErr)
		}
	}
}

func TestMonotonicStateSeqPreventsStaleStateBalanceRegression(t *testing.T) {
	eng, _, _, _, _, sock := testkit.StartConnectedTestEngine(t)

	sock.PushControl(t, protocol.ControlMsg{
		Type:     "job_credit",
		StateSeq: 10,
		Blocks:   4,
		Tokens:   100,
		Earned:   0.50,
		Balance:  2.50,
	})
	sock.PushControl(t, protocol.ControlMsg{
		Type:     "state",
		StateSeq: 9,
		Worker:   &protocol.WorkerView{Status: "READY", Balance: 1.00},
	})
	waitUntil(t, func() bool {
		snap := eng.Snapshot()
		return snap.Status == "READY" && snap.Balance == 2.50
	})

	sock.PushControl(t, protocol.ControlMsg{
		Type:     "state",
		StateSeq: 11,
		Worker:   &protocol.WorkerView{Status: "READY", Balance: 0.75},
	})
	waitUntil(t, func() bool {
		return eng.Snapshot().Balance == 0.75
	})
}

func TestGracefulPauseDrainingAndUnavailableIdleBackendStatus(t *testing.T) {
	dir := t.TempDir()
	testkit.WriteFakeRuntimeDir(t, dir)
	dialer := testkit.NewDuplexTunnelDialer()
	idleDet := &testkit.FakeIdleDetector{}
	idleDet.Sec.Store(300)

	heldConn := make(chan struct{})
	var closeHoldOnce sync.Once
	unblockHeldConn := func() {
		closeHoldOnce.Do(func() { close(heldConn) })
	}
	connOpened := make(chan struct{}, 1)
	rpcSup := &testkit.PortBoundRPCSupervisor{
		TB: t,
		Handler: func(_ int, c net.Conn) {
			defer closeRPCConnQuietly(t, c)
			select {
			case connOpened <- struct{}{}:
			default:
			}
			<-heldConn
		},
	}

	eng := startDrainTestEngine(t, dir, idleDet, rpcSup, dialer, unblockHeldConn)
	sock := testkit.AwaitValue(t, dialer.Dialed, 2*time.Second, "drain tunnel dial")
	waitUntil(t, func() bool { return len(sock.SentMessages()) >= 1 })

	sock.PushControl(t, protocol.ControlMsg{Type: "tunnel_open", StreamID: 42, TunnelTarget: protocol.TunnelTargetRPC})
	testkit.AwaitSignal(t, connOpened, 2*time.Second, "active RPC connection")

	proc := rpcSup.LatestProc()
	pauseTrue := true
	eng.UpdateSchedule("always", 120, &pauseTrue)
	assertPauseDrainingState(t, eng, proc, sock)

	unblockHeldConn()
	waitUntil(t, func() bool {
		return proc.Stopped.Load() == 1 && eng.Snapshot().Status == "PAUSED"
	})

	idleDet.Sec.Store(-1)
	pauseFalse := false
	eng.UpdateSchedule("idle", 60, &pauseFalse)
	snap := eng.Snapshot()
	if snap.IdleStatus != worker.IdleStatusBackendUnavailable || snap.IdleSeconds != -1 {
		t.Fatalf("expected IdleStatus=%q and IdleSeconds=-1, got status=%q sec=%d", worker.IdleStatusBackendUnavailable, snap.IdleStatus, snap.IdleSeconds)
	}
}

func startDrainTestEngine(
	t *testing.T,
	dir string,
	idleDet *testkit.FakeIdleDetector,
	rpcSup *testkit.PortBoundRPCSupervisor,
	dialer *testkit.DuplexTunnelDialer,
	unblockHeldConn func(),
) *worker.Engine {
	t.Helper()
	drainDeps := testkit.OfflineWorkerDeps(dir, filepath.Join(dir, "config.json"))
	drainDeps.Boot = worker.BootConfig{
		GatewayURL:        "http://127.0.0.1:8000",
		Token:             "wk_drain_test",
		WorkerName:        "DrainNode",
		Devices:           []string{"Vulkan0"},
		DataDir:           dir,
		ReconnectDelay:    20 * time.Millisecond,
		IdlePollInterval:  20 * time.Millisecond,
		PauseDrainTimeout: 3 * time.Second,
	}
	drainDeps.Idle = idleDet
	drainDeps.RPC = rpcSup
	drainDeps.Tunnel = dialer
	eng := worker.NewEngine(drainDeps)
	if err := eng.Start(worker.StartParams{}); err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	t.Cleanup(func() {
		unblockHeldConn()
		eng.Stop("cleanup")
	})
	return eng
}

func assertPauseDrainingState(t *testing.T, eng *worker.Engine, proc *testkit.ListenerRPCProc, sock *testkit.DuplexTunnelSocket) {
	t.Helper()
	if eng.Snapshot().Status != "PAUSE_DRAINING" {
		t.Fatalf("expected status PAUSE_DRAINING while stream 42 is active, got %q", eng.Snapshot().Status)
	}
	if proc.Stopped.Load() != 0 {
		t.Fatal("expected local RPC process kept alive during PAUSE_DRAINING while stream 42 drains")
	}
	testkit.WaitUntil(t, 2*time.Second, "pause_state sent", func() bool {
		for _, m := range sock.SentMessages() {
			if m.Type == "pause_state" && m.Paused {
				return true
			}
		}
		return false
	})
}
