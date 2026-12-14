package workerhttp

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"strings"

	"github.com/mathmach/gpu-grid-worker/pkg/application/worker"
	"github.com/mathmach/gpu-grid-worker/pkg/domain/derr"
	"github.com/mathmach/gpu-grid-worker/pkg/domain/nodecore"
	"github.com/mathmach/gpu-grid-worker/pkg/presentation/workeri18n"
)

type ConfigResponse struct {
	GatewayURL        string   `json:"gatewayUrl"`
	GatewayPinned     bool     `json:"gatewayPinned"`
	WorkerName        string   `json:"workerName"`
	AccountEmail      string   `json:"accountEmail,omitempty"`
	HasWorkerToken    bool     `json:"hasWorkerToken"`
	SelectedIDs       []string `json:"selectedIds"`
	ScheduleMode      string   `json:"scheduleMode"`
	IdleThresholdSec  int      `json:"idleThresholdSec"`
	ManualPaused      bool     `json:"manualPaused"`
	PauseDraining     bool     `json:"pauseDraining"`
	ModelMode         string   `json:"modelMode"`
	SelectedModels    []string `json:"selectedModels"`
	EnabledBackends   []string `json:"enabledBackends"`
	SupportedBackends []string `json:"supportedBackends"`
	SoloEngineStatus  string   `json:"soloEngineStatus"`
	SoloModelID       string   `json:"soloModelId"`
	Language          string   `json:"language"`
	UIMode            string   `json:"uiMode"`
}

type configPatch struct {
	GatewayURL         *string   `json:"gatewayUrl"`
	GatewayPinned      *bool     `json:"gatewayPinned"`
	WorkerToken        *string   `json:"workerToken"`
	WorkerName         *string   `json:"workerName"`
	SelectedIDs        *[]string `json:"selectedIds"`
	ScheduleMode       *string   `json:"scheduleMode"`
	IdleThresholdSec   *int      `json:"idleThresholdSec"`
	ManualPaused       *bool     `json:"manualPaused"`
	ModelMode          *string   `json:"modelMode"`
	ModelSelectionMode *string   `json:"modelSelectionMode"`
	SelectedModels     *[]string `json:"selectedModels"`
	EnabledBackends    *[]string `json:"enabledBackends"`
	Language           *string   `json:"language"`
	UIMode             *string   `json:"uiMode"`
}

func (h *Handler) handleUpdateConfig(rw http.ResponseWriter, req *http.Request) {
	if !hasJSONContentType(req.Header.Get("Content-Type")) {
		workeri18n.WriteError(rw, req, h.logger, derr.New(derr.CodeValidation, http.StatusUnsupportedMediaType, "Content-Type application/json is required", nil))
		return
	}
	patch, err := decodeConfigPatch(rw, req)
	if err != nil {
		workeri18n.WriteError(rw, req, h.logger, err)
		return
	}
	upd, err := buildUpdateSettings(patch)
	if err != nil {
		workeri18n.WriteError(rw, req, h.logger, err)
		return
	}
	if err := h.eng.ApplySettings(upd); err != nil {
		workeri18n.WriteError(rw, req, h.logger, err)
		return
	}
	workeri18n.WriteJSON(rw, h.logger, http.StatusOK, h.buildConfigResponse(h.eng.Snapshot()))
}

func hasJSONContentType(raw string) bool {
	mediaType, _, err := mime.ParseMediaType(strings.TrimSpace(raw))
	return err == nil && strings.EqualFold(mediaType, "application/json")
}

func decodeConfigPatch(rw http.ResponseWriter, req *http.Request) (configPatch, error) {
	var patch configPatch
	if req.Body == nil {
		return patch, derr.New(derr.CodeValidation, http.StatusBadRequest, "request JSON body is required", nil)
	}
	rawBody, err := io.ReadAll(http.MaxBytesReader(rw, req.Body, 64<<10))
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			return patch, derr.New(derr.CodeValidation, http.StatusRequestEntityTooLarge, "configuration payload exceeds 64 KiB limit", nil)
		}
		return patch, derr.New(derr.CodeValidation, http.StatusBadRequest, "invalid configuration JSON payload", nil)
	}
	if err := rejectExplicitNullJSONFields(rawBody); err != nil {
		return patch, err
	}
	dec := json.NewDecoder(bytes.NewReader(rawBody))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&patch); err != nil {
		return patch, derr.New(derr.CodeValidation, http.StatusBadRequest, "invalid configuration JSON payload", nil)
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return patch, derr.New(derr.CodeValidation, http.StatusBadRequest, "unexpected trailing JSON data", nil)
	}
	return patch, nil
}

func rejectExplicitNullJSONFields(rawBody []byte) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(rawBody, &fields); err != nil {
		return derr.New(derr.CodeValidation, http.StatusBadRequest, "invalid configuration JSON payload", nil)
	}
	for key, val := range fields {
		if bytes.Equal(bytes.TrimSpace(val), []byte("null")) {
			return derr.Validationf(derr.CodeValidation, "configuration field %q cannot be null", key)
		}
	}
	return nil
}

func buildUpdateSettings(patch configPatch) (worker.UpdateSettings, error) {
	var upd worker.UpdateSettings
	applyPatchIdentity(&upd, patch)
	applyPatchSchedule(&upd, patch)
	applyPatchAppearance(&upd, patch)
	if err := applyPatchModelAndBackends(&upd, patch); err != nil {
		return upd, err
	}
	return upd, nil
}

func applyPatchIdentity(upd *worker.UpdateSettings, patch configPatch) {
	if patch.GatewayURL != nil {
		upd.GatewayURLSet = true
		upd.GatewayURL = *patch.GatewayURL
	}
	upd.GatewayPinned = patch.GatewayPinned
	if patch.WorkerToken != nil {
		upd.WorkerTokenSet = true
		upd.WorkerToken = *patch.WorkerToken
	}
	if patch.WorkerName != nil {
		upd.WorkerNameSet = true
		upd.WorkerName = *patch.WorkerName
	}
	if patch.SelectedIDs != nil {
		upd.SelectedIDsSet = true
		upd.SelectedIDs = append([]string(nil), (*patch.SelectedIDs)...)
	}
}

func applyPatchSchedule(upd *worker.UpdateSettings, patch configPatch) {
	if patch.ScheduleMode != nil {
		upd.ScheduleModeSet = true
		upd.ScheduleMode = *patch.ScheduleMode
	}
	if patch.IdleThresholdSec != nil {
		upd.IdleThresholdSet = true
		upd.IdleThresholdSec = *patch.IdleThresholdSec
	}
	upd.ManualPaused = patch.ManualPaused
}

func applyPatchAppearance(upd *worker.UpdateSettings, patch configPatch) {
	if patch.Language != nil {
		upd.LanguageSet = true
		upd.Language = *patch.Language
	}
	if patch.UIMode != nil {
		upd.UIModeSet = true
		upd.UIMode = *patch.UIMode
	}
}

func applyPatchModelAndBackends(upd *worker.UpdateSettings, patch configPatch) error {
	rawMode, err := resolvePatchedModelMode(patch.ModelMode, patch.ModelSelectionMode)
	if err != nil {
		return err
	}
	if rawMode != nil {
		upd.ModelModeSet = true
		upd.ModelMode = *rawMode
	}
	if patch.SelectedModels != nil {
		upd.SelectedModelsSet = true
		upd.SelectedModels = append([]string(nil), (*patch.SelectedModels)...)
	}
	if patch.EnabledBackends != nil {
		upd.BackendsSet = true
		upd.EnabledBackends = append([]string(nil), (*patch.EnabledBackends)...)
	}
	return nil
}

func resolvePatchedModelMode(primary, alias *string) (*string, error) {
	if primary == nil {
		return alias, nil
	}
	if alias == nil {
		return primary, nil
	}
	if !strings.EqualFold(strings.TrimSpace(*primary), strings.TrimSpace(*alias)) {
		return nil, derr.New(derr.CodeValidation, http.StatusBadRequest, "conflicting modelMode and modelSelectionMode values", nil)
	}
	return primary, nil
}

func (h *Handler) buildConfigResponse(snap worker.StatusSnapshot) ConfigResponse {
	return ConfigResponse{
		GatewayURL:        snap.GatewayURL,
		GatewayPinned:     snap.GatewayPinned,
		WorkerName:        snap.WorkerName,
		AccountEmail:      snap.AccountEmail,
		HasWorkerToken:    strings.TrimSpace(snap.WorkerToken) != "",
		SelectedIDs:       nonNilStrings(snap.SelectedIDs),
		ScheduleMode:      snap.ScheduleMode,
		IdleThresholdSec:  snap.IdleThresholdSec,
		ManualPaused:      snap.ManualPaused,
		PauseDraining:     nodecore.IsPauseDrainingStatus(snap.PauseDraining, snap.Status),
		ModelMode:         snap.ModelMode,
		SelectedModels:    nonNilStrings(snap.SelectedModels),
		EnabledBackends:   nonNilStrings(snap.EnabledBackends),
		SupportedBackends: nonNilStrings(snap.SupportedBackends),
		SoloEngineStatus:  cmp.Or(strings.TrimSpace(snap.SoloEngineStatus), worker.SoloStatusIdle),
		SoloModelID:       snap.SoloModelID,
		Language:          snap.Language,
		UIMode:            snap.UIMode,
	}
}
