package workeri18n

import "strings"

type prefixPair struct {
	prefixEN string
	prefixPT string
}

var workerExactPT = map[string]string{
	"enter your Marketplace Worker Token (wk_...) before starting":              "Informe seu Worker Token (wk_...) antes de iniciar",
	"select at least one GPU before starting":                                   "Selecione pelo menos uma GPU antes de iniciar",
	"none of the selected GPUs were detected on this machine":                   "Nenhuma das GPUs selecionadas foi detectada nesta máquina",
	"no Vulkan GPUs detected on this machine":                                   "Nenhuma GPU compatível com Vulkan foi detectada nesta máquina",
	"HardwareProbeError: hardware inspector is not configured":                  "Falha de detecção de GPU: inspetor de hardware não configurado",
	"HardwareProbeError: unable to determine deterministic machine fingerprint": "Falha de detecção de GPU: não foi possível identificar a máquina",
	"gateway client port is not configured":                                     "Cliente de comunicação com o Gateway não está configurado",
	"gateway login did not return a worker token":                               "O login no Gateway não retornou um Worker Token",
	"stop the worker before changing the linked account":                        "Pare o Worker antes de trocar a conta vinculada",
	"stop the worker before unlinking the account":                              "Pare o Worker antes de desvincular a conta",
	"stop the worker before changing gateway URL, token, name, or GPU devices":  "Pare o Worker antes de alterar URL do Gateway, token, nome ou GPUs",
	"password is required":                                                      "Informe a senha da sua conta",
	"gatewayUrl cannot be empty":                                                "Informe a URL do servidor Gateway",
	"workerToken cannot be empty":                                               "Informe o Worker Token (wk_...)",
	"workerName cannot be empty":                                                "Informe o nome da máquina",
	"multi serving role requires at least one selected model":                   "Selecione pelo menos um modelo de IA na lista",
	"unsupported worker serving role; expected auto or multi":                   "Modo de seleção de modelos inválido (use automático ou manual)",
	"selectedIds cannot contain empty device IDs":                               "A seleção de GPUs contém um identificador vazio",
	"scheduleMode cannot be empty":                                              "Informe o modo de agendamento do Worker",
	"idleThresholdSec must be between 15 and 3600":                              "O tempo de ociosidade deve estar entre 15 e 3600 segundos",
	"modelMode cannot be empty":                                                 "Informe o modo de seleção de modelos",
	"browser launcher is not configured":                                        "Abertura automática do navegador não está configurada",
	"worker portal port is not configured":                                      "Porta de comunicação com o portal do Worker não configurada",
	"missing authorization code or state":                                       "Código de autorização ou estado OAuth ausente",
	"browser login session expired or not started":                              "Sessão de login no navegador expirada ou não iniciada",
	"invalid OAuth state parameter":                                             "Parâmetro de estado OAuth inválido",
	"local ggml-rpc-server exited unexpectedly":                                 "Servidor RPC local da GPU encerrou inesperadamente",
	"solo engine process exited unexpectedly":                                   "Processo do motor SOLO encerrou inesperadamente",
	"solo engine exited before passing /health readiness check":                 "Motor SOLO encerrou antes de responder ao teste de saúde",
	"solo engine supervisor is not configured":                                  "Supervisor do motor SOLO não está configurado",
	"loopback transport is not configured":                                      "Transporte loopback local não está configurado",
	"local ggml-rpc port is not active on MESH leader":                          "Porta RPC local não está ativa no líder MESH",
	"mandatory MESH model verification failed":                                  "Falha na verificação obrigatória do modelo MESH",
	"Failed to prepare Vulkan runtime.":                                         "Falha ao preparar o motor Vulkan.",
	"Failed to allocate local loopback port.":                                   "Falha ao alocar porta loopback local.",
	"Connection error - retrying automatically":                                 "Erro de conexão - reconectando automaticamente",
}

var workerPrefixesPT = []prefixPair{
	{prefixEN: "HardwareProbeError: ", prefixPT: "Falha ao detectar GPU Vulkan: "},
	{prefixEN: "Connection rejected by Gateway: ", prefixPT: "Conexão recusada pelo Gateway: "},
	{prefixEN: "Connection error: ", prefixPT: "Erro de conexão: "},
	{prefixEN: "Invalid Gateway WebSocket URL: ", prefixPT: "URL WebSocket do Gateway inválida: "},
	{prefixEN: "Failed to prepare Vulkan runtime: ", prefixPT: "Falha ao preparar o motor Vulkan: "},
	{prefixEN: "Failed to allocate local TCP port: ", prefixPT: "Falha ao alocar porta TCP local: "},
	{prefixEN: "Failed to allocate local loopback port: ", prefixPT: "Falha ao alocar porta loopback local: "},
	{prefixEN: "Failed to start ggml-rpc-server: ", prefixPT: "Falha ao iniciar servidor RPC da GPU: "},
	{prefixEN: "SOLO engine startup failed: ", prefixPT: "Falha ao iniciar motor SOLO: "},
	{prefixEN: "solo health check cancelled or timed out: ", prefixPT: "Verificação de saúde do motor SOLO expirou ou foi cancelada: "},
	{prefixEN: "MESH model sync failed: ", prefixPT: "Falha ao sincronizar modelo MESH: "},
	{prefixEN: "insufficient free disk space for mandatory model ", prefixPT: "Espaço em disco livre insuficiente para o modelo obrigatório "},
	{prefixEN: "insufficient free disk space for selected models: ", prefixPT: "Espaço em disco livre insuficiente para os modelos selecionados: "},
	{prefixEN: "insufficient disk space for artifact download: ", prefixPT: "Espaço em disco insuficiente para download do artefato: "},
	{prefixEN: "Model pre-download failed: ", prefixPT: "Falha no pré-download do modelo: "},
	{prefixEN: "invalid worker config.json: ", prefixPT: "Arquivo config.json inválido: "},
}

func TranslateWorkerMessage(lang, raw string) (string, bool) {
	trimmed := strings.TrimSpace(raw)
	if lang == LangEN || trimmed == "" {
		return trimmed, false
	}
	if mapped, ok := workerExactPT[trimmed]; ok {
		return mapped, true
	}
	for _, rule := range workerPrefixesPT {
		if rest, ok := strings.CutPrefix(trimmed, rule.prefixEN); ok {
			sub, _ := TranslateWorkerMessage(lang, rest)
			return rule.prefixPT + sub, true
		}
	}
	return trimmed, false
}
