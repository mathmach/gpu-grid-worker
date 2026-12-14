package workeri18n

import (
	"cmp"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"strings"

	"golang.org/x/text/language"

	"github.com/mathmach/gpu-grid-worker/pkg/domain/derr"
)

const (
	LangPTBR = "pt-BR"
	LangEN   = "en"
)

type MsgPair struct {
	EN string
	PT string
}

var errorCatalog = map[derr.Code]MsgPair{
	derr.CodeValidation:             {EN: "Invalid request parameters.", PT: "Parâmetros da requisição inválidos."},
	derr.CodeInvalidCredentials:     {EN: "Invalid authentication credentials.", PT: "Credenciais de autenticação inválidas."},
	derr.CodeUnauthorized:           {EN: "Authentication required.", PT: "Autenticação obrigatória."},
	derr.CodeForbidden:              {EN: "You do not have permission to perform this operation.", PT: "Você não tem permissão para realizar esta operação."},
	derr.CodeIllegalState:           {EN: "Operation not permitted in current resource state.", PT: "Operação não permitida no estado atual do recurso."},
	derr.CodeConflict:               {EN: "Operation conflicts with current worker state.", PT: "A operação conflita com o estado atual do Worker."},
	derr.CodeRateLimited:            {EN: "Too many requests. Please wait and retry.", PT: "Muitas requisições. Aguarde alguns instantes e tente novamente."},
	derr.CodeCircuitOpen:            {EN: "Upstream service circuit is temporarily open.", PT: "Circuito do serviço externo temporariamente aberto."},
	derr.CodeUpstreamFailure:        {EN: "Upstream gateway or inference engine failure.", PT: "Falha de comunicação com o Gateway ou motor de inferência."},
	derr.CodeNoVulkanGPU:            {EN: "No compatible Vulkan GPU was detected on this host.", PT: "Nenhuma GPU compatível com Vulkan foi detectada neste host."},
	derr.CodeDigestMismatch:         {EN: "Archive SHA-256 integrity verification failed.", PT: "Falha na verificação de integridade SHA-256 do pacote."},
	derr.CodePathTraversal:          {EN: "Unsafe archive path rejected.", PT: "Caminho de arquivo inseguro rejeitado."},
	derr.CodeUnsupportedModelFormat: {EN: "Unsupported model weight format for the selected inference backend.", PT: "Formato de pesos do modelo não suportado pelo motor de inferência selecionado."},
	derr.CodeMethodNotAllowed:       {EN: "HTTP method not allowed for this endpoint.", PT: "Método HTTP não permitido para este endpoint."},
	derr.CodeNotFound:               {EN: "Requested resource was not found.", PT: "Recurso solicitado não encontrado."},
	derr.CodeInternal:               {EN: "Internal worker error.", PT: "Erro interno do Worker."},
}

func BaseErrorCatalog() map[derr.Code]MsgPair {
	return maps.Clone(errorCatalog)
}

func NormalizeLang(raw string) string {
	clean := strings.ReplaceAll(strings.TrimSpace(raw), "_", "-")
	if clean == "" {
		return ""
	}
	tags, _, err := language.ParseAcceptLanguage(clean)
	if err != nil {
		return ""
	}
	for _, tag := range tags {
		base, _ := tag.Base()
		switch base.String() {
		case "pt":
			return LangPTBR
		case "en":
			return LangEN
		}
	}
	return ""
}

func ResolveLang(req *http.Request) string {
	if req == nil {
		return LangEN
	}
	var cookieLang string
	if c, err := req.Cookie("grid_lang"); err == nil {
		cookieLang = c.Value
	}
	return cmp.Or(
		NormalizeLang(req.Header.Get("X-Language")),
		NormalizeLang(req.URL.Query().Get("lang")),
		NormalizeLang(cookieLang),
		NormalizeLang(req.Header.Get("Accept-Language")),
		LangEN,
	)
}

func LocalizeError(err error, lang string) (int, string, string) {
	return LocalizeWithCatalog(err, lang, errorCatalog, formatWorkerCatalogParam)
}

func LocalizeWithCatalog(
	err error,
	lang string,
	catalog map[derr.Code]MsgPair,
	paramFormatter func(*derr.AppError, string) string,
) (int, string, string) {
	if err == nil {
		return http.StatusOK, "", ""
	}
	if len(catalog) == 0 {
		catalog = errorCatalog
	}
	normLang := cmp.Or(NormalizeLang(lang), LangEN)
	appErr, ok := derr.AsAppError(err)
	if !ok {
		return http.StatusInternalServerError, string(derr.CodeInternal), selectCatalogPair(catalog, derr.CodeInternal, normLang)
	}
	status := derr.StatusOf(err)
	return status, string(appErr.Code), formatWithCatalog(appErr, normLang, catalog, paramFormatter)
}

func formatWorkerCatalogParam(appErr *derr.AppError, lang string) string {
	if appErr.Code == derr.CodeIllegalState && len(appErr.Params) > 0 {
		if specific := FormatIllegalStateParam(appErr.Params, lang); specific != "" {
			return specific
		}
	}
	if lang == LangPTBR {
		if translated, ok := TranslateWorkerMessage(lang, appErr.Message); ok {
			return translated
		}
	}
	return ""
}

func formatWithCatalog(
	appErr *derr.AppError,
	lang string,
	catalog map[derr.Code]MsgPair,
	paramFormatter func(*derr.AppError, string) string,
) string {
	if paramFormatter != nil {
		if specific := paramFormatter(appErr, lang); specific != "" {
			return specific
		}
	}
	pair, exists := catalog[appErr.Code]
	if !exists {
		return selectCatalogPair(catalog, derr.CodeInternal, lang)
	}
	if preservesDiagnosticMessage(appErr) {
		if lang == LangEN {
			return cmp.Or(strings.TrimSpace(appErr.Message), pair.EN)
		}
		if detail := strings.TrimSpace(appErr.Message); detail != "" {
			return strings.TrimSuffix(pair.PT, ".") + ": " + detail
		}
	}
	if lang == LangPTBR {
		return pair.PT
	}
	return pair.EN
}

func preservesDiagnosticMessage(appErr *derr.AppError) bool {
	return appErr.Code == derr.CodeValidation ||
		appErr.Code == derr.CodeConflict ||
		(appErr.Code == derr.CodeUnsupportedModelFormat && len(appErr.Params) == 0)
}

func selectCatalogPair(catalog map[derr.Code]MsgPair, code derr.Code, lang string) string {
	pair, exists := catalog[code]
	if !exists {
		pair = errorCatalog[derr.CodeInternal]
	}
	if lang == LangPTBR {
		return pair.PT
	}
	return pair.EN
}

func FormatIllegalStateParam(params map[string]any, lang string) string {
	from := ParamString(params, "from")
	to := ParamString(params, "to")
	if from != "" && to != "" {
		if lang == LangEN {
			return fmt.Sprintf("State transition from %s to %s is not permitted.", from, to)
		}
		return fmt.Sprintf("A transição de estado de %s para %s não é permitida.", from, to)
	}
	st := cmp.Or(ParamString(params, "status"), ParamString(params, "state"), ParamString(params, "withdrawalStatus"))
	if st != "" {
		if lang == LangEN {
			return fmt.Sprintf("Operation not permitted in current resource state (%s).", st)
		}
		return fmt.Sprintf("Operação não permitida no estado atual do recurso (%s).", st)
	}
	return ""
}

func ParamString(params map[string]any, key string) string {
	s, _ := params[key].(string)
	return strings.TrimSpace(s)
}

func WriteJSON(rw http.ResponseWriter, logger *slog.Logger, status int, payload any) {
	rw.Header().Set("Content-Type", "application/json; charset=utf-8")
	rw.Header().Set("X-Content-Type-Options", "nosniff")
	rw.Header().Set("Cache-Control", "no-store")
	rw.WriteHeader(status)
	if err := json.NewEncoder(rw).Encode(payload); err != nil && logger != nil {
		logger.Warn("http_json_encode_failed", "error", err.Error())
	}
}

func WriteError(rw http.ResponseWriter, req *http.Request, logger *slog.Logger, err error) {
	WriteErrorWithCatalog(rw, req, logger, err, nil, errorCatalog, formatWorkerCatalogParam)
}

func WriteErrorWithCatalog(
	rw http.ResponseWriter,
	req *http.Request,
	logger *slog.Logger,
	err error,
	extra map[string]any,
	catalog map[derr.Code]MsgPair,
	paramFormatter func(*derr.AppError, string) string,
) {
	status, code, msg := LocalizeWithCatalog(err, ResolveLang(req), catalog, paramFormatter)
	if status >= 500 && logger != nil && err != nil {
		logger.Error("http_server_error", "code", code, "status", status, "error", err.Error())
	}
	out := make(map[string]any, len(extra)+2)
	maps.Copy(out, extra)
	out["error"] = msg
	out["code"] = code
	WriteJSON(rw, logger, status, out)
}
