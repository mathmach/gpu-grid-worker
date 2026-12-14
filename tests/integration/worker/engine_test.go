package worker_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/mathmach/gpu-grid-worker/pkg/application/worker"
	"github.com/mathmach/gpu-grid-worker/pkg/domain/derr"
	"github.com/mathmach/gpu-grid-worker/pkg/protocol"
	"github.com/mathmach/gpu-grid-worker/tests/integration/testkit"
)

func waitUntil(t *testing.T, check func() bool) {
	t.Helper()
	testkit.WaitUntil(t, 2*time.Second, "worker condition", check)
}

func TestModelPreferencesPersistAndLiveWSUpdate(t *testing.T) {
	eng, dir, _, _, _, sock := testkit.StartConnectedTestEngine(t)

	if err := eng.UpdateModelPreferences("fixed", []string{"qwen2.5-7b"}); err == nil {
		t.Fatalf("expected error when deprecated fixed mode is passed explicitly")
	}
	if err := eng.UpdateModelPreferences("multi", nil); err == nil {
		t.Fatalf("expected error when multi mode has zero selected models")
	}

	if err := eng.UpdateModelPreferences("multi", []string{"Qwen2.5-7B.gguf"}); err != nil {
		t.Fatalf("UpdateModelPreferences single-checkbox multi failed: %v", err)
	}
	if err := eng.UpdateModelPreferences("multi", []string{"Qwen2.5-7B.gguf", "llama-3.2-3b"}); err != nil {
		t.Fatalf("UpdateModelPreferences multi failed: %v", err)
	}

	msgs := sock.SentMessages()
	if len(msgs) != 3 || msgs[2].Type != "update_models" || msgs[2].ModelMode != protocol.ModelModeMulti {
		t.Fatalf("expected hello + 2 live update_models frames, got %+v", msgs)
	}
	if len(msgs[2].SelectedModels) != 2 || msgs[2].SelectedModels[0] != "qwen2.5-7b" {
		t.Fatalf("expected normalized selected models, got %+v", msgs[2].SelectedModels)
	}

	eng.Stop("stop before reload")
	reloaded := worker.NewEngine(testkit.BaseWorkerDeps(dir, filepath.Join(dir, "config.json")))
	snap := reloaded.Snapshot()
	if snap.ModelMode != protocol.ModelModeMulti || len(snap.SelectedModels) != 2 {
		t.Fatalf("expected persisted multi mode on reload, got mode=%q models=%v", snap.ModelMode, snap.SelectedModels)
	}
}

func TestInvalidPersistedFixedConfigRecordsFieldWarning(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	legacyJSON := `{"modelMode":"fixed","selectedModels":["Llama-3.1-8B"]}`
	if err := os.WriteFile(cfgPath, []byte(legacyJSON), 0o600); err != nil {
		t.Fatalf("write legacy config: %v", err)
	}

	eng := worker.NewEngine(testkit.BaseWorkerDeps(dir, cfgPath))
	snap := eng.Snapshot()
	if snap.ModelMode != protocol.ModelModeAuto || len(snap.SelectedModels) != 0 || snap.LastError == "" {
		t.Fatalf("expected unsupported fixed config to record LastError and keep auto mode, got mode=%q models=%v lastErr=%q", snap.ModelMode, snap.SelectedModels, snap.LastError)
	}
}

func TestZeroVRAMPauseKillsAndRespawnsRPCProcess(t *testing.T) {
	eng, _, rpcSup, idleDet, _, sock := testkit.StartConnectedTestEngine(t)
	initialProc := rpcSup.CurrentProc()
	if initialProc == nil || initialProc.Stopped.Load() != 0 {
		t.Fatal("expected initial ggml-rpc-server running")
	}

	pauseTrue := true
	eng.UpdateSchedule("always", 120, &pauseTrue)
	if initialProc.Stopped.Load() != 1 {
		t.Fatal("expected ggml-rpc-server process terminated immediately on manual pause (0 MiB VRAM)")
	}

	pauseFalse := false
	eng.UpdateSchedule("always", 120, &pauseFalse)
	respawned := rpcSup.CurrentProc()
	if rpcSup.SpawnCount.Load() < 2 || respawned == nil || respawned.Stopped.Load() != 0 {
		t.Fatalf("expected ggml-rpc-server respawned before unpausing, spawnCount=%d", rpcSup.SpawnCount.Load())
	}

	msgs := sock.SentMessages()
	if len(msgs) < 3 || !msgs[1].Paused || msgs[2].Paused {
		t.Fatalf("expected pause_state true then false sent to gateway, got %+v", msgs)
	}

	eng.UpdateSchedule("idle", 60, nil)
	idleDet.Sec.Store(1)
	waitUntil(t, func() bool {
		return respawned.Stopped.Load() == 1
	})
}

func TestJobCreditAndGatewayStateCountersAreOrderIndependent(t *testing.T) {
	eng, _, _, _, dialer, sock1 := testkit.StartConnectedTestEngine(t)

	sock1.PushControl(t, protocol.ControlMsg{
		Type:   "state",
		Worker: &protocol.WorkerView{Status: "ONLINE", BlocksProcessed: 12, TokensProcessed: 240, Balance: 0.15},
	})
	sock1.PushControl(t, protocol.ControlMsg{
		Type: "job_credit", Blocks: 12, Tokens: 240, Earned: 0.15, Balance: 0.15,
	})
	waitUntil(t, func() bool {
		snap := eng.Snapshot()
		return snap.BlocksProcessed == 12 && snap.TokensProcessed == 240
	})

	if err := sock1.Close(); err != nil {
		t.Fatalf("close sock1: %v", err)
	}
	sock2 := testkit.AwaitValue(t, dialer.Dialed, 2*time.Second, "reconnect dial")

	sock2.PushControl(t, protocol.ControlMsg{
		Type: "job_credit", Blocks: 8, Tokens: 160, Earned: 0.10, Balance: 0.25,
	})
	sock2.PushControl(t, protocol.ControlMsg{
		Type:   "state",
		Worker: &protocol.WorkerView{Status: "ONLINE", BlocksProcessed: 8, TokensProcessed: 160, Balance: 0.25},
	})
	waitUntil(t, func() bool {
		snap := eng.Snapshot()
		return snap.BlocksProcessed == 20 && snap.TokensProcessed == 400
	})
}

func TestEnsureRuntimeFailsClosedWithoutManifestDigest(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
		http.NotFound(rw, req)
	}))
	t.Cleanup(srv.Close)

	dir := t.TempDir()
	eng := worker.NewEngine(testkit.BaseWorkerDeps(dir, filepath.Join(dir, "config.json")))

	_, err := eng.EnsureRuntime(context.Background(), srv.URL)
	appErr, ok := derr.AsAppError(err)
	if !ok || appErr.Code != derr.CodeDigestMismatch {
		t.Fatalf("expected DIGEST_MISMATCH fail-closed error when runtime manifest is missing, got %v", err)
	}
}

func TestRefreshCatalogSyncsModels(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
		if req.URL.Path != "/api/models" {
			http.NotFound(rw, req)
			return
		}
		rw.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(rw).Encode(map[string]any{
			"models": []protocol.CatalogModelView{
				{ID: "qwen2.5-0.5b-instruct-q4_k_m", Name: "Qwen 0.5B", TargetVramMiB: 1024, Active: true},
				{ID: "llama-3.1-8b-q4_k_m", Name: "Llama 8B", TargetVramMiB: 6144, Active: false},
			},
		}); err != nil {
			t.Errorf("encode mock catalog: %v", err)
		}
	}))
	t.Cleanup(srv.Close)

	dir := t.TempDir()
	eng := worker.NewEngine(testkit.BaseWorkerDeps(dir, filepath.Join(dir, "config.json")))
	models, err := eng.RefreshCatalog(context.Background(), srv.URL)
	if err != nil {
		t.Fatalf("RefreshCatalog failed: %v", err)
	}
	if len(models) != 2 {
		t.Fatalf("expected 2 catalog models, got %d", len(models))
	}
	snap := eng.Snapshot()
	if len(snap.CatalogModels) != 2 {
		t.Fatalf("expected 2 cached models, got len=%d", len(snap.CatalogModels))
	}
}

func TestLanguageAutoDetectionAndManualPersistence(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")

	depsEN := testkit.BaseWorkerDeps(dir, cfgPath)
	depsEN.Boot.DefaultLanguage = "en"
	engAutoEN := worker.NewEngine(depsEN)
	if got := engAutoEN.Snapshot().Language; got != "en" {
		t.Fatalf("expected auto-detected en, got %q", got)
	}

	if got := engAutoEN.SetLanguage("pt-BR"); got != "pt-BR" {
		t.Fatalf("expected SetLanguage pt-BR, got %q", got)
	}

	depsReload := testkit.BaseWorkerDeps(dir, cfgPath)
	depsReload.Boot.DefaultLanguage = "en"
	engReloaded := worker.NewEngine(depsReload)
	if got := engReloaded.Snapshot().Language; got != "pt-BR" {
		t.Fatalf("expected persisted manual override pt-BR over DefaultLanguage=en, got %q", got)
	}
}

func TestZeroConfigStartHardwareRequirementAndSessionFSM(t *testing.T) {
	dir := t.TempDir()
	assertStartValidationAndHardwareGuards(t, dir)

	testkit.WriteFakeRuntimeDir(t, dir)
	rpcSup := &testkit.FakeRPCSupervisor{}
	dialer := testkit.NewFakeTunnelDialer()
	deps := testkit.OfflineWorkerDeps(dir, filepath.Join(dir, "fsm.json"))
	deps.Boot.Token = "wk_fsm"
	deps.Boot.Devices = []string{"Vulkan0"}
	deps.RPC = rpcSup
	deps.Tunnel = dialer

	eng := worker.NewEngine(deps)
	if eng.Snapshot().SessionState != "CLOSED" {
		t.Fatalf("expected initial SessionState=CLOSED, got %q", eng.Snapshot().SessionState)
	}
	if err := eng.Start(worker.StartParams{}); err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	t.Cleanup(func() { eng.Stop("cleanup") })

	sock := testkit.AwaitValue(t, dialer.Dialed, 2*time.Second, "FSM tunnel dial")
	waitUntil(t, func() bool {
		msgs := sock.SentMessages()
		return len(msgs) >= 1 && msgs[0].Type == "hello"
	})
	if eng.Snapshot().SessionState != "IDLE" {
		t.Fatalf("expected SessionState=IDLE after zero-config hello, got %q", eng.Snapshot().SessionState)
	}

	sock.PushControl(t, protocol.ControlMsg{
		Type:   "state",
		PoolID: "pool-fsm-1",
		Worker: &protocol.WorkerView{Status: "READY", PoolID: "pool-fsm-1"},
	})
	waitUntil(t, func() bool {
		return eng.Snapshot().SessionState == "IN_POOL"
	})

	eng.Stop("done")
	if eng.Snapshot().SessionState != "CLOSED" {
		t.Fatalf("expected SessionState=CLOSED after Stop, got %q", eng.Snapshot().SessionState)
	}
}

func assertStartValidationAndHardwareGuards(t *testing.T, dir string) {
	t.Helper()
	noTokenEng := worker.NewEngine(testkit.BaseWorkerDeps(dir, filepath.Join(dir, "notoken.json")))
	err := noTokenEng.Start(worker.StartParams{})
	if appErr, ok := derr.AsAppError(err); !ok || appErr.Code != derr.CodeValidation {
		t.Fatalf("expected CodeValidation on missing-token Start, got %v", err)
	}

	noHWDeps := testkit.BaseWorkerDeps(dir, filepath.Join(dir, "nohw.json"))
	noHWDeps.Hardware = nil
	noHWDeps.Boot.Token = "wk_nohw"
	noHWEng := worker.NewEngine(noHWDeps)
	hwErr := noHWEng.Start(worker.StartParams{})
	if appErr, ok := derr.AsAppError(hwErr); !ok || appErr.Code != derr.CodeNoVulkanGPU {
		t.Fatalf("expected CodeNoVulkanGPU, got %v", hwErr)
	}
}
