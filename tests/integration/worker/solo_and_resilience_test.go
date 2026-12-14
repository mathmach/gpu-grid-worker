package worker_test

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mathmach/gpu-grid-worker/pkg/application/worker"
	"github.com/mathmach/gpu-grid-worker/pkg/protocol"
	"github.com/mathmach/gpu-grid-worker/tests/integration/testkit"
)

func TestObserverSubscribePushesLatestSnapshotWithoutBlocking(t *testing.T) {
	dir := t.TempDir()
	deps := testkit.BaseWorkerDeps(dir, filepath.Join(dir, "config.json"))
	deps.Boot.DefaultLanguage = "en"
	eng := worker.NewEngine(deps)

	subCh, unsub := eng.Subscribe()
	eng.SetLanguage("en")
	eng.UpdateSelectedGPUs([]string{"Vulkan0"})
	eng.SetLanguage("pt-BR")

	snap := testkit.AwaitValue(t, subCh, time.Second, "observer push snapshot")
	if snap.Language != "pt-BR" || len(snap.SelectedIDs) != 1 || snap.SelectedIDs[0] != "Vulkan0" {
		t.Fatalf("expected latest coalesced snapshot pushed to subscriber, got lang=%q gpus=%v", snap.Language, snap.SelectedIDs)
	}

	unsub()
	unsub()
	if _, stillOpen := <-subCh; stillOpen {
		t.Fatal("expected subscriber channel closed on unsubscribe")
	}
	eng.SetLanguage("en")
}

func TestPersistedConfigAtomicWritePermissionsAndReload(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")

	deps := testkit.BaseWorkerDeps(dir, cfgPath)
	deps.Solo = &testkit.FakeSoloSupervisor{TB: t, Backends: []string{"llama_local", "onnx_genai"}}
	eng := worker.NewEngine(deps)
	eng.UpdateSelectedGPUs([]string{"Vulkan0"})
	if err := eng.ApplySettings(worker.UpdateSettings{
		WorkerName:      "PersistedNode",
		WorkerNameSet:   true,
		UIMode:          "advanced",
		UIModeSet:       true,
		EnabledBackends: []string{"llama_local"},
		BackendsSet:     true,
	}); err != nil {
		t.Fatalf("ApplySettings failed: %v", err)
	}

	st, err := os.Stat(cfgPath)
	if err != nil {
		t.Fatalf("stat config.json: %v", err)
	}
	if runtime.GOOS != "windows" && st.Mode().Perm() != 0o600 {
		t.Fatalf("expected 0600 permissions on config.json, got %o", st.Mode().Perm())
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("readdir: %v", err)
	}
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), ".tmp") {
			t.Fatalf("unexpected leftover temp config file: %s", entry.Name())
		}
	}

	reloadDeps := testkit.BaseWorkerDeps(dir, cfgPath)
	reloadDeps.Solo = &testkit.FakeSoloSupervisor{TB: t, Backends: []string{"llama_local", "onnx_genai"}}
	reloaded := worker.NewEngine(reloadDeps)
	snap := reloaded.Snapshot()
	if len(snap.EnabledBackends) != 1 || snap.EnabledBackends[0] != "llama_local" {
		t.Fatalf("expected reloaded EnabledBackends=[llama_local], got %v", snap.EnabledBackends)
	}
	if len(snap.SupportedBackends) != 1 || snap.SupportedBackends[0] != "llama_local" {
		t.Fatalf("expected filtered SupportedBackends=[llama_local], got %v", snap.SupportedBackends)
	}
}

func TestRuntimeBootstrapperRetriesTransientFailureAndAdvertisesBackends(t *testing.T) {
	archiveBytes, archiveSHA := buildTestRuntimeArchive(t)
	archiveName := "worker-runtime-linux-amd64.tar.gz"
	if runtime.GOOS == "windows" {
		archiveName = "worker-runtime-windows-amd64.zip"
	}

	var failManifest atomic.Bool
	failManifest.Store(true)
	srv := newRuntimeManifestServer(t, archiveName, archiveSHA, archiveBytes, &failManifest)

	dir := t.TempDir()
	eng := worker.NewEngine(testkit.BaseWorkerDeps(dir, filepath.Join(dir, "config.json")))
	if _, err := eng.EnsureRuntime(context.Background(), srv.URL); err == nil {
		t.Fatal("expected transient manifest failure on first EnsureRuntime attempt")
	}

	failManifest.Store(false)
	rtDir, err := eng.EnsureRuntime(context.Background(), srv.URL)
	if err != nil || rtDir == "" {
		t.Fatalf("expected EnsureRuntime retry to succeed after transient error, dir=%q err=%v", rtDir, err)
	}

	backends := eng.Snapshot().SupportedBackends
	if len(backends) != 2 || backends[0] != "llama_rpc" || backends[1] != "llama_local" {
		t.Fatalf("expected [llama_rpc llama_local] advertised when llama-server binary exists, got %v", backends)
	}
}

func newRuntimeManifestServer(t *testing.T, archiveName, archiveSHA string, archiveBytes []byte, failManifest *atomic.Bool) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if failManifest.Load() {
			http.Error(w, "temporary outage", http.StatusServiceUnavailable)
			return
		}
		serveRuntimeArtifactRoute(t, w, r, archiveName, archiveSHA, archiveBytes)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func serveRuntimeArtifactRoute(t *testing.T, w http.ResponseWriter, r *http.Request, archiveName, archiveSHA string, archiveBytes []byte) {
	switch r.URL.Path {
	case "/api/runtime/manifest":
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(map[string]any{
			"artifacts": map[string]any{archiveName: map[string]string{"sha256": archiveSHA}},
		}); err != nil {
			t.Errorf("encode runtime manifest: %v", err)
		}
	case "/assets/" + archiveName:
		if _, err := w.Write(archiveBytes); err != nil {
			t.Errorf("write runtime archive: %v", err)
		}
	default:
		http.NotFound(w, r)
	}
}

func TestWarmCacheEnsureRuntimeProbesRemoteModularPacks(t *testing.T) {
	ext := ".tar.gz"
	osArch := "linux-amd64"
	if runtime.GOOS == "windows" {
		ext = ".zip"
		osArch = "windows-amd64"
	}
	diffArchive := "worker-runtime-diffusion-" + osArch + ext
	audioArchive := "worker-runtime-audio-" + osArch + ext
	dummySHA := strings.Repeat("a", 64)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/runtime/manifest" {
			w.Header().Set("Content-Type", "application/json")
			if err := json.NewEncoder(w).Encode(map[string]any{
				"artifacts": map[string]any{
					diffArchive:  map[string]string{"sha256": dummySHA},
					audioArchive: map[string]string{"sha256": dummySHA},
				},
			}); err != nil {
				t.Errorf("encode modular runtime manifest: %v", err)
			}
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)

	dir := t.TempDir()
	testkit.WriteFakeRuntimeDir(t, dir)
	eng := worker.NewEngine(testkit.BaseWorkerDeps(dir, filepath.Join(dir, "config.json")))

	if _, err := eng.EnsureRuntime(context.Background(), srv.URL); err != nil {
		t.Fatalf("warm-cache EnsureRuntime failed: %v", err)
	}
	got := strings.Join(eng.Snapshot().SupportedBackends, ",")
	if !strings.Contains(got, "diffusion_local") || !strings.Contains(got, "whisper_local") {
		t.Fatalf("expected warm-cache EnsureRuntime to advertise remote modular packs [diffusion_local, whisper_local], got %q", got)
	}
}

func buildTestRuntimeArchive(t *testing.T) ([]byte, string) {
	t.Helper()
	var buf bytes.Buffer
	if runtime.GOOS == "windows" {
		writeRuntimeZipArchive(t, &buf, []string{"ggml-rpc-server.exe", "llama-server.exe"})
	} else {
		writeRuntimeTarGzArchive(t, &buf, []string{"ggml-rpc-server", "llama-server"})
	}
	raw := buf.Bytes()
	sum := sha256.Sum256(raw)
	return raw, hex.EncodeToString(sum[:])
}

func writeRuntimeZipArchive(t *testing.T, buf *bytes.Buffer, names []string) {
	t.Helper()
	zw := zip.NewWriter(buf)
	for _, name := range names {
		fw, err := zw.Create(name)
		if err != nil {
			t.Fatalf("zip create %s: %v", name, err)
		}
		if _, err := fw.Write([]byte("binary-stub")); err != nil {
			t.Fatalf("zip write %s: %v", name, err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("zip close: %v", err)
	}
}

func writeRuntimeTarGzArchive(t *testing.T, buf *bytes.Buffer, names []string) {
	t.Helper()
	gzw := gzip.NewWriter(buf)
	tw := tar.NewWriter(gzw)
	for _, name := range names {
		payload := []byte("binary-stub")
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o755, Size: int64(len(payload)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatalf("tar header %s: %v", name, err)
		}
		if _, err := tw.Write(payload); err != nil {
			t.Fatalf("tar write %s: %v", name, err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("tar close: %v", err)
	}
	if err := gzw.Close(); err != nil {
		t.Fatalf("gzip close: %v", err)
	}
}

func TestSoloEngineLifecycleHttpTunnelForwardingAndStopCleanup(t *testing.T) {
	modelSrv, modelSHA := newModelDownloadServer(t, "/models/qwen-solo.gguf", []byte("solo-gguf-verified-weights"))
	dir := t.TempDir()
	testkit.WriteFakeRuntimeDir(t, dir)
	soloSup := &testkit.FakeSoloSupervisor{TB: t, Backends: []string{"llama_local"}}
	dialer := testkit.NewDuplexTunnelDialer()

	soloDeps := testkit.BaseWorkerDeps(dir, filepath.Join(dir, "config.json"))
	soloDeps.Boot = worker.BootConfig{
		GatewayURL:     modelSrv.URL,
		Token:          "wk_solo_test",
		WorkerName:     "SoloNode",
		Devices:        []string{"Vulkan0"},
		DataDir:        dir,
		ReconnectDelay: 20 * time.Millisecond,
	}
	soloDeps.Idle = &testkit.FakeIdleDetector{}
	soloDeps.RPC = &testkit.FakeRPCSupervisor{}
	soloDeps.Solo = soloSup
	soloDeps.Tunnel = dialer
	eng := worker.NewEngine(soloDeps)
	if err := eng.Start(worker.StartParams{}); err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	t.Cleanup(func() { eng.Stop("cleanup") })

	sock := testkit.AwaitValue(t, dialer.Dialed, 2*time.Second, "SOLO tunnel dial")
	waitUntil(t, func() bool {
		msgs := sock.SentMessages()
		return len(msgs) >= 1 && msgs[0].Type == "hello" && len(msgs[0].SupportedBackends) == 2
	})

	assertSoloDigestMismatchError(t, sock, modelSrv.URL)
	soloProc := configureAndAssertSoloReady(t, eng, sock, soloSup, dir, modelSHA)
	assertSoloTunnelHTTPForwarding(t, sock)
	assertSoloStopCleanup(t, sock, soloProc)
}

func assertSoloDigestMismatchError(t *testing.T, sock *testkit.DuplexTunnelSocket, baseURL string) {
	t.Helper()
	sock.PushControl(t, protocol.ControlMsg{
		Type:             "configure_solo_engine",
		PoolID:           "pool-solo-1",
		ModelID:          "qwen-solo",
		ModelSHA256:      strings.Repeat("f", 64),
		ModelDownloadURL: baseURL + "/models/qwen-solo.gguf",
		ModelFileName:    "qwen-solo.gguf",
		TargetBackend:    "llama_local",
	})
	waitUntil(t, func() bool {
		for _, m := range sock.SentMessages() {
			if m.Type == "solo_engine_error" && m.PoolID == "pool-solo-1" && m.Reason != "" {
				return true
			}
		}
		return false
	})
}

func configureAndAssertSoloReady(
	t *testing.T,
	eng *worker.Engine,
	sock *testkit.DuplexTunnelSocket,
	soloSup *testkit.FakeSoloSupervisor,
	dir, modelSHA string,
) *testkit.FakeHTTPServerSoloProc {
	t.Helper()
	sock.PushControl(t, protocol.ControlMsg{
		Type:             "configure_solo_engine",
		PoolID:           "pool-solo-2",
		ModelID:          "qwen-solo",
		ModelSHA256:      modelSHA,
		ModelDownloadURL: "/models/qwen-solo.gguf",
		ModelFileName:    "qwen-solo.gguf",
		TargetBackend:    "llama_local",
		ContextLength:    4096,
		ParallelSlots:    2,
	})
	waitUntil(t, func() bool {
		for _, m := range sock.SentMessages() {
			if m.Type == "solo_engine_ready" && m.PoolID == "pool-solo-2" && m.TargetBackend == "llama_local" {
				return true
			}
		}
		return false
	})
	if eng.Snapshot().ExecutionMode != protocol.ExecutionModeSolo {
		t.Fatalf("expected Snapshot ExecutionMode=SOLO, got %q", eng.Snapshot().ExecutionMode)
	}
	spec, soloProc := soloSup.SnapshotLast()
	wantModelPath := filepath.Join(dir, "models", modelSHA, "qwen-solo.gguf")
	if spec.ModelPath != wantModelPath {
		t.Fatalf("expected SOLO spec ModelPath=%s, got %s", wantModelPath, spec.ModelPath)
	}
	return soloProc
}

func assertSoloTunnelHTTPForwarding(t *testing.T, sock *testkit.DuplexTunnelSocket) {
	t.Helper()
	sock.PushControl(t, protocol.ControlMsg{
		Type:         "tunnel_open",
		StreamID:     77,
		TunnelTarget: protocol.TunnelTargetSoloHTTP,
	})
	httpReq := "POST /v1/chat/completions HTTP/1.1\r\nHost: 127.0.0.1\r\nContent-Length: 2\r\nConnection: close\r\n\r\n{}"
	sock.PushStream(77, []byte(httpReq))
	waitUntil(t, func() bool {
		return strings.Contains(sock.ReceivedStreamData(77), `"id":"solo-resp"`)
	})
}

func assertSoloStopCleanup(t *testing.T, sock *testkit.DuplexTunnelSocket, soloProc *testkit.FakeHTTPServerSoloProc) {
	t.Helper()
	sock.PushControl(t, protocol.ControlMsg{Type: "stop_solo_engine", PoolID: "pool-solo-2"})
	waitUntil(t, func() bool {
		return soloProc != nil && soloProc.Stopped.Load() == 1
	})
}
