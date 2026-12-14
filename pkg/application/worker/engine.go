package worker

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/mathmach/gpu-grid-worker/pkg/domain/derr"
	"github.com/mathmach/gpu-grid-worker/pkg/domain/nodecore"
	"github.com/mathmach/gpu-grid-worker/pkg/protocol"
)

type Engine struct {
	machineID        nodecore.MachineID
	hostPID          int
	controlPort      int
	dataDir          string
	allowInsecureWS  bool
	cdnModelsBaseURL string
	hardware         HardwareInspector
	configStore      ConfigStore
	logger           *slog.Logger

	auth        *AuthService
	boot        *BootstrapService
	sched       *Scheduler
	tunnelCoord *TunnelCoordinator
	sup         *EngineSupervisor

	lifecycleMu sync.Mutex
	settingsMu  sync.Mutex
	meshPeerMu  sync.Mutex
	cfgWriteMu  sync.Mutex
	mu          sync.Mutex
	obsMu       sync.Mutex

	startInFlight   bool
	lifecycleOpDone chan struct{}
	bootCancel      context.CancelFunc
	cfgCommitGen    uint64
	cfgWriterActive bool
	cfgWriteQueue   []configWriteReq

	nextSubID   uint64
	subscribers map[uint64]chan Snapshot

	language          string
	uiMode            nodecore.WorkerUIMode
	currency          nodecore.DisplayCurrency
	gatewayURL        nodecore.GatewayURL
	bootGatewayPinned bool
	gatewayPinned     bool
	workerToken       nodecore.WorkerToken
	workerName        string
	accountEmail      string

	preDownloadModelID nodecore.ModelID
	preDownloadPct     int
	preDownloadIndex   int
	preDownloadTotal   int

	poolID        nodecore.PoolID
	poolRole      string
	meshRole      string
	executionMode string
	soloStatus    string
	soloModelID   nodecore.ModelID

	cachedModelSHA256s []string
	diskFreeMiB        int
	diskFreeProbed     bool
	enabledBackends    []nodecore.EngineBackend
	enabledBackendsSet bool
	orderBookRank      int
	rttMs              int64
	clearingPer1M      float64
	modelMode          nodecore.ModelSelectionMode
	selectedModels     []nodecore.ModelID
	activeModelID      nodecore.ModelID
	waitingReason      string
	missingVramMiB     int
	catalogModels      []protocol.CatalogModelView

	idleSeconds            int
	reliabilityPct         float64
	detectedGPUs           []protocol.GpuInfo
	selectedIDs            []string
	running                bool
	status                 string
	sessionState           nodecore.WorkerSessionState
	assignedLayers         int
	totalLayers            int
	sharePct               float64
	blocksProcessed        int64
	tokensProcessed        int64
	computeUnitsProcessed  int64
	priorBlocks            int64
	priorTokens            int64
	priorComputeUnits      int64
	sessStateBlocks        int64
	sessStateTokens        int64
	sessStateComputeUnits  int64
	sessCreditBlocks       int64
	sessCreditTokens       int64
	sessCreditComputeUnits int64
	lastWorkerStateSeq     uint64
	lastStateSeq           uint64
	minObservedBalance     float64
	balance                float64
	lastError              string
	logs                   []string

	runGen     uint64
	loopDone   chan struct{}
	runCtx     context.Context
	cancelRun  context.CancelFunc
	runtimeDir string
}

func NewEngine(deps Dependencies) *Engine {
	deps = normalizeDependencies(deps)
	boot := deps.Boot
	dataDir := resolveWorkerDataDir(boot.DataDir, deps.ConfigStore)
	defaultHost, hostPID := resolveHostDefaults(deps.HostInfo)
	var machineID nodecore.MachineID
	if deps.Hardware != nil {
		machineID = nodecore.MachineID(strings.TrimSpace(deps.Hardware.MachineFingerprint()))
	}

	idleInitial := deps.Idle.UserIdleSeconds()
	ctrlPort := boot.ControlPort
	if ctrlPort <= 0 {
		ctrlPort = nodecore.DefaultWorkerControlPort
	}
	eng := &Engine{
		machineID:       machineID,
		hostPID:         hostPID,
		controlPort:     ctrlPort,
		dataDir:         dataDir,
		allowInsecureWS: boot.AllowInsecureWS,
		hardware:        deps.Hardware,
		configStore:     deps.ConfigStore,
		logger:          deps.Logger,
		language:        resolveInitialLanguage(boot.DefaultLanguage),
		uiMode:          nodecore.WorkerUISimple,
		gatewayURL:      nodecore.GatewayURL(unconfiguredLocalGatewayStub),
		workerName:      defaultHost,
		soloStatus:      SoloStatusIdle,
		modelMode:       nodecore.ModelModeAuto,
		idleSeconds:     idleInitial,
		reliabilityPct:  100.0,
		status:          "STOPPED",
		sessionState:    nodecore.WorkerClosed,
	}
	eng.auth = &AuthService{eng: eng, portal: deps.Portal, browser: deps.Browser}
	eng.boot = &BootstrapService{eng: eng, bootstrap: deps.Bootstrap, gatewayClient: deps.GatewayClient, archive: deps.Archive, runtimeFS: deps.RuntimeFS}
	eng.sched = &Scheduler{
		eng:               eng,
		idle:              deps.Idle,
		idlePollInterval:  2 * time.Second,
		pauseDrainTimeout: DefaultPauseDrainTimeout,
		scheduleMode:      nodecore.ScheduleAlways,
		idleThresholdSec:  DefaultIdleThresholdSec,
	}
	eng.sched.cachedIdleSec.Store(int64(idleInitial))
	eng.tunnelCoord = &TunnelCoordinator{
		eng:             eng,
		tunnel:          deps.Tunnel,
		tunnelKeepalive: deps.TunnelKeepalive,
		loopback:        deps.Loopback,
		loopbackRelay:   deps.LoopbackRelay,
		reconnectDelay:  DefaultReconnectDelay,
	}
	eng.sup = &EngineSupervisor{
		eng:             eng,
		rpc:             deps.RPC,
		boundRPC:        deps.BoundRPC,
		solo:            deps.Solo,
		soloPool:        deps.SoloPool,
		backendFilter:   deps.BackendFilter,
		modelCache:      deps.ModelCache,
		cacheInventory:  deps.CacheInventory,
		soloBootTimeout: boot.SoloEngineBootTimeout,
	}
	eng.cleanupLegacyStagingDirs()
	eng.initBootstrapConfig(boot)
	if strings.TrimSpace(boot.EmbeddedGatewayURL) != "" {
		if normEmb, err := eng.validateAndNormalizeGateway(boot.EmbeddedGatewayURL); err == nil {
			eng.gatewayURL = nodecore.GatewayURL(normEmb)
		}
	}
	eng.loadPersistedConfig()
	eng.applyBootOverrides(boot)
	eng.syncSoloEnabledBackends()
	eng.sched.idleStatus = resolveIdleStatus(string(eng.sched.scheduleMode), eng.idleSeconds)
	eng.boot.probedBackends = eng.probeBackendsForRuntime(eng.ResolveExistingRuntimeDir())
	eng.refreshDiskAndCacheInventory()
	return eng
}

func normalizeDependencies(deps Dependencies) Dependencies {
	if deps.Idle == nil {
		deps.Idle = noopIdleDetector{}
	}
	if deps.RPC == nil {
		deps.RPC = noopRPCSupervisor{}
	}
	if deps.Tunnel == nil {
		deps.Tunnel = noopTunnelDialer{}
	}
	if deps.Logger == nil {
		deps.Logger = slog.New(slog.NewJSONHandler(io.Discard, nil))
	}
	return deps
}

func (e *Engine) syncSoloEnabledBackends() {
	if e.sup.backendFilter == nil {
		return
	}
	e.mu.Lock()
	var configured []string
	if e.enabledBackendsSet || len(e.enabledBackends) > 0 {
		configured = nodecore.EngineBackendStrings(e.enabledBackends)
	}
	e.mu.Unlock()
	e.sup.backendFilter.SetEnabledBackends(configured)
}

func resolveHostDefaults(info HostInfoPort) (string, int) {
	if info != nil {
		host, pid := info.DefaultHostInfo()
		if strings.TrimSpace(host) != "" {
			return host, pid
		}
		return "GPU-NODE", pid
	}
	return "GPU-NODE", 0
}

func resolveInitialLanguage(defaultLang string) string {
	if defaultLang == "pt-BR" {
		return "pt-BR"
	}
	return "en"
}

func (e *Engine) sampleIdleSeconds() int {
	sec := e.sched.idle.UserIdleSeconds()
	e.sched.cachedIdleSec.Store(int64(sec))
	return sec
}

func (e *Engine) MachineID() string {
	return string(e.machineID)
}

func (e *Engine) advanceSessionStateLocked(target nodecore.WorkerSessionState) {
	if e.sessionState == target {
		return
	}
	if next, err := e.sessionState.TransitionTo(target); err == nil {
		e.sessionState = next
		return
	}
	if e.sessionState == nodecore.WorkerQuarantined {
		e.logger.Warn("worker_illegal_session_transition", "from", string(e.sessionState), "to", string(target))
		return
	}
	if target == nodecore.WorkerInPool {
		if next, ok := tryViaIntermediateSessionState(e.sessionState, nodecore.WorkerIdle, target); ok {
			e.sessionState = next
			return
		}
	}
	if target == nodecore.WorkerPauseDraining {
		if next, ok := tryViaIntermediateSessionState(e.sessionState, nodecore.WorkerInPool, target); ok {
			e.sessionState = next
			return
		}
	}
	e.logger.Warn("worker_illegal_session_transition", "from", string(e.sessionState), "to", string(target))
}

func tryViaIntermediateSessionState(
	cur nodecore.WorkerSessionState,
	via nodecore.WorkerSessionState,
	target nodecore.WorkerSessionState,
) (nodecore.WorkerSessionState, bool) {
	mid, err := cur.TransitionTo(via)
	if err != nil {
		return cur, false
	}
	next, err := mid.TransitionTo(target)
	if err != nil {
		return cur, false
	}
	return next, true
}

const maxWorkerLogLines = 150

func (e *Engine) addLog(format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	line := fmt.Sprintf("[%s] %s", time.Now().Format("15:04:05"), msg)
	e.logger.Info("worker_event", "message", msg)

	e.mu.Lock()
	e.logs = append(e.logs, line)
	if len(e.logs) > maxWorkerLogLines {
		copy(e.logs, e.logs[len(e.logs)-maxWorkerLogLines:])
		clear(e.logs[maxWorkerLogLines:])
		e.logs = e.logs[:maxWorkerLogLines]
	}
	e.mu.Unlock()
	e.notifyObservers()
}

func (e *Engine) setLastError(msg string) {
	e.mu.Lock()
	e.lastError = msg
	e.mu.Unlock()
	e.notifyObservers()
}

func (e *Engine) Snapshot() StatusSnapshot {
	idleCached := int(e.sched.cachedIdleSec.Load())
	e.mu.Lock()
	e.idleSeconds = idleCached
	e.sched.idleStatus = resolveIdleStatus(string(e.sched.scheduleMode), idleCached)
	snap := e.buildSnapshotLocked()
	e.mu.Unlock()
	return snap
}

func (e *Engine) buildSnapshotLocked() StatusSnapshot {
	paused, pauseReason := e.effectivePauseLocked()
	soloStatus := e.soloStatus
	if soloStatus == "" {
		soloStatus = SoloStatusIdle
	}
	soloModel := string(e.soloModelID)
	if soloModel == "" && soloStatus == SoloStatusReady {
		soloModel = string(e.activeModelID)
	}
	return StatusSnapshot{
		Currency:              string(e.currency),
		Language:              e.language,
		UIMode:                string(e.uiMode),
		PID:                   e.hostPID,
		OS:                    runtime.GOOS,
		Arch:                  runtime.GOARCH,
		MachineID:             string(e.machineID),
		GatewayURL:            string(e.gatewayURL),
		GatewayPinned:         e.gatewayPinned || e.bootGatewayPinned,
		BootstrapVersion:      e.boot.bootstrapVersion,
		WorkerToken:           string(e.workerToken),
		HasWorkerToken:        !e.workerToken.IsZero(),
		BrowserAuthPending:    e.auth.browserAuth != nil && time.Now().UTC().Before(e.auth.browserAuth.expiresAt),
		WorkerName:            e.workerName,
		AccountEmail:          e.accountEmail,
		PreDownloadModelID:    string(e.preDownloadModelID),
		PreDownloadPct:        e.preDownloadPct,
		PreDownloadIndex:      e.preDownloadIndex,
		PreDownloadTotal:      e.preDownloadTotal,
		PoolID:                string(e.poolID),
		PoolRole:              e.poolRole,
		MeshRole:              e.meshRole,
		ExecutionMode:         e.executionMode,
		SoloEngineStatus:      soloStatus,
		SoloModelID:           soloModel,
		CachedModelSHA256s:    append([]string(nil), e.cachedModelSHA256s...),
		DiskFreeMiB:           e.diskFreeMiB,
		DiskFreeProbed:        e.diskFreeProbed,
		SupportedBackends:     e.effectiveBackendsLocked(),
		EnabledBackends:       nodecore.EngineBackendStrings(e.enabledBackends),
		OrderBookRank:         e.orderBookRank,
		RttMs:                 e.rttMs,
		ClearingPer1M:         e.clearingPer1M,
		ModelMode:             string(e.modelMode),
		SelectedModels:        nodecore.ModelIDStrings(e.selectedModels),
		ActiveModelID:         string(e.activeModelID),
		WaitingReason:         e.waitingReason,
		MissingVramMiB:        e.missingVramMiB,
		CatalogModels:         append([]protocol.CatalogModelView(nil), e.catalogModels...),
		ScheduleMode:          string(e.sched.scheduleMode),
		IdleThresholdSec:      e.sched.idleThresholdSec,
		IdleStatus:            e.sched.idleStatus,
		ManualPaused:          e.sched.manualPaused,
		AutoPaused:            e.sched.autoPaused,
		PauseDraining:         e.sched.pauseDraining,
		Paused:                paused,
		PauseReason:           pauseReason,
		IdleSeconds:           e.idleSeconds,
		ReliabilityPct:        e.reliabilityPct,
		DetectedGPUs:          append([]protocol.GpuInfo(nil), e.detectedGPUs...),
		SelectedIDs:           append([]string(nil), e.selectedIDs...),
		SelectedVramMiB:       SelectedGPUsVRAM(e.detectedGPUs, e.selectedIDs),
		Running:               e.running,
		Status:                e.status,
		SessionState:          string(e.sessionState),
		AssignedLayers:        e.assignedLayers,
		TotalLayers:           e.totalLayers,
		SharePct:              e.sharePct,
		BlocksProcessed:       e.blocksProcessed,
		TokensProcessed:       e.tokensProcessed,
		ComputeUnitsProcessed: e.computeUnitsProcessed,
		Balance:               e.balance,
		LastError:             e.lastError,
		Logs:                  append([]string(nil), e.logs...),
	}
}

func (e *Engine) SetLanguage(lang string) string {
	resolved, err := nodecore.ParseWorkerLanguage(lang)
	if err != nil {
		e.mu.Lock()
		e.lastError = err.Error()
		cur := e.language
		e.mu.Unlock()
		e.notifyObservers()
		return cur
	}
	e.settingsMu.Lock()
	e.mu.Lock()
	e.language = resolved
	e.cfgCommitGen++
	cfg := e.buildPersistedConfigLocked()
	e.mu.Unlock()
	e.settingsMu.Unlock()

	if saveErr := e.saveConfigSync(cfg); saveErr != nil {
		e.logger.Warn("worker_config_write_failed", "error", saveErr.Error())
	}
	e.notifyObservers()
	return resolved
}

func (e *Engine) UpdateSelectedGPUs(ids []string) {
	var clean []string
	for _, id := range ids {
		if t := strings.TrimSpace(id); t != "" {
			clean = append(clean, t)
		}
	}
	e.settingsMu.Lock()
	e.mu.Lock()
	if e.running {
		e.mu.Unlock()
		e.settingsMu.Unlock()
		return
	}
	e.selectedIDs = clean
	e.cfgCommitGen++
	cfg := e.buildPersistedConfigLocked()
	e.mu.Unlock()
	e.settingsMu.Unlock()

	if saveErr := e.saveConfigSync(cfg); saveErr != nil {
		e.logger.Warn("worker_config_write_failed", "error", saveErr.Error())
	}
	e.notifyObservers()
}

func (e *Engine) UpdateModelPreferences(mode string, selectedModels []string) error {
	return e.ApplySettings(UpdateSettings{
		ModelMode:         mode,
		SelectedModels:    selectedModels,
		ModelSelectionSet: true,
	})
}

func (e *Engine) Start(params StartParams) error {
	return e.StartContext(context.Background(), params)
}

func (e *Engine) StartContext(ctx context.Context, params StartParams) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	bootCtx, bootCancel, opDone, fastReturn, err := e.beginStartLifecycle(ctx, params)
	if fastReturn || err != nil {
		return err
	}
	completed := false
	defer func() {
		if !completed {
			e.finishStartLifecycleAborted(bootCancel, opDone)
		}
	}()

	gwURL, tok, wName, chosen, err := e.prepareBootStart(bootCtx)
	if err != nil {
		return err
	}

	gen, loopDone, runCtx, cfg, committed := e.commitStartedRun(bootCtx, bootCancel, opDone, chosen)
	completed = true
	if !committed {
		return context.Canceled
	}
	if saveErr := e.saveConfigSync(cfg); saveErr != nil {
		e.logger.Warn("worker_config_write_failed", "error", saveErr.Error())
	}
	e.notifyObservers()
	go e.workerLoop(runCtx, gen, loopDone, gwURL, tok, wName, chosen)
	return nil
}

func (e *Engine) prepareBootStart(bootCtx context.Context) (string, string, string, []protocol.GpuInfo, error) {
	e.RefreshNetworkBootstrap(bootCtx)
	gwURL, tok, hasDetected, err := e.validatePreStartTokenAndGateway()
	if err != nil {
		return "", "", "", nil, err
	}
	if err := e.ensureStartHardwareScanned(bootCtx, gwURL, hasDetected); err != nil {
		return "", "", "", nil, err
	}
	if bootCtx.Err() != nil {
		return "", "", "", nil, bootCtx.Err()
	}
	chosen, wName, err := e.prepareLaunchState()
	if err != nil {
		return "", "", "", nil, err
	}
	return gwURL, tok, wName, chosen, nil
}

func (e *Engine) beginStartLifecycle(ctx context.Context, params StartParams) (context.Context, context.CancelFunc, chan struct{}, bool, error) {
	for {
		e.lifecycleMu.Lock()
		e.mu.Lock()
		if e.running {
			e.mu.Unlock()
			e.lifecycleMu.Unlock()
			return nil, nil, nil, true, nil
		}
		if e.startInFlight && e.lifecycleOpDone != nil {
			waitCh := e.lifecycleOpDone
			e.mu.Unlock()
			e.lifecycleMu.Unlock()
			select {
			case <-waitCh:
				continue
			case <-ctx.Done():
				return nil, nil, nil, true, ctx.Err()
			}
		}
		bootCtx, bootCancel := context.WithCancel(ctx)
		opDone := make(chan struct{})
		e.startInFlight = true
		e.lifecycleOpDone = opDone
		e.bootCancel = bootCancel
		e.mu.Unlock()
		e.lifecycleMu.Unlock()

		if err := e.applyStartParams(params); err != nil {
			e.finishStartLifecycleAborted(bootCancel, opDone)
			return nil, nil, nil, true, err
		}
		return bootCtx, bootCancel, opDone, false, nil
	}
}

func (e *Engine) finishStartLifecycleAborted(bootCancel context.CancelFunc, opDone chan struct{}) {
	cancelIfNonNil(bootCancel)
	e.lifecycleMu.Lock()
	e.mu.Lock()
	if e.lifecycleOpDone == opDone {
		e.startInFlight = false
		e.lifecycleOpDone = nil
		e.bootCancel = nil
	}
	e.mu.Unlock()
	e.lifecycleMu.Unlock()
	close(opDone)
}

func (e *Engine) ensureStartHardwareScanned(ctx context.Context, gwURL string, hasDetected bool) error {
	if e.hardware == nil {
		msg := "HardwareProbeError: hardware inspector is not configured"
		e.mu.Lock()
		e.status = StatusProbeError
		e.lastError = msg
		e.mu.Unlock()
		e.notifyObservers()
		return derr.New(derr.CodeNoVulkanGPU, 422, msg, nil)
	}
	if hasDetected {
		return nil
	}
	return e.ScanGPUs(ctx, gwURL)
}

func (e *Engine) commitStartedRun(
	bootCtx context.Context,
	bootCancel context.CancelFunc,
	opDone chan struct{},
	chosen []protocol.GpuInfo,
) (uint64, chan struct{}, context.Context, PersistedConfig, bool) {
	runCtx, cancel := context.WithCancel(context.Background())
	loopDone := make(chan struct{})

	e.lifecycleMu.Lock()
	e.mu.Lock()
	aborted := bootCtx.Err() != nil || e.lifecycleOpDone != opDone
	if aborted {
		if e.lifecycleOpDone == opDone {
			e.startInFlight = false
			e.lifecycleOpDone = nil
			e.bootCancel = nil
		}
		e.mu.Unlock()
		e.lifecycleMu.Unlock()
		cancel()
		cancelIfNonNil(bootCancel)
		close(opDone)
		return 0, nil, nil, PersistedConfig{}, false
	}

	e.runGen++
	gen := e.runGen
	e.loopDone = loopDone
	e.runCtx = runCtx
	e.cancelRun = cancel
	e.sup.activeGPUs = chosen
	e.running = true
	e.soloStatus = SoloStatusIdle
	e.soloModelID = ""
	e.status = "STARTING"
	e.startInFlight = false
	e.lifecycleOpDone = nil
	e.bootCancel = nil
	cfg := e.buildPersistedConfigLocked()
	e.mu.Unlock()
	e.lifecycleMu.Unlock()

	cancelIfNonNil(bootCancel)
	close(opDone)
	return gen, loopDone, runCtx, cfg, true
}

func (e *Engine) startWithLifecycleLock(ctx context.Context, params StartParams) error {
	e.mu.Lock()
	alreadyRunning := e.running
	e.mu.Unlock()
	if alreadyRunning {
		return nil
	}
	if err := e.applyStartParams(params); err != nil {
		return err
	}
	gwURL, tok, wName, chosen, err := e.prepareBootStart(ctx)
	if err != nil {
		return err
	}
	runCtx, cancel := context.WithCancel(context.Background())
	loopDone := make(chan struct{})
	e.mu.Lock()
	e.runGen++
	gen := e.runGen
	e.loopDone = loopDone
	e.runCtx = runCtx
	e.cancelRun = cancel
	e.sup.activeGPUs = chosen
	e.running = true
	e.soloStatus = SoloStatusIdle
	e.soloModelID = ""
	e.status = "STARTING"
	cfg := e.buildPersistedConfigLocked()
	e.mu.Unlock()

	if saveErr := e.saveConfigSync(cfg); saveErr != nil {
		e.logger.Warn("worker_config_write_failed", "error", saveErr.Error())
	}
	e.notifyObservers()
	go e.workerLoop(runCtx, gen, loopDone, gwURL, tok, wName, chosen)
	return nil
}

func (e *Engine) validatePreStartTokenAndGateway() (string, string, bool, error) {
	e.mu.Lock()
	if e.workerToken.IsZero() {
		msg := "enter your Marketplace Worker Token (wk_...) before starting"
		e.lastError = msg
		e.mu.Unlock()
		e.notifyObservers()
		return "", "", false, derr.New(derr.CodeValidation, 400, msg, nil)
	}
	gwURL := string(e.gatewayURL)
	tok := string(e.workerToken)
	hasDetected := len(e.detectedGPUs) > 0
	e.mu.Unlock()
	return gwURL, tok, hasDetected, nil
}

func (e *Engine) applyStartParams(p StartParams) error {
	parsedMode, parsedModels, hasModelSel, parsedBackends, err := e.validateStartParams(p)
	if err != nil {
		e.setLastError(err.Error())
		return err
	}
	var normGW string
	if strings.TrimSpace(p.GatewayURL) != "" {
		normGW, err = e.validateAndNormalizeGateway(p.GatewayURL)
		if err != nil {
			e.setLastError(err.Error())
			return err
		}
	}

	e.mu.Lock()
	e.applyStartIdentityFieldsLocked(p, normGW)
	e.applyStartRoutingAndScheduleLocked(p, parsedMode, parsedModels, hasModelSel, parsedBackends)
	syncBackends := p.EnabledBackendsSet || len(p.EnabledBackends) > 0
	e.mu.Unlock()
	if syncBackends {
		e.syncSoloEnabledBackends()
	}
	return nil
}

func (e *Engine) applyStartRoutingAndScheduleLocked(
	p StartParams,
	parsedMode nodecore.ModelSelectionMode,
	parsedModels []nodecore.ModelID,
	hasModelSel bool,
	parsedBackends []nodecore.EngineBackend,
) {
	if sched, err := nodecore.ParseIdleMode(p.ScheduleMode); err == nil && strings.TrimSpace(p.ScheduleMode) != "" {
		e.sched.scheduleMode = sched
		e.sched.scheduleConfigured = true
	}
	if p.IdleThresholdSec > 0 {
		e.sched.idleThresholdSec = ClampIdleThreshold(p.IdleThresholdSec)
	}
	if hasModelSel {
		e.modelMode = parsedMode
		if parsedMode == nodecore.ModelModeMulti || len(parsedModels) > 0 {
			e.selectedModels = parsedModels
		}
	}
	if p.EnabledBackendsSet || len(p.EnabledBackends) > 0 {
		e.enabledBackendsSet = true
		e.enabledBackends = parsedBackends
	}
}

func (e *Engine) validateStartParams(p StartParams) (nodecore.ModelSelectionMode, []nodecore.ModelID, bool, []nodecore.EngineBackend, error) {
	if strings.TrimSpace(p.ScheduleMode) != "" {
		if _, err := nodecore.ParseIdleMode(p.ScheduleMode); err != nil {
			return "", nil, false, nil, err
		}
	}
	var parsedBackends []nodecore.EngineBackend
	if p.EnabledBackendsSet || len(p.EnabledBackends) > 0 {
		normBackends, err := NormalizeBackendList(p.EnabledBackends)
		if err != nil {
			return "", nil, false, nil, err
		}
		parsedBackends = make([]nodecore.EngineBackend, len(normBackends))
		for i, b := range normBackends {
			parsedBackends[i] = nodecore.EngineBackend(b)
		}
	}
	if !p.ModelSelectionSet && strings.TrimSpace(p.ModelMode) == "" {
		return "", nil, false, parsedBackends, nil
	}
	modeRaw := p.ModelMode
	if strings.TrimSpace(modeRaw) == "" {
		modeRaw = protocol.ModelModeAuto
	}
	normMode, normModels, err := nodecore.ParseModelSelection(modeRaw, p.SelectedModels)
	if err != nil {
		return "", nil, false, nil, err
	}
	return normMode, nodecore.ParseModelIDList(normModels), true, parsedBackends, nil
}

func (e *Engine) applyStartIdentityFieldsLocked(p StartParams, normGW string) {
	if normGW != "" {
		if nodecore.GatewayURL(normGW) != e.gatewayURL {
			e.gatewayPinned = true
		}
		e.gatewayURL = nodecore.GatewayURL(normGW)
	}
	if nextTok := strings.TrimSpace(p.WorkerToken); nextTok != "" {
		if nodecore.WorkerToken(nextTok) != e.workerToken {
			e.accountEmail = ""
		}
		e.workerToken = nodecore.WorkerToken(nextTok)
	}
	if strings.TrimSpace(p.WorkerName) != "" {
		e.workerName = strings.TrimSpace(p.WorkerName)
	}
	if len(p.SelectedIDs) > 0 {
		e.selectedIDs = append([]string(nil), p.SelectedIDs...)
	}
}

func (e *Engine) prepareLaunchState() ([]protocol.GpuInfo, string, error) {
	e.mu.Lock()
	if e.machineID.IsZero() {
		msg := "HardwareProbeError: unable to determine deterministic machine fingerprint"
		e.status = StatusProbeError
		e.lastError = msg
		e.mu.Unlock()
		e.notifyObservers()
		return nil, "", derr.New(derr.CodeNoVulkanGPU, 422, msg, nil)
	}
	if len(e.selectedIDs) == 0 {
		msg := "select at least one GPU before starting"
		e.lastError = msg
		e.mu.Unlock()
		e.notifyObservers()
		return nil, "", derr.New(derr.CodeValidation, 400, msg, nil)
	}
	chosen, _ := matchSelectedGPUs(e.detectedGPUs, e.selectedIDs)
	if len(chosen) == 0 {
		msg := "none of the selected GPUs were detected on this machine"
		e.status = StatusProbeError
		e.lastError = msg
		e.mu.Unlock()
		e.notifyObservers()
		return nil, "", derr.New(derr.CodeNoVulkanGPU, 422, msg, nil)
	}

	e.sched.manualPaused = false
	e.sched.autoPaused = false
	e.sched.pauseDraining = false
	e.poolID = ""
	e.poolRole = ""
	e.meshRole = ""
	e.executionMode = ""
	e.soloStatus = SoloStatusIdle
	e.soloModelID = ""
	e.preDownloadModelID = ""
	e.preDownloadPct = 0
	e.preDownloadIndex = 0
	e.preDownloadTotal = 0
	e.activeModelID = ""
	e.waitingReason = ""
	e.missingVramMiB = 0
	e.orderBookRank = 0
	e.lastError = ""
	authCancel := e.clearPendingBrowserAuthLocked()
	wName := e.workerName
	e.mu.Unlock()
	cancelIfNonNil(authCancel)
	return chosen, wName, nil
}

func matchSelectedGPUs(detected []protocol.GpuInfo, selectedIDs []string) ([]protocol.GpuInfo, []string) {
	var gpus []protocol.GpuInfo
	var ids []string
	for _, id := range selectedIDs {
		for _, d := range detected {
			if strings.EqualFold(d.DeviceID, id) {
				gpus = append(gpus, d)
				ids = append(ids, d.DeviceID)
				break
			}
		}
	}
	return gpus, ids
}

func (e *Engine) Stop(reasonLog string) {
	e.lifecycleMu.Lock()
	e.mu.Lock()
	bootCancel := e.bootCancel
	var waitStart chan struct{}
	if e.startInFlight {
		waitStart = e.lifecycleOpDone
	}
	e.bootCancel = nil
	e.lifecycleOpDone = nil
	e.startInFlight = false
	e.runGen++
	loopDone := e.loopDone
	e.loopDone = nil
	cancel, drainCancel, soloCancel, meshPeerCancel, ts, wasRunning := e.detachActiveRunLocked()
	e.resetStoppedFieldsLocked()
	e.mu.Unlock()
	e.lifecycleMu.Unlock()

	cancelIfNonNil(bootCancel)
	if waitStart != nil {
		<-waitStart
	}
	e.cleanupStoppedRun(cancel, drainCancel, soloCancel, meshPeerCancel, ts, "engine_stop")
	if loopDone != nil {
		<-loopDone
	}
	e.notifyObservers()
	if wasRunning && reasonLog != "" {
		e.addLog("%s", reasonLog)
	}
}

func (e *Engine) abortLoopFromWorker(gen uint64, lastErr, reasonLog string) {
	e.mu.Lock()
	if e.runGen != gen {
		e.mu.Unlock()
		return
	}
	e.runGen++
	e.loopDone = nil
	cancel, drainCancel, soloCancel, meshPeerCancel, ts, wasRunning := e.detachActiveRunLocked()
	if lastErr != "" {
		e.lastError = lastErr
	}
	e.resetStoppedFieldsLocked()
	e.mu.Unlock()

	e.cleanupStoppedRun(cancel, drainCancel, soloCancel, meshPeerCancel, ts, "loop_abort")
	e.notifyObservers()
	if wasRunning && reasonLog != "" {
		e.addLog("%s", reasonLog)
	}
}

func (e *Engine) cleanupStoppedRun(
	cancel, drainCancel, soloCancel, meshPeerCancel context.CancelFunc,
	ts *tunnelStreams,
	reason string,
) {
	cancelIfNonNil(cancel)
	cancelIfNonNil(drainCancel)
	cancelIfNonNil(soloCancel)
	cancelIfNonNil(meshPeerCancel)
	if ts != nil {
		ts.closeAll()
	}
	e.stopMeshPeerModel(reason)
	e.stopSoloEngine(reason)
	e.stopLocalRPCServer()
}

func (e *Engine) detachActiveRunLocked() (context.CancelFunc, context.CancelFunc, context.CancelFunc, context.CancelFunc, *tunnelStreams, bool) {
	cancel := e.cancelRun
	drainCancel := e.sched.drainCancel
	soloCancel := e.sup.soloCancel
	meshPeerCancel := e.sup.meshPeerCancel
	ts := e.tunnelCoord.activeStreams
	wasRunning := e.running
	e.runCtx = nil
	e.cancelRun = nil
	e.sched.drainCancel = nil
	e.sup.soloCancel = nil
	e.sup.meshPeerCancel = nil
	e.sup.rpcGen++
	e.sup.soloGen++
	e.sup.meshPeerGen++
	e.sched.drainGen++
	e.tunnelCoord.activeSendJSON = nil
	e.tunnelCoord.activeStreams = nil
	e.runtimeDir = ""
	e.sup.localPort = 0
	e.sup.reservedRPCPort = 0
	e.sup.activeGPUs = nil
	return cancel, drainCancel, soloCancel, meshPeerCancel, ts, wasRunning
}

func cancelIfNonNil(cancel context.CancelFunc) {
	if cancel != nil {
		cancel()
	}
}

func (e *Engine) Shutdown() {
	e.CancelBrowserLogin()
	e.Stop("Worker daemon shutting down.")
}

func (e *Engine) resetStoppedFieldsLocked() {
	e.running = false
	e.sched.manualPaused = false
	e.sched.autoPaused = false
	e.sched.pauseDraining = false
	e.status = "STOPPED"
	e.advanceSessionStateLocked(nodecore.WorkerClosed)
	e.poolID = ""
	e.poolRole = ""
	e.meshRole = ""
	e.executionMode = ""
	e.soloStatus = SoloStatusIdle
	e.soloModelID = ""
	e.preDownloadModelID = ""
	e.preDownloadPct = 0
	e.preDownloadIndex = 0
	e.preDownloadTotal = 0
	e.activeModelID = ""
	e.waitingReason = ""
	e.missingVramMiB = 0
	e.orderBookRank = 0
	e.assignedLayers = 0
	e.sharePct = 0
}

func (e *Engine) resetWorkerStatusAfterSoloLocked() {
	if !e.running {
		return
	}
	if e.sched.pauseDraining {
		e.status = StatusPauseDraining
		return
	}
	if paused, _ := e.effectivePauseLocked(); paused {
		e.status = "PAUSED"
		return
	}
	if e.tunnelCoord.activeSendJSON != nil {
		e.status = "CONNECTED"
		return
	}
	e.status = "STARTING"
}
