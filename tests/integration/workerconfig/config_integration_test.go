package workerconfig_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/mathmach/gpu-grid-worker/pkg/domain/nodecore"
	"github.com/mathmach/gpu-grid-worker/pkg/infrastructure/workerconfig"
)

func TestLoadWorkerConfigReadsOSEnvironmentAndBootstrapExecutableTrailer(t *testing.T) {
	t.Setenv("GPU_GRID_LANG", "pt_BR.UTF-8")
	t.Setenv("GPU_GRID_BACKENDS", "")
	t.Setenv("ENABLED_BACKENDS", "")
	t.Setenv("GPU_GRID_DATA_DIR", t.TempDir())

	cfg, err := workerconfig.LoadWorkerConfig([]string{"--headless", "--gateway", "grid.example.com"})
	if err != nil {
		t.Fatalf("LoadWorkerConfig failed: %v", err)
	}
	if !cfg.Headless || cfg.DefaultLanguage != "pt-BR" || cfg.GatewayURL != "https://grid.example.com" {
		t.Fatalf("unexpected OS-env loaded worker config: %+v", cfg)
	}

	fakeExe := filepath.Join(t.TempDir(), "gpu-worker-stub.bin")
	trailer, err := nodecore.EncodeWorkerBootstrapTrailer("https://bootstrap-trailer.example.com")
	if err != nil {
		t.Fatalf("EncodeWorkerBootstrapTrailer: %v", err)
	}
	blob := append([]byte("BINARY_STUB_HEADER_PADDING_BYTES_0123456789ABCDEF"), trailer...)
	if err := os.WriteFile(fakeExe, blob, 0o600); err != nil {
		t.Fatalf("write fake executable: %v", err)
	}
	decoded, ok := workerconfig.ReadExecutableBootstrapPayload(fakeExe)
	if !ok || decoded.GatewayURL != "https://bootstrap-trailer.example.com" {
		t.Fatalf("expected embedded trailer decoded from disk, ok=%v payload=%+v", ok, decoded)
	}
}
