package worker_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mathmach/gpu-grid-worker/pkg/application/worker"
	"github.com/mathmach/gpu-grid-worker/pkg/infrastructure/cas"
	"github.com/mathmach/gpu-grid-worker/pkg/protocol"
	"github.com/mathmach/gpu-grid-worker/tests/integration/testkit"
)

type controllableCacheInventory struct {
	inner       *cas.WorkerCASAdapter
	freeDiskMiB atomic.Int64
}

func newControllableCacheInventory(freeDiskMiB int) *controllableCacheInventory {
	c := &controllableCacheInventory{
		inner: cas.NewWorkerCASAdapter(cas.NewRuntimeArchiveVerifier(), nil),
	}
	c.freeDiskMiB.Store(int64(freeDiskMiB))
	return c
}

func (c *controllableCacheInventory) EnsureModelCached(
	ctx context.Context,
	dataDir, modelID, fileName, downloadURL, expectedSHA256 string,
	onProgress func(downloaded, total int64),
) (string, string, error) {
	return c.inner.EnsureModelCached(ctx, dataDir, modelID, fileName, downloadURL, expectedSHA256, onProgress)
}

func (c *controllableCacheInventory) AvailableDiskMiB(_ string) (int, error) {
	return int(c.freeDiskMiB.Load()), nil
}

func (c *controllableCacheInventory) ListCachedDigests(dataDir string) ([]string, error) {
	return c.inner.ListCachedDigests(dataDir)
}

func newModelDownloadServer(t *testing.T, urlPath string, modelBytes []byte) (*httptest.Server, string) {
	t.Helper()
	sum := sha256.Sum256(modelBytes)
	modelSHA := hex.EncodeToString(sum[:])
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == urlPath {
			if _, err := w.Write(modelBytes); err != nil {
				t.Errorf("write model bytes: %v", err)
			}
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv, modelSHA
}

func TestWorkerEnsureMeshPeerModelEnforcesMandatoryStorageAndReportsReadyOrError(t *testing.T) {
	modelSrv, modelSHA := newModelDownloadServer(t, "/models/qwen-mesh-peer.gguf", []byte("GGUF-PEER-LED-MESH-MANDATORY-WEIGHTS-V1"))
	dir := t.TempDir()
	testkit.WriteFakeRuntimeDir(t, dir)
	cacheInv := newControllableCacheInventory(512)
	dialer := testkit.NewDuplexTunnelDialer()

	deps := testkit.BaseWorkerDeps(dir, filepath.Join(dir, "config.json"))
	deps.Boot = worker.BootConfig{
		GatewayURL:     modelSrv.URL,
		Token:          "wk_mesh_peer_1",
		WorkerName:     "MeshPeerNode",
		Devices:        []string{"Vulkan0"},
		DataDir:        dir,
		ReconnectDelay: 20 * time.Millisecond,
	}
	deps.ModelCache = cacheInv
	deps.CacheInventory = cacheInv
	deps.Idle = &testkit.FakeIdleDetector{}
	deps.RPC = &testkit.FakeRPCSupervisor{}
	deps.Tunnel = dialer

	eng := worker.NewEngine(deps)
	if err := eng.Start(worker.StartParams{}); err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	t.Cleanup(func() { eng.Stop("test_cleanup") })

	sock := testkit.AwaitValue(t, dialer.Dialed, 2*time.Second, "mesh peer tunnel dial")
	waitUntil(t, func() bool {
		msgs := sock.SentMessages()
		return len(msgs) >= 1 && msgs[0].Type == "hello" && msgs[0].DiskFreeProbed && msgs[0].DiskFreeMiB == 512
	})

	assertMeshLowDiskRejected(t, sock, modelSrv.URL, modelSHA)
	cacheInv.freeDiskMiB.Store(16384)
	assertMeshSufficientDiskReady(t, sock, modelSrv.URL, modelSHA)
}

func assertMeshLowDiskRejected(t *testing.T, sock *testkit.DuplexTunnelSocket, baseURL, modelSHA string) {
	t.Helper()
	sock.PushControl(t, protocol.ControlMsg{
		Type:             protocol.ControlEnsureMeshModel,
		PoolID:           "pool-mesh-lowdisk",
		ModelID:          "qwen-mesh-peer",
		ModelSHA256:      modelSHA,
		ModelDownloadURL: baseURL + "/models/qwen-mesh-peer.gguf",
		ModelFileName:    "qwen-mesh-peer.gguf",
		BundleComponents: []protocol.BundleComponentWire{{
			Role:        "primary",
			FileName:    "qwen-mesh-peer.gguf",
			SHA256:      modelSHA,
			DownloadURL: baseURL + "/models/qwen-mesh-peer.gguf",
			SizeBytes:   int64(2048) << 20,
		}},
	})
	waitUntil(t, func() bool {
		for _, m := range sock.SentMessages() {
			if m.Type == protocol.ControlMeshPeerError && m.PoolID == "pool-mesh-lowdisk" && strings.Contains(m.Reason, "insufficient free disk space") {
				return true
			}
		}
		return false
	})
}

func assertMeshSufficientDiskReady(t *testing.T, sock *testkit.DuplexTunnelSocket, baseURL, modelSHA string) {
	t.Helper()
	sock.PushControl(t, protocol.ControlMsg{
		Type:             protocol.ControlEnsureMeshModel,
		PoolID:           "pool-mesh-ok",
		ModelID:          "qwen-mesh-peer",
		ModelSHA256:      modelSHA,
		ModelDownloadURL: baseURL + "/models/qwen-mesh-peer.gguf",
		ModelFileName:    "qwen-mesh-peer.gguf",
	})
	waitUntil(t, func() bool {
		for _, m := range sock.SentMessages() {
			if m.Type == protocol.ControlMeshPeerReady && m.PoolID == "pool-mesh-ok" && m.ModelSHA256 == modelSHA && len(m.CachedModelSHA256s) == 1 && m.CachedModelSHA256s[0] == modelSHA {
				return true
			}
		}
		return false
	})
}

func TestWorkerLeaderMeshRelayListenersMultiplexBidirectionalRPCFramesAndCleanUp(t *testing.T) {
	modelSrv, modelSHA := newModelDownloadServer(t, "/models/qwen-leader.gguf", []byte("GGUF-LEADER-MESH-WEIGHTS-V1"))
	dir := t.TempDir()
	testkit.WriteFakeRuntimeDir(t, dir)
	dialer := testkit.NewDuplexTunnelDialer()
	soloSup := &testkit.FakeSoloSupervisor{TB: t, Backends: []string{"llama_local"}}

	deps := testkit.BaseWorkerDeps(dir, filepath.Join(dir, "config.json"))
	deps.Boot = worker.BootConfig{
		GatewayURL:     modelSrv.URL,
		Token:          "wk_mesh_leader",
		WorkerName:     "MeshLeaderNode",
		Devices:        []string{"Vulkan0"},
		DataDir:        dir,
		ReconnectDelay: 20 * time.Millisecond,
	}
	deps.Idle = &testkit.FakeIdleDetector{}
	deps.RPC = &testkit.FakeRPCSupervisor{}
	deps.Solo = soloSup
	deps.Tunnel = dialer

	eng := worker.NewEngine(deps)
	if err := eng.Start(worker.StartParams{}); err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	t.Cleanup(func() { eng.Stop("test_cleanup") })

	sock := testkit.AwaitValue(t, dialer.Dialed, 2*time.Second, "mesh leader tunnel dial")
	waitUntil(t, func() bool {
		msgs := sock.SentMessages()
		return len(msgs) >= 1 && msgs[0].Type == "hello"
	})

	spec, soloProc := configureAndAwaitMeshLeader(t, eng, sock, soloSup, modelSHA)
	relayAddr := spec.RPCEndpoints[1]
	assertMeshRelayRoundTrip(t, sock, relayAddr)
	assertMeshLeaderStopCleanup(t, eng, sock, soloProc, relayAddr)
}

func configureAndAwaitMeshLeader(
	t *testing.T,
	eng *worker.Engine,
	sock *testkit.DuplexTunnelSocket,
	soloSup *testkit.FakeSoloSupervisor,
	modelSHA string,
) (worker.SoloEngineSpec, *testkit.FakeHTTPServerSoloProc) {
	t.Helper()
	sock.PushControl(t, protocol.ControlMsg{
		Type:             "configure_solo_engine",
		ExecutionMode:    protocol.ExecutionModeMesh,
		PoolID:           "pool-leader-mesh-1",
		ModelID:          "qwen-leader",
		ModelSHA256:      modelSHA,
		ModelDownloadURL: "/models/qwen-leader.gguf",
		ModelFileName:    "qwen-leader.gguf",
		TargetBackend:    "llama_local",
		ContextLength:    4096,
		ParallelSlots:    2,
		VramTotalMiB:     12288,
		MeshPeers:        []protocol.MeshPeerWire{{WorkerID: "w-peer-remote-1", GPUCount: 2}},
		TensorWeights:    []int{4096, 8192},
	})
	waitUntil(t, func() bool {
		for _, m := range sock.SentMessages() {
			if m.Type == "solo_engine_ready" && m.PoolID == "pool-leader-mesh-1" && m.ExecutionMode == protocol.ExecutionModeMesh {
				return true
			}
		}
		return false
	})
	if eng.Snapshot().ExecutionMode != protocol.ExecutionModeMesh {
		t.Fatalf("expected Snapshot ExecutionMode=MESH, got %q", eng.Snapshot().ExecutionMode)
	}
	spec, soloProc := soloSup.SnapshotLast()
	if len(spec.RPCEndpoints) != 2 || spec.TotalGPUs != 3 || len(spec.TensorWeights) != 2 {
		t.Fatalf("unexpected Leader MESH SoloEngineSpec: %+v", spec)
	}
	return spec, soloProc
}

func assertMeshRelayRoundTrip(t *testing.T, sock *testkit.DuplexTunnelSocket, relayAddr string) {
	t.Helper()
	conn, err := net.DialTimeout("tcp", relayAddr, time.Second)
	if err != nil {
		t.Fatalf("dial peer relay listener %s: %v", relayAddr, err)
	}
	var closeRelayOnce sync.Once
	t.Cleanup(func() {
		closeRelayOnce.Do(func() {
			if closeErr := conn.Close(); closeErr != nil && !errors.Is(closeErr, net.ErrClosed) {
				t.Logf("close relay conn: %v", closeErr)
			}
		})
	})

	relaySID := awaitMeshRelayOpenSID(t, sock)
	if _, err := conn.Write([]byte("rpc-tensor-ping")); err != nil {
		t.Fatalf("write to peer relay conn: %v", err)
	}
	waitUntil(t, func() bool { return sock.ReceivedStreamData(relaySID) == "rpc-tensor-ping" })

	sock.PushStream(relaySID, []byte("rpc-tensor-pong"))
	reply := make([]byte, 32)
	if err := conn.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatalf("set read deadline: %v", err)
	}
	n, err := conn.Read(reply)
	if err != nil || string(reply[:n]) != "rpc-tensor-pong" {
		t.Fatalf("expected rpc-tensor-pong from peer relay, got %q err=%v", string(reply[:n]), err)
	}
}

func awaitMeshRelayOpenSID(t *testing.T, sock *testkit.DuplexTunnelSocket) uint32 {
	t.Helper()
	var relaySID uint32
	waitUntil(t, func() bool {
		for _, m := range sock.SentMessages() {
			if m.Type == protocol.ControlMeshRelayOpen && m.PoolID == "pool-leader-mesh-1" && m.PeerWorkerID == "w-peer-remote-1" {
				relaySID = m.StreamID
				return true
			}
		}
		return false
	})
	if relaySID&protocol.WorkerInitiatedStreamMask == 0 {
		t.Fatalf("expected worker-initiated StreamID bitmask on %#x", relaySID)
	}
	return relaySID
}

func assertMeshLeaderStopCleanup(
	t *testing.T,
	eng *worker.Engine,
	sock *testkit.DuplexTunnelSocket,
	soloProc *testkit.FakeHTTPServerSoloProc,
	relayAddr string,
) {
	t.Helper()
	sock.PushControl(t, protocol.ControlMsg{Type: "stop_solo_engine", PoolID: "pool-leader-mesh-1"})
	waitUntil(t, func() bool {
		return soloProc != nil && soloProc.Stopped.Load() == 1 && eng.Snapshot().ExecutionMode == ""
	})
	if postConn, dErr := net.DialTimeout("tcp", relayAddr, 150*time.Millisecond); dErr == nil {
		if closeErr := postConn.Close(); closeErr != nil && !errors.Is(closeErr, net.ErrClosed) {
			t.Logf("close unexpected postConn: %v", closeErr)
		}
		t.Fatalf("expected peer relay listener %s to close on stop_solo_engine", relayAddr)
	}
}
