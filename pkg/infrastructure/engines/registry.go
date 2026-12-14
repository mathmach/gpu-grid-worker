package engines

import (
	"context"
	"sync"
	"time"

	"github.com/mathmach/gpu-grid-worker/pkg/domain/derr"
	"github.com/mathmach/gpu-grid-worker/pkg/domain/nodecore"
	"github.com/mathmach/gpu-grid-worker/pkg/infrastructure/diffusion"
	"github.com/mathmach/gpu-grid-worker/pkg/infrastructure/llama"
	"github.com/mathmach/gpu-grid-worker/pkg/infrastructure/whisper"
)

type EngineSuiteConfig struct {
	LlamaServerPath     string
	DiffusionServerPath string
	WhisperServerPath   string
	LDLibraryPath       string
	BaseEnv             []string
	EnabledBackends     []string
	SafetensorsConfig   SidecarConfig
	ONNXConfig          SidecarConfig
	DiffusionSidecar    SidecarConfig
	BootBreaker         *llama.PoolBootCircuitBreaker
}

type Registry struct {
	mu        sync.RWMutex
	factories map[nodecore.EngineBackend]nodecore.InferenceBackendFactory
}

var _ nodecore.InferenceEngineRegistry = (*Registry)(nil)

func NewRegistry() *Registry {
	return &Registry{
		factories: make(map[nodecore.EngineBackend]nodecore.InferenceBackendFactory),
	}
}

func NewStandardRegistry(cfg EngineSuiteConfig) *Registry {
	breaker := cfg.BootBreaker
	if breaker == nil {
		breaker = llama.NewPoolBootCircuitBreaker(3, 30*time.Second)
	}
	stCfg := applySidecarDefaults(cfg.SafetensorsConfig, breaker, cfg.BaseEnv)
	onnxCfg := applySidecarDefaults(cfg.ONNXConfig, breaker, cfg.BaseEnv)
	diffSidecarCfg := applySidecarDefaults(cfg.DiffusionSidecar, breaker, cfg.BaseEnv)

	reg := NewRegistry()
	allowed := buildAllowedBackendSet(cfg.EnabledBackends)
	registerIfEnabled(reg, allowed, nodecore.BackendLlamaLocal, newConfiguredLlamaFactory(cfg.LlamaServerPath, cfg.LDLibraryPath, nodecore.PoolModeSolo, nodecore.BackendLlamaLocal, false, "local llama-server binary is not configured or missing", nodecore.FormatGGUF).withBootBreaker(breaker).withBaseEnv(cfg.BaseEnv))
	registerIfEnabled(reg, allowed, nodecore.BackendLlamaRPC, newConfiguredLlamaFactory(cfg.LlamaServerPath, cfg.LDLibraryPath, nodecore.PoolModeMesh, nodecore.BackendLlamaRPC, true, "llama-server binary is not configured or missing", nodecore.FormatGGUF).withBootBreaker(breaker).withBaseEnv(cfg.BaseEnv))
	registerIfEnabled(reg, allowed, nodecore.BackendSafetensors, NewSafetensorsSidecarFactory(stCfg))
	registerIfEnabled(reg, allowed, nodecore.BackendONNXRuntime, NewONNXGenAIFactory(onnxCfg))
	registerIfEnabled(reg, allowed, nodecore.BackendDiffusionLocal, diffusion.NewBackendFactory(cfg.DiffusionServerPath, cfg.LDLibraryPath).WithBootBreaker(breaker).WithBaseEnv(cfg.BaseEnv))
	registerIfEnabled(reg, allowed, nodecore.BackendDiffusionSidecar, newDiffusionSidecarFactory(diffSidecarCfg))
	registerIfEnabled(reg, allowed, nodecore.BackendWhisperLocal, whisper.NewBackendFactory(cfg.WhisperServerPath, cfg.LDLibraryPath).WithBootBreaker(breaker).WithBaseEnv(cfg.BaseEnv))
	registerIfEnabled(reg, allowed, nodecore.BackendAudioLocal, newConfiguredLlamaFactory(cfg.LlamaServerPath, cfg.LDLibraryPath, nodecore.PoolModeSolo, nodecore.BackendAudioLocal, false, "llama-server binary is not configured or missing", nodecore.FormatGGUF, nodecore.FormatDirectory).withBootBreaker(breaker).withBaseEnv(cfg.BaseEnv))
	registerIfEnabled(reg, allowed, nodecore.BackendOmniLocal, newConfiguredLlamaFactory(cfg.LlamaServerPath, cfg.LDLibraryPath, nodecore.PoolModeSolo, nodecore.BackendOmniLocal, false, "llama-server binary is not configured or missing", nodecore.FormatGGUF, nodecore.FormatDirectory).withBootBreaker(breaker).withBaseEnv(cfg.BaseEnv))
	return reg
}

func applySidecarDefaults(sc SidecarConfig, breaker *llama.PoolBootCircuitBreaker, baseEnv []string) SidecarConfig {
	if sc.BootBreaker == nil {
		sc.BootBreaker = breaker
	}
	if len(sc.Env) == 0 && len(baseEnv) > 0 {
		sc.Env = baseEnv
	}
	return sc
}

func buildAllowedBackendSet(enabled []string) map[nodecore.EngineBackend]bool {
	if len(enabled) == 0 {
		return nil
	}
	out := make(map[nodecore.EngineBackend]bool, len(enabled))
	for _, raw := range enabled {
		if key := normalizeRegistryBackendKey(nodecore.EngineBackend(raw)); key != "" {
			out[key] = true
		}
	}
	return out
}

func registerIfEnabled(reg *Registry, allowed map[nodecore.EngineBackend]bool, backend nodecore.EngineBackend, factory nodecore.InferenceBackendFactory) {
	if len(allowed) == 0 || allowed[backend] {
		reg.RegisterBackend(backend, factory)
	}
}

func (r *Registry) RegisterBackend(backend nodecore.EngineBackend, factory nodecore.InferenceBackendFactory) {
	key := normalizeRegistryBackendKey(backend)
	if key == "" || factory == nil {
		return
	}
	r.mu.Lock()
	r.factories[key] = factory
	r.mu.Unlock()
}

func (r *Registry) FactoryForBackend(backend nodecore.EngineBackend) (nodecore.InferenceBackendFactory, bool) {
	key := normalizeRegistryBackendKey(backend)
	if key == "" {
		return nil, false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	f, ok := r.factories[key]
	return f, ok && f != nil
}

func (r *Registry) SupportsBackend(backend nodecore.EngineBackend) bool {
	_, ok := r.FactoryForBackend(backend)
	return ok
}

func normalizeRegistryBackendKey(raw nodecore.EngineBackend) nodecore.EngineBackend {
	parsed, err := nodecore.ParseEngineBackend(string(raw))
	if err != nil {
		return ""
	}
	return parsed
}

type configuredLlamaFactory struct {
	inner      *llama.BackendFactory
	mode       nodecore.PoolMode
	backend    nodecore.EngineBackend
	formats    []nodecore.ModelFormat
	requireRPC bool
	missingMsg string
}

var _ nodecore.InferenceBackendFactory = (*configuredLlamaFactory)(nil)

func newConfiguredLlamaFactory(
	llamaServerPath, ldLibraryPath string,
	mode nodecore.PoolMode,
	backend nodecore.EngineBackend,
	requireRPC bool,
	missingMsg string,
	formats ...nodecore.ModelFormat,
) *configuredLlamaFactory {
	return &configuredLlamaFactory{
		inner:      llama.NewBackendFactory(llamaServerPath, ldLibraryPath),
		mode:       mode,
		backend:    backend,
		formats:    formats,
		requireRPC: requireRPC,
		missingMsg: missingMsg,
	}
}

func (f *configuredLlamaFactory) withBootBreaker(cb *llama.PoolBootCircuitBreaker) *configuredLlamaFactory {
	f.inner.WithBootBreaker(cb)
	return f
}

func (f *configuredLlamaFactory) withBaseEnv(env []string) *configuredLlamaFactory {
	f.inner.WithBaseEnv(env)
	return f
}

func (f *configuredLlamaFactory) SupportsFormat(format nodecore.ModelFormat) bool {
	for _, allowed := range f.formats {
		if format == allowed {
			return true
		}
	}
	return false
}

func (f *configuredLlamaFactory) IsReady() bool {
	return f != nil && f.inner != nil && f.inner.IsReady()
}

func (f *configuredLlamaFactory) SpawnPool(ctx context.Context, spec nodecore.PoolLaunchSpec) (nodecore.RunningPoolProcess, error) {
	if !f.IsReady() {
		return nil, derr.New(derr.CodeValidation, 400, f.missingMsg, nil)
	}
	if f.requireRPC && len(spec.RPCEndpoints) == 0 {
		return nil, derr.New(derr.CodeValidation, 400, "llama_rpc backend requires at least one RPC endpoint", nil)
	}
	spec.Mode = f.mode
	spec.Backend = f.backend
	if !f.requireRPC {
		spec.RPCEndpoints = nil
	}
	return f.inner.SpawnPool(ctx, spec)
}
