package worker

import (
	"context"
	"strings"

	"github.com/mathmach/gpu-grid-worker/pkg/domain/derr"
	"github.com/mathmach/gpu-grid-worker/pkg/domain/nodecore"
	"github.com/mathmach/gpu-grid-worker/pkg/protocol"
)

type mutableConfigState struct {
	language           string
	uiMode             nodecore.WorkerUIMode
	gatewayURL         nodecore.GatewayURL
	gatewayPinned      bool
	workerToken        nodecore.WorkerToken
	accountEmail       string
	workerName         string
	selectedIDs        []string
	scheduleMode       nodecore.WorkerScheduleMode
	scheduleConfigured bool
	idleThresholdSec   int
	manualPaused       bool
	modelMode          nodecore.ModelSelectionMode
	selectedModels     []nodecore.ModelID
	enabledBackends    []nodecore.EngineBackend
	enabledBackendsSet bool
}

type settingsCommitEffects struct {
	backendsChanged bool
	modelsChanged   bool
	schedChanged    bool
	unpinnedGateway bool
	prevPaused      bool
	wasDraining     bool
	backends        []string
	modelMode       string
	selectedModels  []string
	sendFn          func(protocol.ControlMsg) error
	persistedConfig PersistedConfig
}

func wantsScheduleMutation(s UpdateSettings) bool {
	return s.ScheduleModeSet || strings.TrimSpace(s.ScheduleMode) != "" || s.IdleThresholdSet || s.IdleThresholdSec != 0 || s.ManualPaused != nil
}

func wantsRunningLockedMutation(s UpdateSettings) bool {
	return s.GatewayURLSet || strings.TrimSpace(s.GatewayURL) != "" || s.GatewayPinned != nil ||
		s.WorkerTokenSet || strings.TrimSpace(s.WorkerToken) != "" ||
		s.WorkerNameSet || strings.TrimSpace(s.WorkerName) != "" ||
		s.SelectedIDsSet || len(s.SelectedIDs) > 0
}

func (e *Engine) captureMutableConfigLocked() mutableConfigState {
	return mutableConfigState{
		language:           e.language,
		uiMode:             e.uiMode,
		gatewayURL:         e.gatewayURL,
		gatewayPinned:      e.gatewayPinned,
		workerToken:        e.workerToken,
		accountEmail:       e.accountEmail,
		workerName:         e.workerName,
		selectedIDs:        append([]string(nil), e.selectedIDs...),
		scheduleMode:       e.sched.scheduleMode,
		scheduleConfigured: e.sched.scheduleConfigured,
		idleThresholdSec:   e.sched.idleThresholdSec,
		manualPaused:       e.sched.manualPaused,
		modelMode:          e.modelMode,
		selectedModels:     append([]nodecore.ModelID(nil), e.selectedModels...),
		enabledBackends:    append([]nodecore.EngineBackend(nil), e.enabledBackends...),
		enabledBackendsSet: e.enabledBackendsSet,
	}
}

func (e *Engine) restoreMutableConfigLocked(st mutableConfigState) {
	e.language = st.language
	e.uiMode = st.uiMode
	e.gatewayURL = st.gatewayURL
	e.gatewayPinned = st.gatewayPinned
	e.workerToken = st.workerToken
	e.accountEmail = st.accountEmail
	e.workerName = st.workerName
	e.selectedIDs = append([]string(nil), st.selectedIDs...)
	e.sched.scheduleMode = st.scheduleMode
	e.sched.scheduleConfigured = st.scheduleConfigured
	e.sched.idleThresholdSec = st.idleThresholdSec
	e.sched.manualPaused = st.manualPaused
	e.modelMode = st.modelMode
	e.selectedModels = append([]nodecore.ModelID(nil), st.selectedModels...)
	e.enabledBackends = append([]nodecore.EngineBackend(nil), st.enabledBackends...)
	e.enabledBackendsSet = st.enabledBackendsSet
}

type configWriteReq struct {
	cfg  PersistedConfig
	done chan error
}

func (e *Engine) saveConfigSync(cfg PersistedConfig) error {
	if e.configStore == nil {
		return nil
	}
	req := configWriteReq{cfg: cfg, done: make(chan error, 1)}
	e.cfgWriteMu.Lock()
	e.cfgWriteQueue = append(e.cfgWriteQueue, req)
	if !e.cfgWriterActive {
		e.cfgWriterActive = true
		go e.runConfigWriterLoop()
	}
	e.cfgWriteMu.Unlock()
	return <-req.done
}

func (e *Engine) runConfigWriterLoop() {
	for {
		e.cfgWriteMu.Lock()
		if len(e.cfgWriteQueue) == 0 {
			e.cfgWriterActive = false
			e.cfgWriteMu.Unlock()
			return
		}
		req := e.cfgWriteQueue[0]
		copy(e.cfgWriteQueue, e.cfgWriteQueue[1:])
		e.cfgWriteQueue[len(e.cfgWriteQueue)-1] = configWriteReq{}
		e.cfgWriteQueue = e.cfgWriteQueue[:len(e.cfgWriteQueue)-1]
		e.cfgWriteMu.Unlock()

		req.done <- e.configStore.SaveConfig(req.cfg)
	}
}

func (e *Engine) ApplySettings(settings UpdateSettings) error {
	schedMut := wantsScheduleMutation(settings)
	var idleNow int
	if schedMut {
		idleNow = e.sampleIdleSeconds()
	}

	normGW, err := e.prevalidateGatewaySetting(settings)
	if err != nil {
		return err
	}

	prev, commitGen, effects, err := e.commitSettingsInMemory(settings, normGW, schedMut)
	if err != nil {
		return err
	}
	if saveErr := e.saveConfigSync(effects.persistedConfig); saveErr != nil {
		e.rollbackSettingsCommit(prev, commitGen)
		return derr.Wrap(derr.CodeInternal, 500, "failed to persist worker configuration", saveErr)
	}
	return e.dispatchPostCommitEffects(effects, idleNow)
}

func (e *Engine) prevalidateGatewaySetting(s UpdateSettings) (string, error) {
	if !s.GatewayURLSet && strings.TrimSpace(s.GatewayURL) == "" {
		return "", nil
	}
	if strings.TrimSpace(s.GatewayURL) == "" {
		return "", derr.New(derr.CodeValidation, 400, "gatewayUrl cannot be empty", nil)
	}
	return e.validateAndNormalizeGateway(s.GatewayURL)
}

func (e *Engine) commitSettingsInMemory(
	s UpdateSettings,
	normGW string,
	schedMut bool,
) (mutableConfigState, uint64, settingsCommitEffects, error) {
	e.settingsMu.Lock()
	defer e.settingsMu.Unlock()

	e.mu.Lock()
	defer e.mu.Unlock()
	if e.running && wantsRunningLockedMutation(s) {
		return mutableConfigState{}, 0, settingsCommitEffects{}, derr.New(derr.CodeIllegalState, 409, "stop the worker before changing gateway URL, token, name, or GPU devices", nil)
	}
	prev := e.captureMutableConfigLocked()
	prevPaused, _ := e.effectivePauseLocked()
	wasDraining := e.sched.pauseDraining

	cand, backendsChanged, modelsChanged, err := buildValidatedConfigCandidate(prev, e.detectedGPUs, s, normGW)
	if err != nil {
		return mutableConfigState{}, 0, settingsCommitEffects{}, err
	}

	e.restoreMutableConfigLocked(cand)
	e.cfgCommitGen++
	commitGen := e.cfgCommitGen
	effects := settingsCommitEffects{
		backendsChanged: backendsChanged,
		modelsChanged:   modelsChanged,
		schedChanged:    schedMut,
		unpinnedGateway: prev.gatewayPinned && !cand.gatewayPinned,
		prevPaused:      prevPaused,
		wasDraining:     wasDraining,
		backends:        e.effectiveBackendsLocked(),
		modelMode:       string(e.modelMode),
		selectedModels:  nodecore.ModelIDStrings(e.selectedModels),
		sendFn:          e.tunnelCoord.activeSendJSON,
		persistedConfig: e.buildPersistedConfigLocked(),
	}
	return prev, commitGen, effects, nil
}

func (e *Engine) rollbackSettingsCommit(prev mutableConfigState, commitGen uint64) {
	e.settingsMu.Lock()
	e.mu.Lock()
	if e.cfgCommitGen == commitGen {
		e.restoreMutableConfigLocked(prev)
		e.cfgCommitGen++
	}
	e.mu.Unlock()
	e.settingsMu.Unlock()
}

func (e *Engine) dispatchPostCommitEffects(fx settingsCommitEffects, idleNow int) error {
	if fx.unpinnedGateway {
		e.RefreshNetworkBootstrap(context.Background())
	}
	if fx.backendsChanged {
		e.syncSoloEnabledBackends()
		fx.backends = e.refreshEffectiveBackendsFromSupervisor()
		e.reconcileIdleRPCForBackends(fx.backends)
	}
	if fx.schedChanged {
		plan := e.buildCommittedSchedulePlan(fx.prevPaused, fx.wasDraining, idleNow)
		if plan.logUnavailable {
			e.logIdleBackendUnavailable()
		}
		e.executePauseTransition(plan, false)
	}
	var sendErr error
	if (fx.modelsChanged || fx.backendsChanged) && fx.sendFn != nil {
		wireMode, wireModels := canonicalWireModelSelection(fx.modelMode, fx.selectedModels)
		if err := fx.sendFn(protocol.ControlMsg{
			Type:              protocol.ControlUpdateModels,
			ModelMode:         wireMode,
			SelectedModels:    wireModels,
			SupportedBackends: fx.backends,
		}); err != nil {
			e.logger.Warn("worker_update_models_send_failed", "error", err.Error())
			sendErr = err
		} else if fx.modelsChanged {
			e.addLog("Model routing updated live -> mode=%s models=%v", strings.ToUpper(wireMode), wireModels)
		}
	}
	e.notifyObservers()
	return sendErr
}

func (e *Engine) refreshEffectiveBackendsFromSupervisor() []string {
	e.mu.Lock()
	curDir := e.runtimeDir
	e.mu.Unlock()
	if curDir == "" {
		curDir = e.ResolveExistingRuntimeDir()
	}
	probed := e.probeBackendsForRuntime(curDir)
	e.mu.Lock()
	e.boot.probedBackends = probed
	effective := e.effectiveBackendsLocked()
	e.mu.Unlock()
	return effective
}

func buildValidatedConfigCandidate(
	prev mutableConfigState,
	detected []protocol.GpuInfo,
	s UpdateSettings,
	normGW string,
) (mutableConfigState, bool, bool, error) {
	cand := prev
	if err := applyValidatedIdentityAndAppearance(&cand, detected, s, normGW); err != nil {
		return cand, false, false, err
	}
	if err := applyValidatedScheduleCandidate(&cand, s); err != nil {
		return cand, false, false, err
	}
	modelsChanged, err := applyValidatedModelsCandidate(&cand, s)
	if err != nil {
		return cand, false, false, err
	}
	backendsChanged, err := applyValidatedBackendsCandidate(&cand, s)
	if err != nil {
		return cand, false, false, err
	}
	return cand, backendsChanged, modelsChanged, nil
}

func applyValidatedIdentityAndAppearance(cand *mutableConfigState, detected []protocol.GpuInfo, s UpdateSettings, normGW string) error {
	if normGW != "" {
		if nodecore.GatewayURL(normGW) != cand.gatewayURL {
			cand.gatewayPinned = true
		}
		cand.gatewayURL = nodecore.GatewayURL(normGW)
	}
	if s.GatewayPinned != nil {
		cand.gatewayPinned = *s.GatewayPinned
	}
	if err := applyValidatedTokenAndName(cand, s); err != nil {
		return err
	}
	if s.SelectedIDsSet || len(s.SelectedIDs) > 0 {
		devs, err := validateSelectedDeviceIDs(detected, s.SelectedIDs)
		if err != nil {
			return err
		}
		cand.selectedIDs = devs
	}
	return applyValidatedLocaleAndUI(cand, s)
}

func applyValidatedTokenAndName(cand *mutableConfigState, s UpdateSettings) error {
	if s.WorkerTokenSet || strings.TrimSpace(s.WorkerToken) != "" {
		tok := strings.TrimSpace(s.WorkerToken)
		if tok == "" {
			return derr.New(derr.CodeValidation, 400, "workerToken cannot be empty", nil)
		}
		if nodecore.WorkerToken(tok) != cand.workerToken {
			cand.accountEmail = ""
		}
		cand.workerToken = nodecore.WorkerToken(tok)
	}
	if s.WorkerNameSet || strings.TrimSpace(s.WorkerName) != "" {
		name := strings.TrimSpace(s.WorkerName)
		if name == "" {
			return derr.New(derr.CodeValidation, 400, "workerName cannot be empty", nil)
		}
		cand.workerName = name
	}
	return nil
}

func applyValidatedLocaleAndUI(cand *mutableConfigState, s UpdateSettings) error {
	if s.LanguageSet || strings.TrimSpace(s.Language) != "" {
		lang, err := nodecore.ParseWorkerLanguage(s.Language)
		if err != nil {
			return err
		}
		cand.language = lang
	}
	if s.UIModeSet || strings.TrimSpace(s.UIMode) != "" {
		ui, err := nodecore.ParseWorkerUIMode(s.UIMode)
		if err != nil {
			return err
		}
		cand.uiMode = ui
	}
	return nil
}

func validateSelectedDeviceIDs(detected []protocol.GpuInfo, raw []string) ([]string, error) {
	if len(raw) == 0 {
		return []string{}, nil
	}
	seen := make(map[string]bool, len(raw))
	out := make([]string, 0, len(raw))
	for _, id := range raw {
		trimmed := strings.TrimSpace(id)
		if trimmed == "" {
			return nil, derr.New(derr.CodeValidation, 400, "selectedIds cannot contain empty device IDs", nil)
		}
		resolved, ok := matchDetectedOrAcceptUnprobed(detected, trimmed)
		if !ok {
			return nil, derr.Validationf(derr.CodeValidation, "unknown GPU device ID %q", trimmed)
		}
		key := strings.ToLower(resolved)
		if !seen[key] {
			seen[key] = true
			out = append(out, resolved)
		}
	}
	return out, nil
}

func matchDetectedOrAcceptUnprobed(detected []protocol.GpuInfo, id string) (string, bool) {
	if len(detected) == 0 {
		return id, true
	}
	for _, d := range detected {
		if strings.EqualFold(d.DeviceID, id) {
			return d.DeviceID, true
		}
	}
	return "", false
}

func applyValidatedScheduleCandidate(cand *mutableConfigState, s UpdateSettings) error {
	if s.ScheduleModeSet || strings.TrimSpace(s.ScheduleMode) != "" {
		if strings.TrimSpace(s.ScheduleMode) == "" {
			return derr.New(derr.CodeValidation, 400, "scheduleMode cannot be empty", nil)
		}
		sched, err := nodecore.ParseIdleMode(s.ScheduleMode)
		if err != nil {
			return err
		}
		cand.scheduleMode = sched
		cand.scheduleConfigured = true
	}
	if s.IdleThresholdSet || s.IdleThresholdSec != 0 {
		if s.IdleThresholdSec < MinIdleThresholdSec || s.IdleThresholdSec > MaxIdleThresholdSec {
			return derr.New(derr.CodeValidation, 400, "idleThresholdSec must be between 15 and 3600", nil)
		}
		cand.idleThresholdSec = s.IdleThresholdSec
	}
	if s.ManualPaused != nil {
		cand.manualPaused = *s.ManualPaused
	}
	return nil
}

func applyValidatedModelsCandidate(cand *mutableConfigState, s UpdateSettings) (bool, error) {
	if !s.ModelSelectionSet && !s.ModelModeSet && !s.SelectedModelsSet {
		return false, nil
	}
	mode := string(cand.modelMode)
	if s.ModelModeSet {
		if strings.TrimSpace(s.ModelMode) == "" {
			return false, derr.New(derr.CodeValidation, 400, "modelMode cannot be empty", nil)
		}
		mode = s.ModelMode
	} else if s.ModelSelectionSet {
		mode = s.ModelMode
	}
	sel := resolveCandidateSelectedModels(nodecore.ModelIDStrings(cand.selectedModels), s)
	normMode, normSel, err := parseModelPreferencesPreservingSelection(mode, sel)
	if err != nil {
		return false, err
	}
	cand.modelMode = normMode
	cand.selectedModels = nodecore.ParseModelIDList(normSel)
	return true, nil
}

func resolveCandidateSelectedModels(existing []string, s UpdateSettings) []string {
	if s.SelectedModelsSet {
		return s.SelectedModels
	}
	if s.ModelSelectionSet {
		role, err := nodecore.ParseServingRole(s.ModelMode)
		if err != nil || role == nodecore.ModelModeMulti || len(s.SelectedModels) > 0 {
			return s.SelectedModels
		}
	}
	return existing
}

func parseModelPreferencesPreservingSelection(rawMode string, rawModels []string) (nodecore.ModelSelectionMode, []string, error) {
	role, err := nodecore.ParseServingRole(rawMode)
	if err != nil {
		return "", nil, err
	}
	cleaned := nodecore.DeduplicateNormalizedModels(rawModels)
	if role == nodecore.ModelModeMulti && len(cleaned) == 0 {
		return "", nil, derr.New(derr.CodeValidation, 400, "multi serving role requires at least one selected model", nil)
	}
	return role, cleaned, nil
}

func canonicalWireModelSelection(mode string, selected []string) (string, []string) {
	if normMode, normModels, err := nodecore.ParseModelSelection(mode, selected); err == nil {
		return string(normMode), normModels
	}
	return mode, append([]string(nil), selected...)
}

func applyValidatedBackendsCandidate(cand *mutableConfigState, s UpdateSettings) (bool, error) {
	if !s.BackendsSet {
		return false, nil
	}
	seen := make(map[nodecore.EngineBackend]bool, len(s.EnabledBackends))
	validated := make([]nodecore.EngineBackend, 0, len(s.EnabledBackends))
	for _, raw := range s.EnabledBackends {
		parsed, err := nodecore.ParseEngineBackend(raw)
		if err != nil {
			return false, err
		}
		if !seen[parsed] {
			seen[parsed] = true
			validated = append(validated, parsed)
		}
	}
	cand.enabledBackendsSet = true
	cand.enabledBackends = validated
	return true, nil
}
