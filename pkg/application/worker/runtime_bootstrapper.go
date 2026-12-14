package worker

import (
	"context"
	"fmt"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/mathmach/gpu-grid-worker/pkg/domain/derr"
	"github.com/mathmach/gpu-grid-worker/pkg/domain/nodecore"
	"github.com/mathmach/gpu-grid-worker/pkg/protocol"
)

func (e *Engine) ResolveExistingRuntimeDir() string {
	if e.boot.runtimeFS == nil {
		return ""
	}
	return e.boot.runtimeFS.FindExistingRuntime(e.dataDir, nodecore.RPCServerBinaryName(runtime.GOOS))
}

func (e *Engine) probeBackendsForRuntime(runtimeDir string) []string {
	rpcBin := nodecore.RPCServerBinaryName(runtime.GOOS)
	raw := []string{string(nodecore.BackendLlamaRPC)}
	if strings.TrimSpace(runtimeDir) != "" && e.boot.runtimeFS != nil && e.boot.runtimeFS.FindExistingRuntime(runtimeDir, rpcBin) == "" {
		raw = nil
	}
	if e.sup.solo != nil {
		raw = append(raw, e.sup.solo.SupportedBackends(runtimeDir)...)
	} else if strings.TrimSpace(runtimeDir) != "" && e.boot.runtimeFS != nil {
		if e.boot.runtimeFS.FindExistingRuntime(runtimeDir, nodecore.LlamaServerBinaryName(runtime.GOOS)) != "" {
			raw = append(raw, string(nodecore.BackendLlamaLocal))
		}
		if e.findExistingPackDir("diffusion", nodecore.DiffusionServerBinaryName(runtime.GOOS)) != "" {
			raw = append(raw, string(nodecore.BackendDiffusionLocal))
		}
		if e.findExistingPackDir("audio", nodecore.WhisperServerBinaryName(runtime.GOOS)) != "" {
			raw = append(raw, string(nodecore.BackendWhisperLocal))
		}
	}
	e.mu.Lock()
	raw = append(raw, e.boot.remotePackBackends...)
	e.mu.Unlock()
	normalized, err := NormalizeBackendList(raw)
	if err != nil || len(normalized) == 0 {
		return []string{string(nodecore.BackendLlamaRPC)}
	}
	return normalized
}

func (e *Engine) probeRemoteModularPacks(ctx context.Context, baseURL string) {
	if e.boot.gatewayClient == nil || strings.TrimSpace(baseURL) == "" {
		return
	}
	var discovered []string
	for _, candidate := range []nodecore.EngineBackend{nodecore.BackendDiffusionLocal, nodecore.BackendWhisperLocal} {
		_, _, archiveName, ok := runtimePackSpecForBackend(string(candidate))
		if !ok {
			continue
		}
		if sha, err := e.boot.gatewayClient.FetchRuntimeSHA256(ctx, baseURL, archiveName); err == nil && sha != "" {
			discovered = append(discovered, string(candidate))
		}
	}
	normalized, normErr := NormalizeBackendList(discovered)
	if normErr != nil {
		e.logger.Warn("worker_remote_pack_backends_invalid", "error", normErr.Error())
		return
	}
	e.mu.Lock()
	e.boot.remotePackBackends = normalized
	curDir := e.runtimeDir
	e.mu.Unlock()
	if curDir == "" {
		curDir = e.ResolveExistingRuntimeDir()
	}
	e.refreshProbedBackends(curDir)
}

func (e *Engine) effectiveBackendsLocked() []string {
	probed := e.boot.probedBackends
	if len(probed) == 0 {
		probed = []string{string(nodecore.BackendLlamaRPC)}
	}
	if !e.enabledBackendsSet && len(e.enabledBackends) == 0 {
		return append([]string(nil), probed...)
	}
	allowed := make(map[string]bool, len(e.enabledBackends))
	for _, b := range e.enabledBackends {
		allowed[string(b)] = true
	}
	filtered := make([]string, 0, len(probed))
	for _, b := range probed {
		if allowed[b] {
			filtered = append(filtered, b)
		}
	}
	return filtered
}

func (e *Engine) refreshProbedBackends(runtimeDir string) {
	probed := e.probeBackendsForRuntime(runtimeDir)
	e.mu.Lock()
	prev := e.effectiveBackendsLocked()
	e.boot.probedBackends = probed
	next := e.effectiveBackendsLocked()
	var sendFn func(protocol.ControlMsg) error
	var modelMode string
	var selectedModels []string
	if !slices.Equal(prev, next) && e.tunnelCoord.activeSendJSON != nil {
		sendFn = e.tunnelCoord.activeSendJSON
		modelMode = string(e.modelMode)
		selectedModels = nodecore.ModelIDStrings(e.selectedModels)
	}
	e.mu.Unlock()

	if sendFn != nil {
		wireMode, wireModels := canonicalWireModelSelection(modelMode, selectedModels)
		if err := sendFn(protocol.ControlMsg{
			Type:              protocol.ControlUpdateModels,
			ModelMode:         wireMode,
			SelectedModels:    wireModels,
			SupportedBackends: next,
		}); err != nil {
			e.logger.Warn("worker_probed_backends_sync_failed", "error", err.Error())
		}
	}
}

type runtimeInflight struct {
	done chan struct{}
	dir  string
	err  error
}

func (e *Engine) doRuntimeOp(ctx context.Context, key string, fn func() (string, error)) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	for {
		e.boot.runtimeMu.Lock()
		if e.boot.runtimeOps == nil {
			e.boot.runtimeOps = make(map[string]*runtimeInflight)
		}
		if existing, ok := e.boot.runtimeOps[key]; ok {
			e.boot.runtimeMu.Unlock()
			select {
			case <-existing.done:
				return existing.dir, existing.err
			case <-ctx.Done():
				return "", ctx.Err()
			}
		}
		call := &runtimeInflight{done: make(chan struct{})}
		e.boot.runtimeOps[key] = call
		e.boot.runtimeMu.Unlock()

		dir, err := fn()
		call.dir = dir
		call.err = err

		e.boot.runtimeMu.Lock()
		if e.boot.runtimeOps[key] == call {
			delete(e.boot.runtimeOps, key)
		}
		close(call.done)
		e.boot.runtimeMu.Unlock()
		return dir, err
	}
}

func (e *Engine) cleanupLegacyStagingDirs() {
	if e.boot.runtimeFS == nil || strings.TrimSpace(e.dataDir) == "" {
		return
	}
	for _, rel := range []string{
		"runtime-staging",
		"runtime-" + runtime.GOOS + ".staging",
		"runtime.zip",
		"runtime.tar.gz",
	} {
		e.cleanupRuntimePath(filepath.Join(e.dataDir, rel))
	}
}

func (e *Engine) EnsureRuntime(ctx context.Context, gatewayURL string) (string, error) {
	return e.doRuntimeOp(ctx, "core", func() (string, error) {
		return e.ensureRuntimeUncoalesced(ctx, gatewayURL)
	})
}

func (e *Engine) ensureRuntimeUncoalesced(ctx context.Context, gatewayURL string) (string, error) {
	if existing := e.ResolveExistingRuntimeDir(); existing != "" {
		if baseURL, err := e.validateAndNormalizeGateway(gatewayURL); err == nil && strings.TrimSpace(baseURL) != "" {
			e.probeRemoteModularPacks(ctx, baseURL)
		}
		e.refreshProbedBackends(existing)
		return existing, nil
	}
	if e.boot.gatewayClient == nil || e.boot.archive == nil || e.boot.runtimeFS == nil {
		return "", derr.New(derr.CodeUpstreamFailure, 503, "worker runtime bootstrapper ports are not configured", nil)
	}

	baseURL, err := e.validateAndNormalizeGateway(gatewayURL)
	if err != nil {
		return "", err
	}
	runtimeRoot := filepath.Join(e.dataDir, "runtime-"+runtime.GOOS)
	if err := e.stageDownloadAndActivateRuntime(ctx, baseURL, e.dataDir, runtimeRoot, runtimeArchiveName(), nodecore.RPCServerBinaryName(runtime.GOOS), "Vulkan runtime"); err != nil {
		return "", err
	}
	resolved := e.ResolveExistingRuntimeDir()
	if resolved == "" {
		return "", derr.New(derr.CodeUpstreamFailure, 502, "ggml-rpc-server binary missing after runtime extraction", nil)
	}
	e.probeRemoteModularPacks(ctx, baseURL)
	e.refreshProbedBackends(resolved)
	e.addLog("Vulkan runtime ready at %s", resolved)
	return resolved, nil
}

func (e *Engine) stageDownloadAndActivateRuntime(
	ctx context.Context,
	baseURL, stageBaseDir, targetDir, archiveName, binaryName, label string,
) error {
	expectedSHA, err := e.boot.gatewayClient.FetchRuntimeSHA256(ctx, baseURL, archiveName)
	if err != nil {
		return err
	}
	rawDownloadURL := baseURL + "/assets/" + archiveName
	downloadURL, err := e.validateGatewayAssetDownloadURL(rawDownloadURL, baseURL)
	if err != nil {
		return err
	}
	stageName, err := e.newStagingDirName()
	if err != nil {
		return err
	}
	stageParent := filepath.Join(stageBaseDir, stageName)
	defer e.cleanupRuntimePath(stageParent)
	stagingRoot, err := e.boot.runtimeFS.PrepareStagingDir(stageParent)
	if err != nil {
		return err
	}
	archivePath := filepath.Join(stageParent, archiveName)

	e.addLog("Downloading %s (%s) from %s...", label, runtime.GOOS, downloadURL)
	if _, err := e.boot.archive.DownloadVerified(ctx, downloadURL, archivePath, expectedSHA); err != nil {
		return fmt.Errorf("failed to download %s from %s: %w", label, baseURL, err)
	}
	e.addLog("Extracting verified %s into local cache...", label)
	if err := e.boot.archive.ExtractArchive(archivePath, stagingRoot); err != nil {
		e.cleanupRuntimePath(stagingRoot)
		return err
	}
	return e.boot.runtimeFS.ActivateStagedRuntime(stagingRoot, targetDir, binaryName)
}

func (e *Engine) cleanupRuntimePath(path string) {
	if e.boot.runtimeFS != nil {
		if err := e.boot.runtimeFS.RemovePath(path); err != nil {
			e.logger.Debug("runtime_cleanup_failed", "path", path, "error", err.Error())
		}
	}
}

func runtimeArchiveName() string {
	if runtime.GOOS == "windows" {
		return "worker-runtime-windows-amd64.zip"
	}
	return "worker-runtime-linux-amd64.tar.gz"
}

func (e *Engine) ScanGPUs(ctx context.Context, gatewayURL string) error {
	if e.hardware == nil {
		msg := "HardwareProbeError: hardware inspector is not configured"
		e.mu.Lock()
		if !e.running {
			e.status = StatusProbeError
		}
		e.lastError = msg
		e.mu.Unlock()
		e.notifyObservers()
		return derr.New(derr.CodeNoVulkanGPU, 422, msg, nil)
	}
	gw, err := e.updateGatewayForScan(gatewayURL)
	if err != nil {
		e.setLastError(err.Error())
		return err
	}

	runtimeDir, err := e.EnsureRuntime(ctx, gw)
	if err != nil {
		e.setLastError(err.Error())
		return err
	}

	probeCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	devices, err := e.hardware.ProbeGPUs(probeCtx, runtimeDir)
	if err != nil {
		return e.recordHardwareProbeFailure(err)
	}
	if len(devices) == 0 {
		return e.recordHardwareProbeFailure(derr.New(derr.CodeNoVulkanGPU, 422, "no Vulkan GPUs detected on this machine", nil))
	}

	e.mu.Lock()
	e.detectedGPUs = devices
	e.lastError = ""
	if !e.running && e.status == StatusProbeError {
		e.status = "STOPPED"
	}
	e.selectedIDs = e.resolveSelectedDevices(devices, e.selectedIDs)
	cfg := e.buildPersistedConfigLocked()
	e.mu.Unlock()

	if saveErr := e.saveConfigSync(cfg); saveErr != nil {
		e.logger.Warn("worker_config_write_failed", "error", saveErr.Error())
	}
	e.addLog("Detected %d Vulkan GPU(s) ready for compute.", len(devices))
	go e.prefetchCatalogAsync(gw)
	return nil
}

func (e *Engine) recordHardwareProbeFailure(err error) error {
	e.mu.Lock()
	e.detectedGPUs = nil
	if !e.running {
		e.status = StatusProbeError
	}
	e.lastError = err.Error()
	e.mu.Unlock()
	e.addLog("HardwareProbeError: %v", err)
	if _, ok := derr.AsAppError(err); ok {
		return err
	}
	return derr.Wrap(derr.CodeNoVulkanGPU, 422, "HardwareProbeError: "+err.Error(), err)
}

func (e *Engine) updateGatewayForScan(gatewayURL string) (string, error) {
	gw := strings.TrimSpace(gatewayURL)
	if gw == "" {
		e.mu.Lock()
		resolved := string(e.gatewayURL)
		e.mu.Unlock()
		return resolved, nil
	}
	norm, err := e.validateAndNormalizeGateway(gw)
	if err != nil {
		return "", err
	}
	e.mu.Lock()
	e.gatewayURL = nodecore.GatewayURL(norm)
	cfg := e.buildPersistedConfigLocked()
	e.mu.Unlock()
	if saveErr := e.saveConfigSync(cfg); saveErr != nil {
		e.logger.Warn("worker_config_write_failed", "error", saveErr.Error())
	}
	return norm, nil
}

func (e *Engine) prefetchCatalogAsync(targetGW string) {
	catCtx, catCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer catCancel()
	if _, err := e.RefreshCatalog(catCtx, targetGW); err != nil {
		e.logger.Debug("catalog_prefetch_skipped", "error", err.Error())
	}
}

func (e *Engine) resolveSelectedDevices(devices []protocol.GpuInfo, current []string) []string {
	if len(current) == 1 && strings.EqualFold(current[0], "all") {
		all := make([]string, len(devices))
		for i, d := range devices {
			all[i] = d.DeviceID
		}
		return all
	}
	if matched := e.resolveSelectedMatchedIDs(devices, current); len(matched) > 0 {
		return matched
	}
	if dedicated := e.filterDedicatedDevices(devices); len(dedicated) > 0 {
		return dedicated
	}
	if len(devices) > 0 {
		return []string{devices[0].DeviceID}
	}
	return nil
}

func (e *Engine) resolveSelectedMatchedIDs(devices []protocol.GpuInfo, current []string) []string {
	_, ids := matchSelectedGPUs(devices, current)
	return ids
}

func (e *Engine) filterDedicatedDevices(devices []protocol.GpuInfo) []string {
	if e.hardware == nil {
		return nil
	}
	var dedicated []string
	for _, d := range devices {
		if e.hardware.IsDedicatedGPU(d.Name) {
			dedicated = append(dedicated, d.DeviceID)
		}
	}
	return dedicated
}

func (e *Engine) RefreshCatalog(ctx context.Context, gatewayURL string) ([]protocol.CatalogModelView, error) {
	if e.boot.gatewayClient == nil {
		return nil, derr.New(derr.CodeUpstreamFailure, 503, "gateway client port is not configured", nil)
	}
	gw := strings.TrimSpace(gatewayURL)
	if gw == "" {
		e.mu.Lock()
		gw = string(e.gatewayURL)
		e.mu.Unlock()
	} else {
		norm, err := e.validateAndNormalizeGateway(gw)
		if err != nil {
			return nil, err
		}
		gw = norm
	}

	models, err := e.boot.gatewayClient.FetchCatalogModels(ctx, gw)
	if err != nil {
		return nil, err
	}
	if err := e.validateCatalogModelsDownloadURLs(models, gw); err != nil {
		return nil, err
	}
	e.probeRemoteModularPacks(ctx, gw)
	e.mu.Lock()
	e.gatewayURL = nodecore.GatewayURL(gw)
	e.catalogModels = models
	e.mu.Unlock()
	e.notifyObservers()
	return models, nil
}
