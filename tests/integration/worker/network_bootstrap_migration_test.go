package worker_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mathmach/gpu-grid-worker/pkg/application/worker"
	"github.com/mathmach/gpu-grid-worker/pkg/domain/nodecore"
	"github.com/mathmach/gpu-grid-worker/pkg/infrastructure/cas"
	"github.com/mathmach/gpu-grid-worker/pkg/infrastructure/workerconfig"
	"github.com/mathmach/gpu-grid-worker/pkg/presentation/workerhttp"
	"github.com/mathmach/gpu-grid-worker/pkg/protocol"
	"github.com/mathmach/gpu-grid-worker/tests/integration/testkit"
)

type dialedTunnelSession struct {
	wsURL string
	sock  *testkit.FakeTunnelSocket
}

type migrationTunnelDialer struct {
	dialed chan dialedTunnelSession
}

func newMigrationTunnelDialer() *migrationTunnelDialer {
	return &migrationTunnelDialer{dialed: make(chan dialedTunnelSession, 16)}
}

func (d *migrationTunnelDialer) Dial(_ context.Context, wsURL string) (worker.TunnelSocket, error) {
	sock := testkit.NewFakeTunnelSocket()
	d.dialed <- dialedTunnelSession{wsURL: wsURL, sock: sock}
	return sock, nil
}

func signLocalIntegrationManifest(t *testing.T, priv ed25519.PrivateKey, version uint64, gwURL string) []byte {
	t.Helper()
	_, raw, err := nodecore.SignNetworkBootstrapManifest(priv, nodecore.NetworkBootstrapSignInput{
		Version:           version,
		GatewayURL:        gwURL,
		IssuedAt:          time.Now().UTC().Add(-time.Minute),
		AllowLocalTargets: true,
	})
	if err != nil {
		t.Fatalf("SignNetworkBootstrapManifest v%d: %v", version, err)
	}
	return raw
}

func waitSocketHello(t *testing.T, sock *testkit.FakeTunnelSocket) protocol.ControlMsg {
	t.Helper()
	var found protocol.ControlMsg
	testkit.WaitUntil(t, 2*time.Second, "worker hello control message", func() bool {
		for _, m := range sock.SentMessages() {
			if m.Type == protocol.ControlHello {
				found = m
				return true
			}
		}
		return false
	})
	return found
}

func TestLiveReconnectDomainMigrationPreservesTokenAndPersistsBootstrapVersion(t *testing.T) {
	dir := t.TempDir()
	testkit.WriteFakeRuntimeDir(t, dir)

	priv := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{0x44}, ed25519.SeedSize))
	pubHex := hex.EncodeToString(priv.Public().(ed25519.PublicKey))

	gwV1 := httptest.NewServer(http.NotFoundHandler())
	defer gwV1.Close()
	gwV2 := httptest.NewServer(http.NotFoundHandler())
	defer gwV2.Close()

	var manifestVal atomic.Value
	manifestVal.Store(signLocalIntegrationManifest(t, priv, 1, gwV1.URL))

	mirrorSrv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, _ *http.Request) {
		payload, _ := manifestVal.Load().([]byte)
		rw.Header().Set("Content-Type", "application/json")
		if _, err := rw.Write(payload); err != nil {
			t.Errorf("write bootstrap response: %v", err)
		}
	}))
	defer mirrorSrv.Close()

	dialer := newMigrationTunnelDialer()
	gwCli := cas.NewGatewayClient()
	deps := testkit.BaseWorkerDeps(dir, "")
	deps.Boot.AllowInsecureWS = true
	deps.Boot.ReconnectDelay = 25 * time.Millisecond
	deps.Boot.BootstrapURLs = []string{mirrorSrv.URL + "/network.json"}
	deps.Boot.BootstrapPublicKeys = []string{pubHex}
	deps.Boot.Token = "wk_test_migration_999"
	deps.Boot.Devices = []string{"Vulkan0"}
	deps.Bootstrap = gwCli
	deps.Tunnel = dialer
	deps.RPC = &testkit.FakeRPCSupervisor{}

	eng := worker.NewEngine(deps)
	defer eng.Shutdown()

	if err := eng.Start(worker.StartParams{}); err != nil {
		t.Fatalf("Engine.Start failed: %v", err)
	}
	defer eng.Stop("migration_test_done")

	expectedV1WS := "ws://" + strings.TrimPrefix(gwV1.URL, "http://") + "/ws/worker"
	firstSess := testkit.AwaitValue(t, dialer.dialed, 2*time.Second, "initial tunnel dial")
	if firstSess.wsURL != expectedV1WS {
		t.Fatalf("expected initial dial to %s, got %q", expectedV1WS, firstSess.wsURL)
	}
	firstHello := waitSocketHello(t, firstSess.sock)
	if firstHello.WorkerToken != "wk_test_migration_999" {
		t.Fatalf("expected initial hello to carry preserved token, got %q", firstHello.WorkerToken)
	}

	manifestVal.Store(signLocalIntegrationManifest(t, priv, 2, gwV2.URL))
	if err := firstSess.sock.Close(); err != nil {
		t.Fatalf("close first tunnel socket: %v", err)
	}

	expectedV2WS := "ws://" + strings.TrimPrefix(gwV2.URL, "http://") + "/ws/worker"
	secondSess := testkit.AwaitValue(t, dialer.dialed, 3*time.Second, "migrated reconnect tunnel dial")
	if secondSess.wsURL != expectedV2WS {
		t.Fatalf("expected migrated reconnect dial to %s, got %q", expectedV2WS, secondSess.wsURL)
	}
	secondHello := waitSocketHello(t, secondSess.sock)
	if secondHello.WorkerToken != "wk_test_migration_999" {
		t.Fatalf("expected migrated hello to preserve wk_ token, got %q", secondHello.WorkerToken)
	}

	store := workerconfig.NewWorkerConfigStore(dir, "")
	persisted, exists, err := store.LoadConfig()
	if err != nil || !exists {
		t.Fatalf("LoadConfig failed: exists=%v err=%v", exists, err)
	}
	if string(persisted.GatewayURL) != gwV2.URL || persisted.BootstrapVersion != 2 || persisted.GatewayPinned || persisted.WorkerToken != "wk_test_migration_999" {
		t.Fatalf("unexpected persisted config after live migration: %+v", persisted)
	}
}

func TestWorkerHTTPConfigGatewayPinnedPatchAndUnpinRefresh(t *testing.T) {
	dir := t.TempDir()
	priv := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{0x55}, ed25519.SeedSize))
	pubHex := hex.EncodeToString(priv.Public().(ed25519.PublicKey))

	var mu sync.Mutex
	currentManifest := signLocalIntegrationManifest(t, priv, 3, "http://127.0.0.1:18203")
	mirrorSrv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		body := append([]byte(nil), currentManifest...)
		mu.Unlock()
		rw.Header().Set("Content-Type", "application/json")
		if _, err := rw.Write(body); err != nil {
			t.Errorf("write mirror body: %v", err)
		}
	}))
	defer mirrorSrv.Close()

	gwCli := cas.NewGatewayClient()
	deps := testkit.BaseWorkerDeps(dir, "")
	deps.Boot.AllowInsecureWS = true
	deps.Boot.BootstrapURLs = []string{mirrorSrv.URL + "/network.json"}
	deps.Boot.BootstrapPublicKeys = []string{pubHex}
	deps.Bootstrap = gwCli

	eng := worker.NewEngine(deps)
	defer eng.Shutdown()

	silence := slog.New(slog.NewTextHandler(io.Discard, nil))
	apiSrv := httptest.NewServer(workerhttp.NewHandler(eng, make(chan struct{}, 1), silence))
	defer apiSrv.Close()
	cli := testkit.NewTestHTTPClient(apiSrv, 5*time.Second)

	pinResp := testkit.DoJSONRequest(t, cli, http.MethodPatch, apiSrv.URL+"/api/config", `{"gatewayUrl":"http://127.0.0.1:19999"}`, map[string]string{
		workerhttp.LocalIPCAuthHeader: "1",
	})
	var pinDoc map[string]any
	decErr := json.NewDecoder(pinResp.Body).Decode(&pinDoc)
	testkit.MustClose(t, pinResp.Body, "pinResp.Body")
	if decErr != nil || pinResp.StatusCode != http.StatusOK || pinDoc["gatewayPinned"] != true {
		t.Fatalf("expected gatewayPinned=true on manual gatewayUrl PATCH, status=%d err=%v body=%+v", pinResp.StatusCode, decErr, pinDoc)
	}

	unpinResp := testkit.DoJSONRequest(t, cli, http.MethodPatch, apiSrv.URL+"/api/config", `{"gatewayPinned":false}`, map[string]string{
		workerhttp.LocalIPCAuthHeader: "1",
	})
	var unpinDoc map[string]any
	unpinDecErr := json.NewDecoder(unpinResp.Body).Decode(&unpinDoc)
	testkit.MustClose(t, unpinResp.Body, "unpinResp.Body")
	if unpinDecErr != nil || unpinResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 OK on unpin PATCH, status=%d err=%v", unpinResp.StatusCode, unpinDecErr)
	}
	if unpinDoc["gatewayPinned"] != false || unpinDoc["gatewayUrl"] != "http://127.0.0.1:18203" {
		t.Fatalf("expected unpinning via PATCH /api/config to auto-discover http://127.0.0.1:18203, got %+v", unpinDoc)
	}
}
