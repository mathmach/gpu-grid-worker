package whisper_test

import (
	"context"
	"runtime"
	"testing"
	"time"

	"github.com/mathmach/gpu-grid-worker/pkg/domain/derr"
	"github.com/mathmach/gpu-grid-worker/pkg/domain/nodecore"
	"github.com/mathmach/gpu-grid-worker/pkg/infrastructure/llama"
	"github.com/mathmach/gpu-grid-worker/pkg/infrastructure/whisper"
	"github.com/mathmach/gpu-grid-worker/tests/unit/testkit"
)

func TestWhisperBinaryNameAndLocalRunnerGuards(t *testing.T) {
	wantBin := "whisper-server"
	if runtime.GOOS == "windows" {
		wantBin = "whisper-server.exe"
	}
	if binName := whisper.BinaryFileName(); binName != wantBin {
		t.Fatalf("expected %q, got %q", wantBin, binName)
	}

	cb := llama.NewPoolBootCircuitBreaker(2, 5*time.Second)
	runner := whisper.NewLocalRunner().
		WithBootBreaker(cb).
		WithBaseEnv([]string{"GGML_VK_DISABLE_ASYNC=1"}).
		WithStartupTimeout(15 * time.Second)
	runner.WithBaseEnv(nil)

	if backends := runner.SupportedBackends(""); len(backends) != 0 {
		t.Fatalf("expected empty SupportedBackends when runtimeDir is empty, got %v", backends)
	}

	_, soloErr := runner.SpawnSoloServer(context.Background(), llama.SoloLaunchSpec{
		RuntimeDir:     "",
		ModelPath:      "virtual/ggml-large-v3-turbo.bin",
		ListenPort:     18900,
		StartupTimeout: 2 * time.Second,
	})
	if !testkit.HasCode(soloErr, derr.CodeUpstreamFailure) || derr.StatusOf(soloErr) != 502 {
		t.Fatalf("expected 502 CodeUpstreamFailure when whisper-server binary is absent, got %v", soloErr)
	}
}

func TestWhisperBackendFactoryValidationGuards(t *testing.T) {
	var nilFactory *whisper.BackendFactory
	if nilFactory.IsReady() {
		t.Fatal("expected nil BackendFactory.IsReady() == false")
	}

	cb := llama.NewPoolBootCircuitBreaker(2, 5*time.Second)
	factory := whisper.NewBackendFactory("", "/opt/whisper/lib").
		WithBootBreaker(cb).
		WithBaseEnv([]string{"VK_ICD_FILENAMES=/etc/vulkan/icd.d/nvidia.json"})
	if factory.IsReady() {
		t.Fatal("expected unconfigured BackendFactory.IsReady() == false")
	}

	assertWhisperFormats(t, factory)

	_, poolErr := factory.SpawnPool(context.Background(), nodecore.PoolLaunchSpec{
		PoolID:     "pool-whisper-1",
		ModelPath:  "virtual/whisper-large-v3.gguf",
		ListenPort: 18901,
		Devices:    []string{"Vulkan0"},
	})
	if !testkit.HasCode(poolErr, derr.CodeValidation) || derr.StatusOf(poolErr) != 400 {
		t.Fatalf("expected 400 CodeValidation when spawning pool without whisper-server binary, got %v", poolErr)
	}
}

func assertWhisperFormats(t *testing.T, factory *whisper.BackendFactory) {
	t.Helper()
	for _, supported := range []nodecore.ModelFormat{
		nodecore.FormatGGUF,
		nodecore.FormatWeightsBin,
		nodecore.FormatDirectory,
	} {
		if !factory.SupportsFormat(supported) {
			t.Fatalf("expected whisper BackendFactory to support format %q", supported)
		}
	}
	for _, unsupported := range []nodecore.ModelFormat{
		nodecore.FormatSafetensors,
		nodecore.FormatONNX,
		nodecore.FormatPyTorch,
	} {
		if factory.SupportsFormat(unsupported) {
			t.Fatalf("expected whisper BackendFactory to reject format %q", unsupported)
		}
	}
}
