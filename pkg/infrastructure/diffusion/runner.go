package diffusion

import (
	"context"
	"runtime"
	"strings"
	"time"

	"github.com/mathmach/gpu-grid-worker/pkg/domain/derr"
	"github.com/mathmach/gpu-grid-worker/pkg/domain/nodecore"
	"github.com/mathmach/gpu-grid-worker/pkg/infrastructure/llama"
)

const defaultDiffusionStartupTimeout = 120 * time.Second

type LocalRunner struct {
	*llama.BaseServerRunner
}

func NewLocalRunner() *LocalRunner {
	return &LocalRunner{
		BaseServerRunner: llama.NewBaseServerRunner(defaultDiffusionStartupTimeout),
	}
}

func (r *LocalRunner) WithBootBreaker(cb *llama.PoolBootCircuitBreaker) *LocalRunner {
	if r != nil {
		r.SetBootBreaker(cb)
	}
	return r
}

func (r *LocalRunner) WithBaseEnv(env []string) *LocalRunner {
	if r != nil {
		r.SetBaseEnv(env)
	}
	return r
}

func (r *LocalRunner) WithStartupTimeout(timeout time.Duration) *LocalRunner {
	if r != nil {
		r.SetStartupTimeout(timeout)
	}
	return r
}

func BinaryFileName() string {
	return nodecore.DiffusionServerBinaryName(runtime.GOOS)
}

func (r *LocalRunner) base() *llama.BaseServerRunner {
	if r == nil {
		return nil
	}
	return r.BaseServerRunner
}

func (r *LocalRunner) SupportedBackends(runtimeDir string) []string {
	return r.base().SupportedBackendsForBinary(runtimeDir, BinaryFileName(), nodecore.BackendDiffusionLocal)
}

func (r *LocalRunner) SpawnSoloServer(ctx context.Context, spec llama.SoloLaunchSpec) (*llama.SupervisedProcess, error) {
	binPath := llama.FindExecutableRecursive(spec.RuntimeDir, BinaryFileName())
	if binPath == "" {
		return nil, derr.New(derr.CodeUpstreamFailure, 502, "sd-server binary not found in worker runtime", nil)
	}
	devices, _, totalVRAM := llama.ExtractSoloGPUConfig(spec.GPUs)
	timeout := r.base().ResolveTimeout(spec.StartupTimeout)
	return r.base().LaunchTCP(ctx, binPath, "sd-server", nodecore.BackendDiffusionLocal, "", llama.VulkanVisibleDevicesEnv(devices), spec.ModelPath, spec.ListenPort, timeout, false, func(port int) ([]string, error) {
		return NewDiffusionServerBuilder().
			WithModel(spec.ModelPath).
			WithComponentPaths(spec.ComponentPaths).
			WithVRAMTotalMiB(totalVRAM).
			WithBind("127.0.0.1", port).
			BuildArgs()
	})
}

type BackendFactory struct {
	llama.PoolFactoryBase
	runner *LocalRunner
}

var _ nodecore.InferenceBackendFactory = (*BackendFactory)(nil)

func NewBackendFactory(binaryPath, ldLibraryPath string) *BackendFactory {
	runner := NewLocalRunner()
	return &BackendFactory{
		PoolFactoryBase: llama.PoolFactoryBase{
			BinaryPath:    strings.TrimSpace(binaryPath),
			LDLibraryPath: strings.TrimSpace(ldLibraryPath),
			MissingMsg:    "sd-server binary is not configured or missing",
			Formats:       []nodecore.ModelFormat{nodecore.FormatGGUF, nodecore.FormatSafetensors, nodecore.FormatDirectory},
			Runner:        runner.BaseServerRunner,
		},
		runner: runner,
	}
}

func (f *BackendFactory) WithBootBreaker(cb *llama.PoolBootCircuitBreaker) *BackendFactory {
	if f != nil && f.runner != nil {
		f.runner.WithBootBreaker(cb)
	}
	return f
}

func (f *BackendFactory) WithBaseEnv(env []string) *BackendFactory {
	if f != nil && f.runner != nil {
		f.runner.WithBaseEnv(env)
	}
	return f
}

func (f *BackendFactory) SupportsFormat(format nodecore.ModelFormat) bool {
	return f != nil && f.PoolFactoryBase.SupportsFormat(format)
}

func (f *BackendFactory) IsReady() bool {
	return f != nil && f.PoolFactoryBase.IsReady()
}

func (f *BackendFactory) SpawnPool(ctx context.Context, spec nodecore.PoolLaunchSpec) (nodecore.RunningPoolProcess, error) {
	if f == nil {
		return nil, derr.New(derr.CodeValidation, 400, "sd-server binary is not configured or missing", nil)
	}
	binPath, ldExtra, err := f.ResolveLaunchBinaryAndLib(spec)
	if err != nil {
		return nil, err
	}
	compPaths := componentsToPathMap(spec.Components)
	return f.runner.LaunchTCP(ctx, binPath, "sd-server", nodecore.BackendDiffusionLocal, ldExtra, llama.VulkanVisibleDevicesEnv(spec.Devices), spec.ModelPath, spec.ListenPort, f.runner.ResolveTimeout(0), false, func(port int) ([]string, error) {
		return NewDiffusionServerBuilder().
			WithModel(spec.ModelPath).
			WithComponentPaths(compPaths).
			WithVRAMTotalMiB(spec.TargetVRAMMiB).
			WithBind("127.0.0.1", port).
			BuildArgs()
	})
}

func componentsToPathMap(comps []nodecore.BundleComponent) map[string]string {
	if len(comps) == 0 {
		return nil
	}
	out := make(map[string]string, len(comps))
	for _, c := range comps {
		if p := strings.TrimSpace(c.FilePath); p != "" {
			out[string(c.Role)] = p
		}
	}
	return out
}
