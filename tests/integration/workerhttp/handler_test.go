package workerhttp_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mathmach/gpu-grid-worker/pkg/application/worker"
	"github.com/mathmach/gpu-grid-worker/pkg/domain/nodecore"
	"github.com/mathmach/gpu-grid-worker/pkg/infrastructure/cas"
	"github.com/mathmach/gpu-grid-worker/pkg/infrastructure/tunnel"
	"github.com/mathmach/gpu-grid-worker/pkg/infrastructure/workerconfig"
	"github.com/mathmach/gpu-grid-worker/pkg/presentation/workerhttp"
	"github.com/mathmach/gpu-grid-worker/pkg/protocol"
	"github.com/mathmach/gpu-grid-worker/tests/integration/testkit"
)

type stubHTTPWorkerHardware struct{}

func (stubHTTPWorkerHardware) MachineFingerprint() string {
	return "m-aaaa111122223333444455556666777788889999aaaabbbbccccddddeeeeffff"
}

func (stubHTTPWorkerHardware) ProbeGPUs(ctx context.Context, rtDir string) ([]protocol.GpuInfo, error) {
	return []protocol.GpuInfo{{DeviceID: "Vulkan0", Name: "RTX 4090", VramTotalMiB: 24576, VramFreeMiB: 24000}}, nil
}

func (stubHTTPWorkerHardware) IsDedicatedGPU(name string) bool { return true }

func closeWorkerHTTPBody(t *testing.T, resp *http.Response) {
	t.Helper()
	if err := resp.Body.Close(); err != nil {
		t.Fatalf("close response body: %v", err)
	}
}

func newWorkerHTTPTestServer(t *testing.T) (*httptest.Server, *http.Client, *worker.Engine, chan struct{}) {
	t.Helper()
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	silence := slog.New(slog.NewTextHandler(io.Discard, nil))
	casAdapter := cas.NewWorkerCASAdapter(cas.NewRuntimeArchiveVerifier(), nil)
	gwCli := cas.NewGatewayClient()
	loopback := tunnel.NewLoopbackTransport()
	eng := worker.NewEngine(worker.Dependencies{
		Boot: worker.BootConfig{
			DataDir: dir,
		},
		Hardware:       stubHTTPWorkerHardware{},
		Archive:        casAdapter,
		ModelCache:     casAdapter,
		CacheInventory: casAdapter,
		ConfigStore:    workerconfig.NewWorkerConfigStore(dir, cfgPath),
		GatewayClient:  gwCli,
		Portal:         gwCli,
		RuntimeFS:      cas.NewRuntimeFS(),
		Loopback:       loopback,
		LoopbackRelay:  loopback,
		Logger:         silence,
	})
	t.Cleanup(eng.Shutdown)
	focusCh := make(chan struct{}, 2)
	srv := httptest.NewServer(workerhttp.NewHandler(eng, focusCh, silence))
	t.Cleanup(srv.Close)
	cli := testkit.NewTestHTTPClient(srv, 5*time.Second)
	return srv, cli, eng, focusCh
}

func doLocalIPCJSON(t *testing.T, cli *http.Client, method, targetURL, rawJSON string) *http.Response {
	t.Helper()
	return testkit.DoJSONRequest(t, cli, method, targetURL, rawJSON, map[string]string{
		workerhttp.LocalIPCAuthHeader: "1",
	})
}

func httpGetWithClient(t *testing.T, cli *http.Client, targetURL string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, targetURL, nil)
	if err != nil {
		t.Fatalf("build GET %s: %v", targetURL, err)
	}
	resp, err := cli.Do(req)
	if err != nil {
		t.Fatalf("GET %s: %v", targetURL, err)
	}
	return resp
}

func TestWorkerHTTPSingletonPingFocusAndNoRootUI(t *testing.T) {
	srv, cli, eng, focusCh := newWorkerHTTPTestServer(t)

	addr := strings.TrimPrefix(srv.URL, "http://")
	running, pid := workerhttp.CheckAlreadyRunning(addr)
	if !running || pid <= 0 {
		t.Fatalf("expected CheckAlreadyRunning=true, got running=%v pid=%d", running, pid)
	}

	select {
	case <-focusCh:
	default:
		t.Fatal("expected focus signal emitted by CheckAlreadyRunning")
	}

	respPing := httpGetWithClient(t, cli, srv.URL+"/api/ping")
	var pingPayload map[string]any
	decodeErr := json.NewDecoder(respPing.Body).Decode(&pingPayload)
	closeWorkerHTTPBody(t, respPing)
	if decodeErr != nil {
		t.Fatalf("decode /api/ping: %v", decodeErr)
	}
	if pingPayload["machineId"] != eng.MachineID() || pingPayload["status"] != "running" {
		t.Fatalf("unexpected /api/ping payload: %+v", pingPayload)
	}

	respRoot := httpGetWithClient(t, cli, srv.URL+"/")
	closeWorkerHTTPBody(t, respRoot)
	if respRoot.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 Not Found on root, got %d", respRoot.StatusCode)
	}
}

func TestWorkerHTTPStatusAndConfigLiveMutations(t *testing.T) {
	srv, cli, eng, focusCh := newWorkerHTTPTestServer(t)
	if eng == nil || focusCh == nil {
		t.Fatal("expected initialized engine and focusCh")
	}
	assertInitialWorkerHTTPStatus(t, cli, srv.URL)
	secretTok := "wk_test_loopback_tok"
	applyValidWorkerHTTPConfig(t, cli, srv.URL, secretTok)
	assertWorkerHTTPStatusRedactsToken(t, cli, srv.URL, secretTok)
	assertWorkerHTTPRejectsInvalidPatches(t, cli, srv.URL)
}

func assertInitialWorkerHTTPStatus(t *testing.T, cli *http.Client, baseURL string) {
	t.Helper()
	respStatus := httpGetWithClient(t, cli, baseURL+"/api/status")
	var initStatus map[string]any
	decodeErr := json.NewDecoder(respStatus.Body).Decode(&initStatus)
	closeWorkerHTTPBody(t, respStatus)
	if decodeErr != nil || respStatus.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/status failed: status=%d err=%v", respStatus.StatusCode, decodeErr)
	}
	for _, requiredKey := range []string{"enabledBackends", "soloEngineStatus", "soloModelId", "pauseDraining", "status", "sessionState"} {
		if _, exists := initStatus[requiredKey]; !exists {
			t.Fatalf("expected key %q in /api/status payload, got %+v", requiredKey, initStatus)
		}
	}
	for _, removedKey := range []string{"askPer1M", "autoPrice", "creditFloor"} {
		if _, exists := initStatus[removedKey]; exists {
			t.Fatalf("expected legacy key %q absent from /api/status payload, got %+v", removedKey, initStatus)
		}
	}
}

func applyValidWorkerHTTPConfig(t *testing.T, cli *http.Client, baseURL, secretTok string) {
	t.Helper()
	patchPayload := map[string]any{
		"gatewayUrl":       "https://grid.example.com",
		"workerToken":      secretTok,
		"workerName":       "RIG-01",
		"selectedIds":      []string{"Vulkan0"},
		"scheduleMode":     "idle",
		"idleThresholdSec": 90,
		"manualPaused":     true,
		"enabledBackends":  []string{"LLAMA_LOCAL", "LLAMA_RPC"},
		"language":         "pt-BR",
		"uiMode":           "advanced",
	}
	patchBytes, err := json.Marshal(patchPayload)
	if err != nil {
		t.Fatalf("marshal patch: %v", err)
	}
	putResp := doLocalIPCJSON(t, cli, http.MethodPut, baseURL+"/api/config", string(patchBytes))
	var updatedCfg workerhttp.ConfigResponse
	putDecodeErr := json.NewDecoder(putResp.Body).Decode(&updatedCfg)
	closeWorkerHTTPBody(t, putResp)
	if putDecodeErr != nil || putResp.StatusCode != http.StatusOK {
		t.Fatalf("PUT /api/config failed: status=%d err=%v", putResp.StatusCode, putDecodeErr)
	}
	if !updatedCfg.HasWorkerToken || updatedCfg.WorkerName != "RIG-01" || !updatedCfg.ManualPaused || updatedCfg.Language != "pt-BR" || updatedCfg.UIMode != "advanced" {
		t.Fatalf("unexpected updated config: %+v", updatedCfg)
	}
	if len(updatedCfg.EnabledBackends) != 2 || len(updatedCfg.SelectedIDs) != 1 {
		t.Fatalf("expected 2 enabledBackends and 1 selectedId, got %+v", updatedCfg)
	}

	clearGPUsResp := doLocalIPCJSON(t, cli, http.MethodPatch, baseURL+"/api/config", `{"selectedIds":[]}`)
	var clearedCfg workerhttp.ConfigResponse
	clearDecodeErr := json.NewDecoder(clearGPUsResp.Body).Decode(&clearedCfg)
	closeWorkerHTTPBody(t, clearGPUsResp)
	if clearDecodeErr != nil || len(clearedCfg.SelectedIDs) != 0 {
		t.Fatalf("expected empty selectedIds after explicit patch, got %v err=%v", clearedCfg.SelectedIDs, clearDecodeErr)
	}
}

func assertWorkerHTTPStatusRedactsToken(t *testing.T, cli *http.Client, baseURL, secretTok string) {
	t.Helper()
	postStatus := httpGetWithClient(t, cli, baseURL+"/api/status")
	rawStatusBytes, readErr := io.ReadAll(postStatus.Body)
	closeWorkerHTTPBody(t, postStatus)
	if readErr != nil {
		t.Fatalf("read /api/status body: %v", readErr)
	}
	if bytes.Contains(rawStatusBytes, []byte(secretTok)) || bytes.Contains(rawStatusBytes, []byte(`"workerToken"`)) {
		t.Fatalf("/api/status leaked workerToken: %s", string(rawStatusBytes))
	}
}

func assertWorkerHTTPRejectsInvalidPatches(t *testing.T, cli *http.Client, baseURL string) {
	t.Helper()
	for _, invalidPatch := range []string{
		`{"enabledBackends":["UNKNOWN_ENGINE"]}`,
		`{"uiMode":"expert"}`,
		`{"language":"fr"}`,
		`{"language":""}`,
		`{"askPer1M":0.42}`,
		`{"autoPrice":true}`,
		`{"creditFloor":0.25}`,
		`{"idleThresholdSec":5}`,
		`{"idleThresholdSec":7200}`,
	} {
		invalidResp := doLocalIPCJSON(t, cli, http.MethodPatch, baseURL+"/api/config", invalidPatch)
		closeWorkerHTTPBody(t, invalidResp)
		if invalidResp.StatusCode != http.StatusBadRequest {
			t.Fatalf("expected 400 for invalid config patch %s, got %d", invalidPatch, invalidResp.StatusCode)
		}
	}
}

func TestWorkerHTTPLoopbackSecurityRejectsDNSRebindingAndBrowserCSRF(t *testing.T) {
	srv, cli, eng, focusCh := newWorkerHTTPTestServer(t)
	if focusCh == nil {
		t.Fatal("expected focusCh")
	}

	assertRejectedHTTPRequest(t, cli, http.MethodGet, srv.URL+"/api/status", "", map[string]string{}, "evil-rebind.attacker.tld:17771", http.StatusForbidden)
	assertRejectedHTTPRequest(t, cli, http.MethodPost, srv.URL+"/api/config", `{"gatewayUrl":"https://attacker.tld"}`, map[string]string{
		"Origin":                      "https://evil.example",
		"Content-Type":                "application/json",
		workerhttp.LocalIPCAuthHeader: "1",
	}, "", http.StatusForbidden)
	assertRejectedHTTPRequest(t, cli, http.MethodPost, srv.URL+"/api/config", `{"gatewayUrl":"https://attacker.tld"}`, map[string]string{
		"Sec-Fetch-Site": "cross-site",
		"Content-Type":   "application/json",
	}, "", http.StatusForbidden)
	assertRejectedHTTPRequest(t, cli, http.MethodPost, srv.URL+"/api/config", `{"gatewayUrl":"https://attacker.tld"}`, map[string]string{
		"Content-Type": "application/json",
	}, "", http.StatusForbidden)
	assertRejectedHTTPRequest(t, cli, http.MethodPost, srv.URL+"/api/config", `{"gatewayUrl":"https://attacker.tld"}`, map[string]string{
		workerhttp.LocalIPCAuthHeader: "1",
		"Content-Type":                "text/plain",
	}, "", http.StatusUnsupportedMediaType)

	if gotGW := eng.Snapshot().GatewayURL; gotGW != "http://127.0.0.1:8000" {
		t.Fatalf("gatewayUrl was mutated despite rejected requests: %s", gotGW)
	}
}

func assertRejectedHTTPRequest(
	t *testing.T,
	cli *http.Client,
	method, targetURL, body string,
	headers map[string]string,
	hostOverride string,
	wantStatus int,
) {
	t.Helper()
	var r io.Reader
	if body != "" {
		r = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, targetURL, r)
	if err != nil {
		t.Fatalf("build %s %s: %v", method, targetURL, err)
	}
	if hostOverride != "" {
		req.Host = hostOverride
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := cli.Do(req)
	if err != nil {
		t.Fatalf("do %s %s: %v", method, targetURL, err)
	}
	closeWorkerHTTPBody(t, resp)
	if resp.StatusCode != wantStatus {
		t.Fatalf("expected status %d on %s %s, got %d", wantStatus, method, targetURL, resp.StatusCode)
	}
}

func TestWorkerHTTPBrowserAuthCallbackPKCEAndFocusPulse(t *testing.T) {
	var expectedChallenge string
	stubGW := newStubPKCEGatewayServer(t, &expectedChallenge)
	srv, cli, eng, focusCh := newWorkerHTTPTestServer(t)

	authURL, err := eng.StartBrowserLogin(stubGW.URL)
	if err != nil {
		t.Fatalf("StartBrowserLogin: %v", err)
	}
	parsed, err := url.Parse(authURL)
	if err != nil {
		t.Fatalf("parse authURL: %v", err)
	}
	state := parsed.Query().Get("state")
	expectedChallenge = parsed.Query().Get("code_challenge")

	assertRejectedHTTPRequest(t, cli, http.MethodGet, srv.URL+"/auth/callback?code=wac_loopback_test_code&state="+state, "", nil, "evil.attacker.tld:17771", http.StatusForbidden)
	assertWrongCallbackStateHTML(t, cli, srv.URL)
	setWorkerLanguagePTBR(t, cli, srv.URL)
	assertSuccessfulCallbackHTML(t, cli, srv.URL, state)

	select {
	case <-focusCh:
	default:
		t.Fatal("expected focusCh signal after successful /auth/callback")
	}

	snap := eng.Snapshot()
	if !snap.HasWorkerToken || snap.AccountEmail != "loopback-user@example.com" || snap.GatewayURL != stubGW.URL {
		t.Fatalf("unexpected worker snapshot after /auth/callback: %+v", snap)
	}
}

func newStubPKCEGatewayServer(t *testing.T, expectedChallenge *string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
		if req.Method == http.MethodGet && req.URL.Path == "/api/models" {
			rw.Header().Set("Content-Type", "application/json")
			if _, err := rw.Write([]byte(`{"models":[]}`)); err != nil {
				t.Errorf("write models: %v", err)
			}
			return
		}
		if req.Method != http.MethodPost || req.URL.Path != "/api/auth/worker-cli/exchange" {
			http.NotFound(rw, req)
			return
		}
		serveStubPKCEExchange(t, rw, req, *expectedChallenge)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func serveStubPKCEExchange(t *testing.T, rw http.ResponseWriter, req *http.Request, expectedChallenge string) {
	var body struct {
		Code         string `json:"code"`
		CodeVerifier string `json:"codeVerifier"`
	}
	if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
		http.Error(rw, `{"error":"bad json"}`, http.StatusBadRequest)
		return
	}
	if body.Code != "wac_loopback_test_code" || !nodecore.VerifyPKCES256(body.CodeVerifier, expectedChallenge) {
		http.Error(rw, `{"error":"invalid verifier","code":"UNAUTHORIZED"}`, http.StatusUnauthorized)
		return
	}
	rw.Header().Set("Content-Type", "application/json")
	if _, err := rw.Write([]byte(`{"account":{"email":"loopback-user@example.com","workerToken":"wk_test_callback_token_888"}}`)); err != nil {
		t.Errorf("write callback exchange: %v", err)
	}
}

func assertWrongCallbackStateHTML(t *testing.T, cli *http.Client, baseURL string) {
	t.Helper()
	badStateResp := httpGetWithClient(t, cli, baseURL+"/auth/callback?code=wac_loopback_test_code&state=wrong_state_value_abcdef")
	badStateHTML, badReadErr := io.ReadAll(badStateResp.Body)
	closeWorkerHTTPBody(t, badStateResp)
	if badReadErr != nil {
		t.Fatalf("read wrong state HTML: %v", badReadErr)
	}
	if badStateResp.StatusCode != http.StatusForbidden || !strings.Contains(string(badStateHTML), `<html lang="en">`) {
		t.Fatalf("expected 403 HTML with lang=en on wrong state, got %d body=%s", badStateResp.StatusCode, string(badStateHTML))
	}
}

func setWorkerLanguagePTBR(t *testing.T, cli *http.Client, baseURL string) {
	t.Helper()
	langResp := doLocalIPCJSON(t, cli, http.MethodPatch, baseURL+"/api/config", `{"language":"pt-BR"}`)
	closeWorkerHTTPBody(t, langResp)
	if langResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 setting language=pt-BR, got %d", langResp.StatusCode)
	}
}

func assertSuccessfulCallbackHTML(t *testing.T, cli *http.Client, baseURL, state string) {
	t.Helper()
	okReq, err := http.NewRequest(http.MethodGet, baseURL+"/auth/callback?code=wac_loopback_test_code&state="+url.QueryEscape(state), nil)
	if err != nil {
		t.Fatalf("new ok callback req: %v", err)
	}
	okReq.Header.Set("Sec-Fetch-Site", "cross-site")
	okResp, err := cli.Do(okReq)
	if err != nil {
		t.Fatalf("do ok callback: %v", err)
	}
	htmlBytes, readErr := io.ReadAll(okResp.Body)
	closeWorkerHTTPBody(t, okResp)
	if readErr != nil {
		t.Fatalf("read callback HTML: %v", readErr)
	}
	if okResp.StatusCode != http.StatusOK || !strings.Contains(string(htmlBytes), "loopback-user@example.com") || !strings.Contains(string(htmlBytes), `<html lang="pt-BR">`) {
		t.Fatalf("expected 200 HTML with lang=pt-BR and linked email, got status=%d body=%s", okResp.StatusCode, string(htmlBytes))
	}
}
