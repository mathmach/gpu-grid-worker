package worker

import (
	"context"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/mathmach/gpu-grid-worker/pkg/domain/derr"
	"github.com/mathmach/gpu-grid-worker/pkg/domain/nodecore"
)

func runtimePackSpecForBackend(targetBackend string) (string, string, string, bool) {
	ext := ".tar.gz"
	osArch := "linux-amd64"
	if runtime.GOOS == "windows" {
		ext = ".zip"
		osArch = "windows-amd64"
	}
	switch nodecore.EngineBackend(strings.ToLower(strings.TrimSpace(targetBackend))) {
	case nodecore.BackendDiffusionLocal:
		return "diffusion", nodecore.DiffusionServerBinaryName(runtime.GOOS), "worker-runtime-diffusion-" + osArch + ext, true
	case nodecore.BackendWhisperLocal:
		return "audio", nodecore.WhisperServerBinaryName(runtime.GOOS), "worker-runtime-audio-" + osArch + ext, true
	default:
		return "", "", "", false
	}
}

func (e *Engine) currentRuntimeDir() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.runtimeDir
}

func (e *Engine) currentGatewayURL() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return string(e.gatewayURL)
}

func findExistingPackDir(runtimeFS RuntimeFS, dataDir, runtimeDir, packName, binaryName string) string {
	if runtimeFS == nil || binaryName == "" {
		return ""
	}
	if strings.TrimSpace(dataDir) != "" && strings.TrimSpace(packName) != "" {
		packRoot := filepath.Join(dataDir, "runtimes", packName)
		if dir := runtimeFS.FindExistingRuntime(packRoot, binaryName); dir != "" {
			return dir
		}
	}
	if strings.TrimSpace(runtimeDir) != "" {
		if dir := runtimeFS.FindExistingRuntime(runtimeDir, binaryName); dir != "" {
			return dir
		}
	}
	if strings.TrimSpace(dataDir) != "" {
		return runtimeFS.FindExistingRuntime(dataDir, binaryName)
	}
	return ""
}

func (e *Engine) findExistingPackDir(packName, binaryName string) string {
	return findExistingPackDir(e.boot.runtimeFS, e.dataDir, e.currentRuntimeDir(), packName, binaryName)
}

func (e *Engine) ensureBackendRuntimePack(ctx context.Context, targetBackend string) (string, error) {
	packName, binaryName, archiveName, modular := runtimePackSpecForBackend(targetBackend)
	if !modular {
		return e.currentRuntimeDir(), nil
	}

	e.boot.runtimeMu.Lock()
	defer e.boot.runtimeMu.Unlock()

	if existing := e.findExistingPackDir(packName, binaryName); existing != "" {
		return existing, nil
	}
	if e.boot.gatewayClient == nil || e.boot.archive == nil || e.boot.runtimeFS == nil {
		if cur := e.currentRuntimeDir(); cur != "" {
			return cur, nil
		}
		return "", derr.New(derr.CodeUpstreamFailure, 503, "modular runtime bootstrapper ports are not configured", nil)
	}

	baseURL, err := e.validateAndNormalizeGateway(e.currentGatewayURL())
	if err != nil {
		return "", err
	}
	return e.downloadAndExtractPackLocked(ctx, baseURL, packName, binaryName, archiveName)
}

func (e *Engine) downloadAndExtractPackLocked(ctx context.Context, baseURL, packName, binaryName, archiveName string) (string, error) {
	packParent := filepath.Join(e.dataDir, "runtimes", packName)
	targetDir := filepath.Join(packParent, "runtime-"+runtime.GOOS)
	if err := e.stageDownloadAndActivateRuntime(ctx, baseURL, packParent, targetDir, archiveName, binaryName, packName+" Vulkan runtime pack"); err != nil {
		return "", err
	}
	resolved := e.findExistingPackDir(packName, binaryName)
	if resolved == "" {
		return "", derr.New(derr.CodeUpstreamFailure, 502, binaryName+" missing after modular pack extraction", nil)
	}
	e.refreshProbedBackends(e.currentRuntimeDir())
	e.addLog("Modular %s runtime ready at %s", packName, resolved)
	return resolved, nil
}
