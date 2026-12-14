package workerhttp

import (
	"cmp"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/mathmach/gpu-grid-worker/pkg/application/worker"
	"github.com/mathmach/gpu-grid-worker/pkg/domain/derr"
	"github.com/mathmach/gpu-grid-worker/pkg/domain/nodecore"
	"github.com/mathmach/gpu-grid-worker/pkg/presentation/workeri18n"
)

const LocalIPCAuthHeader = "X-Grid-Worker-Local"

func CheckAlreadyRunning(controlAddr string) (bool, int) {
	trimmed := strings.TrimSpace(controlAddr)
	if !isAllowedLoopbackHostPort(trimmed) {
		return false, 0
	}
	baseURL := "http://" + trimmed
	client := &http.Client{
		Timeout:   250 * time.Millisecond,
		Transport: &http.Transport{Proxy: nil},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	resp, err := client.Get(baseURL + "/api/ping")
	if err != nil {
		return false, 0
	}
	defer resp.Body.Close()

	var out struct {
		Status    string `json:"status"`
		PID       int    `json:"pid"`
		MachineID string `json:"machineId"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&out); err != nil {
		return false, 0
	}
	if out.Status != "running" || out.PID <= 0 || !strings.HasPrefix(strings.TrimSpace(out.MachineID), "m-") {
		return false, 0
	}
	notifyFocusBestEffort(client, baseURL)
	return true, out.PID
}

func isAllowedLoopbackHostPort(rawAddr string) bool {
	if _, portStr, err := net.SplitHostPort(rawAddr); err != nil || strings.TrimSpace(portStr) == "" {
		return false
	}
	return isAllowedLoopbackHost(rawAddr)
}

func notifyFocusBestEffort(client *http.Client, baseURL string) {
	focusReq, err := http.NewRequest(http.MethodPost, baseURL+"/api/focus", nil)
	if err != nil {
		return
	}
	focusReq.Header.Set(LocalIPCAuthHeader, "1")
	focusResp, err := client.Do(focusReq)
	if err != nil {
		return
	}
	if _, copyErr := io.Copy(io.Discard, io.LimitReader(focusResp.Body, 64<<10)); copyErr != nil {
		if closeErr := focusResp.Body.Close(); closeErr != nil {
			return
		}
		return
	}
	if closeErr := focusResp.Body.Close(); closeErr != nil {
		return
	}
}

type statusResponse struct {
	worker.StatusSnapshot
	EnabledBackends []string `json:"enabledBackends"`
}

type Handler struct {
	eng     *worker.Engine
	focusCh chan<- struct{}
	logger  *slog.Logger
}

func NewHandler(eng *worker.Engine, focusCh chan<- struct{}, logger *slog.Logger) http.Handler {
	if logger == nil {
		logger = slog.New(slog.NewJSONHandler(io.Discard, nil))
	}
	h := &Handler{eng: eng, focusCh: focusCh, logger: logger}
	apiMux := http.NewServeMux()
	apiMux.HandleFunc("/api/ping", h.handlePing)
	apiMux.HandleFunc("/api/focus", h.handleFocus)
	apiMux.HandleFunc("/api/status", h.handleStatus)
	apiMux.HandleFunc("/api/config", h.handleConfig)
	apiMux.HandleFunc("/", h.handleNotFound)

	rootMux := http.NewServeMux()
	rootMux.HandleFunc("/auth/callback", h.handleBrowserAuthCallback)
	rootMux.Handle("/", h.loopbackSecurityGuard(apiMux))
	return rootMux
}

func (h *Handler) loopbackSecurityGuard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
		if reason := validateLoopbackIPCRequest(req); reason != "" {
			workeri18n.WriteError(rw, req, h.logger, derr.New(derr.CodeForbidden, http.StatusForbidden, reason, nil))
			return
		}
		next.ServeHTTP(rw, req)
	})
}

func validateLoopbackIPCRequest(req *http.Request) string {
	if !isAllowedLoopbackHost(req.Host) {
		return "loopback Host header is required"
	}
	if strings.TrimSpace(req.Header.Get("Origin")) != "" {
		return "browser Origin header rejected on loopback IPC"
	}
	secSite := strings.ToLower(strings.TrimSpace(req.Header.Get("Sec-Fetch-Site")))
	if secSite != "" && secSite != "none" {
		return "browser Fetch-Metadata rejected on loopback IPC"
	}
	if isMutatingHTTPMethod(req.Method) && strings.TrimSpace(req.Header.Get(LocalIPCAuthHeader)) != "1" {
		return "X-Grid-Worker-Local: 1 header is required for state mutations"
	}
	return ""
}

func isAllowedLoopbackHost(rawHost string) bool {
	host := strings.TrimSpace(rawHost)
	if host == "" {
		return false
	}
	if parsedHost, portStr, err := net.SplitHostPort(host); err == nil {
		portNum, pErr := strconv.Atoi(portStr)
		if pErr != nil || portNum < 1 || portNum > 65535 {
			return false
		}
		host = parsedHost
	}
	if strings.HasPrefix(host, "[") || strings.HasSuffix(host, "]") {
		if !strings.HasPrefix(host, "[") || !strings.HasSuffix(host, "]") {
			return false
		}
		addr, err := netip.ParseAddr(host[1 : len(host)-1])
		return err == nil && addr.Is6() && addr.IsLoopback()
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		return addr.IsLoopback()
	}
	return strings.EqualFold(host, "localhost")
}

func (h *Handler) handleNotFound(rw http.ResponseWriter, req *http.Request) {
	workeri18n.WriteError(rw, req, h.logger, derr.New(derr.CodeNotFound, http.StatusNotFound, "endpoint not found", nil))
}

func isMutatingHTTPMethod(method string) bool {
	switch method {
	case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
		return true
	default:
		return false
	}
}

func (h *Handler) handlePing(rw http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodGet && req.Method != http.MethodHead {
		workeri18n.WriteError(rw, req, h.logger, derr.New(derr.CodeMethodNotAllowed, http.StatusMethodNotAllowed, "HTTP GET required", nil))
		return
	}
	workeri18n.WriteJSON(rw, h.logger, http.StatusOK, map[string]any{
		"status":    "running",
		"pid":       os.Getpid(),
		"machineId": h.eng.MachineID(),
	})
}

func (h *Handler) handleFocus(rw http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodPost {
		workeri18n.WriteError(rw, req, h.logger, derr.New(derr.CodeMethodNotAllowed, http.StatusMethodNotAllowed, "HTTP POST required", nil))
		return
	}
	if h.focusCh != nil {
		select {
		case h.focusCh <- struct{}{}:
		default:
		}
	}
	workeri18n.WriteJSON(rw, h.logger, http.StatusOK, map[string]string{"status": "focused"})
}

func (h *Handler) handleStatus(rw http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodGet && req.Method != http.MethodHead {
		workeri18n.WriteError(rw, req, h.logger, derr.New(derr.CodeMethodNotAllowed, http.StatusMethodNotAllowed, "HTTP GET required", nil))
		return
	}
	workeri18n.WriteJSON(rw, h.logger, http.StatusOK, h.buildStatusResponse(h.eng.Snapshot()))
}

func (h *Handler) handleConfig(rw http.ResponseWriter, req *http.Request) {
	switch req.Method {
	case http.MethodGet, http.MethodHead:
		workeri18n.WriteJSON(rw, h.logger, http.StatusOK, h.buildConfigResponse(h.eng.Snapshot()))
	case http.MethodPost, http.MethodPut, http.MethodPatch:
		h.handleUpdateConfig(rw, req)
	default:
		workeri18n.WriteError(rw, req, h.logger, derr.New(derr.CodeMethodNotAllowed, http.StatusMethodNotAllowed, "HTTP GET, POST, PUT, or PATCH required", nil))
	}
}

func (h *Handler) buildStatusResponse(snap worker.StatusSnapshot) statusResponse {
	snap.SoloEngineStatus = cmp.Or(strings.TrimSpace(snap.SoloEngineStatus), worker.SoloStatusIdle)
	snap.PauseDraining = nodecore.IsPauseDrainingStatus(snap.PauseDraining, snap.Status)
	return statusResponse{
		StatusSnapshot:  snap,
		EnabledBackends: nonNilStrings(snap.EnabledBackends),
	}
}

func nonNilStrings(in []string) []string {
	if in == nil {
		return []string{}
	}
	return in
}
