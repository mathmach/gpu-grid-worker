package llama

import (
	"context"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/mathmach/gpu-grid-worker/pkg/domain/derr"
	"github.com/mathmach/gpu-grid-worker/pkg/domain/nodecore"
	"github.com/mathmach/gpu-grid-worker/pkg/infrastructure/cas"
	"github.com/mathmach/gpu-grid-worker/pkg/protocol"
)

const defaultSoloStartupTimeout = 120 * time.Second

type SoloLaunchSpec struct {
	ModelPath      string
	MMProjPath     string
	VocoderPath    string
	Task           string
	TargetBackend  string
	RuntimeDir     string
	ListenPort     int
	ContextLength  int
	ParallelSlots  int
	PoolVRAMMiB    int
	TotalGPUs      int
	RPCEndpoints   []string
	TensorWeights  []int
	GPUs           []protocol.GpuInfo
	ComponentPaths map[string]string
	StartupTimeout time.Duration
}

type LocalSoloRunner struct {
	*BaseServerRunner
}

func NewLocalSoloRunner() *LocalSoloRunner {
	return &LocalSoloRunner{
		BaseServerRunner: NewBaseServerRunner(defaultSoloStartupTimeout),
	}
}

func (r *LocalSoloRunner) WithBootBreaker(cb *PoolBootCircuitBreaker) *LocalSoloRunner {
	if r != nil {
		r.SetBootBreaker(cb)
	}
	return r
}

func (r *LocalSoloRunner) WithBaseEnv(env []string) *LocalSoloRunner {
	if r != nil {
		r.SetBaseEnv(env)
	}
	return r
}

func (r *LocalSoloRunner) WithStartupTimeout(timeout time.Duration) *LocalSoloRunner {
	if r != nil {
		r.SetStartupTimeout(timeout)
	}
	return r
}

func (r *LocalSoloRunner) SupportedBackends(runtimeDir string) []string {
	return r.SupportedBackendsForBinary(
		runtimeDir,
		nodecore.LlamaServerBinaryName(runtime.GOOS),
		nodecore.BackendLlamaLocal,
		nodecore.BackendAudioLocal,
		nodecore.BackendOmniLocal,
	)
}

func (r *LocalSoloRunner) SpawnSoloServer(ctx context.Context, spec SoloLaunchSpec) (*SupervisedProcess, error) {
	binPath := FindExecutableRecursive(spec.RuntimeDir, nodecore.LlamaServerBinaryName(runtime.GOOS))
	if binPath == "" {
		return nil, derr.New(derr.CodeUpstreamFailure, 502, "llama-server binary not found in worker runtime", nil)
	}
	probeSpec := spec
	if probeSpec.ListenPort <= 0 {
		probeSpec.ListenPort = 1
	}
	_, bootBackend, err := BuildLlamaLaunchArgs(ToPoolLaunchSpec(probeSpec))
	if err != nil {
		return nil, err
	}
	timeout := r.ResolveTimeout(spec.StartupTimeout)
	proc, _, err := LaunchLocalHTTPSubprocess(ctx, LocalHTTPLaunchSpec{
		BinaryPath: binPath,
		WorkDir:    filepath.Dir(binPath),
		Backend:    bootBackend,
		BuildArgs: func(port int) ([]string, error) {
			attempt := spec
			attempt.ListenPort = port
			args, _, bErr := BuildLlamaLaunchArgs(ToPoolLaunchSpec(attempt))
			return args, bErr
		},
		BaseEnv:        r.BaseEnv(),
		BootBreaker:    r.BootBreaker(),
		ModelKey:       spec.ModelPath,
		Port:           spec.ListenPort,
		Readiness:      ReadinessHTTPHealth,
		HealthPath:     "/health",
		StartupTimeout: timeout,
		AllowPortRetry: true,
	})
	return proc, err
}

func ToPoolLaunchSpec(spec SoloLaunchSpec) nodecore.PoolLaunchSpec {
	devices, weights, totalVRAM := ExtractSoloGPUConfig(spec.GPUs)
	if spec.PoolVRAMMiB > totalVRAM {
		totalVRAM = spec.PoolVRAMMiB
	}
	mmprojPath := resolveSoloComponentPath(spec.MMProjPath, spec.ComponentPaths, nodecore.RoleMMProj)
	vocoderPath := resolveSoloComponentPath(spec.VocoderPath, spec.ComponentPaths, nodecore.RoleVocoder)
	normTask, err := nodecore.ParseModelTask(spec.Task)
	if err != nil {
		normTask = nodecore.ModelTask(strings.TrimSpace(spec.Task))
	}
	components := soloComponentSlice(spec.ComponentPaths)
	out := nodecore.PoolLaunchSpec{
		ModelPath:     spec.ModelPath,
		MMProjPath:    mmprojPath,
		VocoderPath:   vocoderPath,
		Components:    components,
		Task:          normTask,
		Embeddings:    normTask == nodecore.TaskEmbeddings,
		Reranking:     normTask == nodecore.TaskRerank,
		ParallelSlots: max(1, spec.ParallelSlots),
		ContextLength: spec.ContextLength,
		TargetVRAMMiB: totalVRAM,
		ListenPort:    spec.ListenPort,
	}
	if len(spec.RPCEndpoints) > 0 {
		totalGPUs := max(len(spec.RPCEndpoints), spec.TotalGPUs)
		var meshWeights []int
		if len(spec.TensorWeights) == totalGPUs {
			meshWeights = spec.TensorWeights
		}
		out.Mode = nodecore.PoolModeMesh
		out.Backend = nodecore.BackendLlamaRPC
		out.TotalGPUs = totalGPUs
		out.RPCEndpoints = append([]string(nil), spec.RPCEndpoints...)
		out.TensorWeights = meshWeights
		return out
	}
	soloBackend := nodecore.BackendLlamaLocal
	if parsed, parseErr := nodecore.ParseEngineBackend(spec.TargetBackend); parseErr == nil {
		soloBackend = ResolveSoloBackendLabel(parsed)
	}
	out.Mode = nodecore.PoolModeSolo
	out.Backend = soloBackend
	out.Devices = devices
	out.TotalGPUs = max(len(devices), spec.TotalGPUs)
	out.TensorWeights = weights
	return out
}

func soloComponentSlice(compMap map[string]string) []nodecore.BundleComponent {
	if len(compMap) == 0 {
		return nil
	}
	out := make([]nodecore.BundleComponent, 0, len(compMap))
	for role, path := range compMap {
		if clean := strings.TrimSpace(path); clean != "" {
			out = append(out, nodecore.BundleComponent{
				Role:     nodecore.ComponentRole(role),
				FilePath: clean,
			})
		}
	}
	return out
}

func resolveSoloComponentPath(explicit string, compMap map[string]string, role nodecore.ComponentRole) string {
	if clean := strings.TrimSpace(explicit); clean != "" {
		return clean
	}
	if len(compMap) == 0 {
		return ""
	}
	return strings.TrimSpace(compMap[string(role)])
}

func ExtractSoloGPUConfig(gpus []protocol.GpuInfo) ([]string, []int, int) {
	devices := make([]string, 0, len(gpus))
	weights := make([]int, 0, len(gpus))
	totalVRAM := 0
	for _, g := range gpus {
		if id := strings.TrimSpace(g.DeviceID); id != "" {
			devices = append(devices, id)
		}
		vram := g.VramFreeMiB
		if vram <= 0 {
			vram = max(1, g.VramTotalMiB)
		}
		weights = append(weights, vram)
		totalVRAM += vram
	}
	return devices, weights, totalVRAM
}

func VulkanVisibleDevicesEnv(deviceIDs []string) []string {
	if len(deviceIDs) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(deviceIDs))
	indices := make([]string, 0, len(deviceIDs))
	for _, raw := range deviceIDs {
		idx, ok := parseVulkanDeviceIndex(raw)
		if ok && !seen[idx] {
			seen[idx] = true
			indices = append(indices, idx)
		}
	}
	if len(indices) == 0 {
		return nil
	}
	return []string{"GGML_VK_VISIBLE_DEVICES=" + strings.Join(indices, ",")}
}

func parseVulkanDeviceIndex(raw string) (string, bool) {
	clean := strings.TrimSpace(raw)
	if len(clean) >= 6 && strings.EqualFold(clean[:6], "vulkan") {
		clean = strings.TrimSpace(clean[6:])
	}
	if clean == "" {
		return "", false
	}
	for i := range len(clean) {
		if clean[i] < '0' || clean[i] > '9' {
			return "", false
		}
	}
	return clean, true
}

func FindExecutableRecursive(rootDir, targetName string) string {
	return cas.FindExecutableRecursive(rootDir, targetName)
}
