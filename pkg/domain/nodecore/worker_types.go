package nodecore

import (
	"strings"

	"github.com/mathmach/gpu-grid-worker/pkg/domain/derr"
	"github.com/mathmach/gpu-grid-worker/pkg/domain/fsm"
)

type WorkerSessionState string

const (
	WorkerConnectedUnauth WorkerSessionState = "CONNECTED_UNAUTH"
	WorkerIdle            WorkerSessionState = "IDLE"
	WorkerInPool          WorkerSessionState = "IN_POOL"
	WorkerPauseDraining   WorkerSessionState = "PAUSE_DRAINING"
	WorkerPaused          WorkerSessionState = "PAUSED"
	WorkerQuarantined     WorkerSessionState = "QUARANTINED"
	WorkerClosed          WorkerSessionState = "CLOSED"
)

var workerSessionFSM = fsm.NewTable("worker_session", true, map[WorkerSessionState][]WorkerSessionState{
	"":                    {WorkerConnectedUnauth, WorkerClosed},
	WorkerConnectedUnauth: {WorkerIdle, WorkerPaused, WorkerQuarantined, WorkerClosed},
	WorkerIdle:            {WorkerInPool, WorkerPauseDraining, WorkerPaused, WorkerQuarantined, WorkerClosed},
	WorkerInPool:          {WorkerIdle, WorkerPauseDraining, WorkerPaused, WorkerQuarantined, WorkerClosed},
	WorkerPauseDraining:   {WorkerPaused, WorkerInPool, WorkerIdle, WorkerQuarantined, WorkerClosed},
	WorkerPaused:          {WorkerIdle, WorkerInPool, WorkerPauseDraining, WorkerQuarantined, WorkerClosed},
	WorkerQuarantined:     {WorkerIdle, WorkerInPool, WorkerPaused, WorkerClosed},
	WorkerClosed:          {WorkerConnectedUnauth},
})

func (s WorkerSessionState) CanTransitionTo(next WorkerSessionState) bool {
	return workerSessionFSM.CanTransition(s, next)
}

func (s WorkerSessionState) TransitionTo(next WorkerSessionState) (WorkerSessionState, error) {
	return workerSessionFSM.Transition(s, next)
}

type WorkerScheduleMode string

const (
	ScheduleAlways WorkerScheduleMode = "always"
	ScheduleIdle   WorkerScheduleMode = "idle"
)

func ParseIdleMode(raw string) (WorkerScheduleMode, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", string(ScheduleAlways):
		return ScheduleAlways, nil
	case string(ScheduleIdle):
		return ScheduleIdle, nil
	default:
		return "", derr.New(derr.CodeValidation, 400, "unsupported worker schedule mode; expected always or idle", map[string]any{"scheduleMode": raw})
	}
}

type ModelSelectionMode string

const (
	ModelModeAuto  ModelSelectionMode = "auto"
	ModelModeMulti ModelSelectionMode = "multi"
)

func NormalizeModelID(raw string) string {
	clean := strings.ToLower(strings.TrimSpace(raw))
	return StripModelExtension(clean)
}

func ParseServingRole(raw string) (ModelSelectionMode, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", string(ModelModeAuto):
		return ModelModeAuto, nil
	case string(ModelModeMulti):
		return ModelModeMulti, nil
	default:
		return "", derr.New(derr.CodeValidation, 400, "unsupported worker serving role; expected auto or multi", map[string]any{"modelMode": raw})
	}
}

func ParseModelSelection(rawMode string, rawModels []string) (ModelSelectionMode, []string, error) {
	role, err := ParseServingRole(rawMode)
	if err != nil {
		return "", nil, err
	}
	cleaned := DeduplicateNormalizedModels(rawModels)
	if role == ModelModeMulti {
		if len(cleaned) == 0 {
			return "", nil, derr.New(derr.CodeValidation, 400, "multi serving role requires at least one selected model", nil)
		}
		return ModelModeMulti, cleaned, nil
	}
	return ModelModeAuto, nil, nil
}

func DeduplicateNormalizedModels(rawModels []string) []string {
	seen := make(map[string]bool, len(rawModels))
	var cleaned []string
	for _, item := range rawModels {
		norm := NormalizeModelID(item)
		if norm == "" || seen[norm] {
			continue
		}
		seen[norm] = true
		cleaned = append(cleaned, norm)
	}
	return cleaned
}

func DeduplicateModelIDs(rawModels []ModelID) []ModelID {
	seen := make(map[ModelID]bool, len(rawModels))
	var cleaned []ModelID
	for _, item := range rawModels {
		norm := ModelID(NormalizeModelID(string(item)))
		if norm == "" || seen[norm] {
			continue
		}
		seen[norm] = true
		cleaned = append(cleaned, norm)
	}
	return cleaned
}

func ModelIDStrings(ids []ModelID) []string {
	if len(ids) == 0 {
		return nil
	}
	out := make([]string, len(ids))
	for i, id := range ids {
		out[i] = string(id)
	}
	return out
}

func ParseModelIDList(raw []string) []ModelID {
	norm := DeduplicateNormalizedModels(raw)
	if len(norm) == 0 {
		return nil
	}
	out := make([]ModelID, len(norm))
	for i, item := range norm {
		out[i] = ModelID(item)
	}
	return out
}

func EngineBackendStrings(backends []EngineBackend) []string {
	if len(backends) == 0 {
		return nil
	}
	out := make([]string, len(backends))
	for i, b := range backends {
		out[i] = string(b)
	}
	return out
}

func SHA256DigestStrings(digests []SHA256Digest) []string {
	if len(digests) == 0 {
		return nil
	}
	out := make([]string, len(digests))
	for i, d := range digests {
		out[i] = string(d)
	}
	return out
}

func ParseSHA256DigestList(raw []string) []SHA256Digest {
	if len(raw) == 0 {
		return nil
	}
	out := make([]SHA256Digest, 0, len(raw))
	for _, item := range raw {
		if d, err := ParseSHA256Digest(item); err == nil {
			out = append(out, d)
		} else if clean := strings.ToLower(strings.TrimSpace(item)); clean != "" {
			out = append(out, SHA256Digest(clean))
		}
	}
	return out
}

func AllowsModel(mode ModelSelectionMode, selected []string, modelID string) bool {
	target := NormalizeModelID(modelID)
	if target == "" {
		return false
	}
	role, err := ParseServingRole(string(mode))
	if err != nil {
		return false
	}
	if role == ModelModeAuto {
		return true
	}
	normSel := DeduplicateNormalizedModels(selected)
	if len(normSel) == 0 {
		return false
	}
	for _, s := range normSel {
		if s == target {
			return true
		}
	}
	return false
}

func WorkerHasCachedSHA256(cached []string, sha256Hex string) bool {
	target := strings.ToLower(strings.TrimSpace(sha256Hex))
	if target == "" {
		return false
	}
	for _, item := range cached {
		if strings.EqualFold(strings.TrimSpace(item), target) {
			return true
		}
	}
	return false
}

type WorkerUIMode string

const (
	WorkerUISimple   WorkerUIMode = "simple"
	WorkerUIAdvanced WorkerUIMode = "advanced"
)

func ParseWorkerUIMode(raw string) (WorkerUIMode, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case string(WorkerUISimple):
		return WorkerUISimple, nil
	case string(WorkerUIAdvanced):
		return WorkerUIAdvanced, nil
	default:
		return "", derr.New(derr.CodeValidation, 400, "uiMode must be simple or advanced", nil)
	}
}

func ParseWorkerLanguage(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "en", "en-us", "en-gb":
		return "en", nil
	case "pt", "pt-br":
		return "pt-BR", nil
	default:
		return "", derr.New(derr.CodeValidation, 400, "language must be en or pt-BR", nil)
	}
}

type WorkerAccountAuth struct {
	AccountEmail string
	WorkerToken  string
}

type WorkerPersistedConfig struct {
	GatewayURL       GatewayURL         `json:"gatewayUrl"`
	GatewayPinned    bool               `json:"gatewayPinned,omitempty"`
	BootstrapVersion uint64             `json:"bootstrapVersion,omitempty"`
	BootstrapURLs    []string           `json:"bootstrapUrls,omitempty"`
	WorkerToken      WorkerToken        `json:"workerToken"`
	AccountEmail     string             `json:"accountEmail,omitempty"`
	WorkerName       string             `json:"workerName"`
	Currency         DisplayCurrency    `json:"currency,omitempty"`
	SelectedIDs      []string           `json:"selectedIds"`
	ScheduleMode     WorkerScheduleMode `json:"scheduleMode,omitempty"`
	IdleThresholdSec int                `json:"idleThresholdSec,omitempty"`
	ModelMode        ModelSelectionMode `json:"modelMode,omitempty"`
	SelectedModels   []ModelID          `json:"selectedModels,omitempty"`
	EnabledBackends  []EngineBackend    `json:"enabledBackends,omitempty"`
	Language         string             `json:"language,omitempty"`
	UIMode           WorkerUIMode       `json:"uiMode,omitempty"`
}

func ExecutableFileName(base, goos string) string {
	if strings.EqualFold(strings.TrimSpace(goos), "windows") {
		return base + ".exe"
	}
	return base
}

func LlamaServerBinaryName(goos string) string {
	return ExecutableFileName("llama-server", goos)
}

func RPCServerBinaryName(goos string) string {
	return ExecutableFileName("ggml-rpc-server", goos)
}

func DiffusionServerBinaryName(goos string) string {
	return ExecutableFileName("sd-server", goos)
}

func WhisperServerBinaryName(goos string) string {
	return ExecutableFileName("whisper-server", goos)
}

type ModelFitCategory string

const (
	ModelFitSolo             ModelFitCategory = "solo"
	ModelFitMesh             ModelFitCategory = "mesh"
	ModelFitInsufficientVRAM ModelFitCategory = "insufficient_vram"
	ModelFitInsufficientDisk ModelFitCategory = "insufficient_disk"
)

type ModelFitInput struct {
	ModelSHA256    string
	FileSizeMiB    int
	TargetVRAMMiB  int
	BlockCount     int
	Task           string
	Format         string
	AllowsMesh     bool
	Components     []BundleComponent
	CheckedVRAMMiB int
	CachedDigests  []string
	DiskFreeMiB    int
	DiskFreeProbed bool
}

func ResolveModelFitCategory(in ModelFitInput) ModelFitCategory {
	neededMiB := EffectiveWeightMiB(in.FileSizeMiB, in.Components)
	if in.DiskFreeProbed && neededMiB > 0 && !modelBundleCached(in.ModelSHA256, in.Components, in.CachedDigests) && in.DiskFreeMiB < neededMiB {
		return ModelFitInsufficientDisk
	}
	if in.CheckedVRAMMiB > 0 && in.TargetVRAMMiB > 0 && in.CheckedVRAMMiB < in.TargetVRAMMiB {
		if isModelMeshFitEligible(in) {
			return ModelFitMesh
		}
		return ModelFitInsufficientVRAM
	}
	return ModelFitSolo
}

func modelBundleCached(primarySHA string, comps []BundleComponent, cached []string) bool {
	if len(comps) > 0 {
		checked := 0
		for _, comp := range comps {
			if strings.TrimSpace(comp.SHA256) == "" {
				continue
			}
			checked++
			if !WorkerHasCachedSHA256(cached, comp.SHA256) {
				return false
			}
		}
		return checked > 0
	}
	return WorkerHasCachedSHA256(cached, primarySHA)
}

func isModelMeshFitEligible(in ModelFitInput) bool {
	if in.AllowsMesh {
		return true
	}
	task, err := ParseModelTask(in.Task)
	if err != nil {
		return false
	}
	format := ModelFormat(strings.ToLower(strings.TrimSpace(in.Format)))
	return in.BlockCount > 0 && AllowsMeshTopology(task, format)
}

func IsPauseDrainingStatus(pauseDraining bool, status string) bool {
	if pauseDraining {
		return true
	}
	st := strings.ToUpper(strings.TrimSpace(status))
	return st == "PAUSE_DRAINING" || st == "DRAINING"
}

var virtualNICPrefixes = []string{
	"lo",
	"docker",
	"veth",
	"br-",
	"virbr",
	"cni",
	"flannel",
	"calico",
	"weave",
	"kube",
	"tun",
	"tap",
	"utun",
	"wg",
	"tailscale",
	"zerotier",
	"vboxnet",
	"vmnet",
	"wsl",
	"vethernet",
}

func IsVirtualNetworkInterface(name string) bool {
	lower := strings.ToLower(strings.TrimSpace(name))
	for _, prefix := range virtualNICPrefixes {
		if strings.HasPrefix(lower, prefix) {
			return true
		}
	}
	return false
}
