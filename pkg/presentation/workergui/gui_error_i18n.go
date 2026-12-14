package workergui

import (
	"cmp"
	"fmt"
	"strconv"
	"strings"

	"github.com/mathmach/gpu-grid-worker/pkg/application/worker"
	"github.com/mathmach/gpu-grid-worker/pkg/presentation/workeri18n"
)

func FormatWorkerError(lang, raw string) string {
	translated, _ := workeri18n.TranslateWorkerMessage(lang, raw)
	return translated
}

func FormatWaitingReason(lang, raw string) string {
	trimmed := strings.TrimSpace(raw)
	if lang == "en" || trimmed == "" {
		return trimmed
	}
	switch trimmed {
	case "Awaiting platform compute rate configuration":
		return "Aguardando configuração da tarifa base de processamento na plataforma"
	case "Waiting for mesh peers":
		return "Aguardando parceiros na fila MESH"
	}
	if rest, ok := strings.CutPrefix(trimmed, "Waiting for MESH peers on "); ok {
		return "Aguardando pares MESH para " + localizeWaitingVRAMClausePT(rest)
	}
	if rest, ok := strings.CutPrefix(trimmed, "Insufficient single-host VRAM for "); ok {
		return "VRAM local insuficiente para " + localizeWaitingVRAMClausePT(rest)
	}
	if rest, ok := strings.CutPrefix(trimmed, "Insufficient VRAM ("); ok {
		return "VRAM insuficiente (" + rest
	}
	if rest, ok := strings.CutPrefix(trimmed, "Waiting for low-RTT MESH peers ("); ok {
		return "Aguardando pares MESH de baixa latência (" + rest
	}
	return trimmed
}

func localizeWaitingVRAMClausePT(clause string) string {
	return strings.ReplaceAll(
		clause,
		" MiB VRAM available, missing ",
		" MiB de VRAM disponíveis, faltam ",
	)
}

func FormatCreditAmount(v float64) string {
	return fmt.Sprintf("%.6f Cr", v)
}

func FormatTokenCount(lang string, tokens int64) string {
	if tokens <= 0 {
		return "0"
	}
	raw := strconv.FormatInt(tokens, 10)
	if len(raw) <= 3 {
		return raw
	}
	sep := "."
	if lang == "en" {
		sep = ","
	}
	rem := len(raw) % 3
	var b strings.Builder
	if rem > 0 {
		b.WriteString(raw[:rem])
	}
	for i := rem; i < len(raw); i += 3 {
		if b.Len() > 0 {
			b.WriteString(sep)
		}
		b.WriteString(raw[i : i+3])
	}
	return b.String()
}

func FormatComputeUnits(lang string, cu int64) string {
	return FormatTokenCount(lang, cu) + " CU"
}

func FormatDebugTelemetrySummary(lang string, s worker.StatusSnapshot) string {
	sess := cmp.Or(strings.TrimSpace(s.SessionState), "CLOSED")
	mode := cmp.Or(strings.TrimSpace(s.ExecutionMode), "-")
	role := strings.TrimSpace(s.MeshRole)
	cu := s.ComputeUnitsProcessed
	if cu <= 0 && s.TokensProcessed > 0 {
		cu = s.TokensProcessed
	}
	if lang == "en" {
		if role != "" {
			mode = fmt.Sprintf("%s:%s", mode, role)
		}
		return fmt.Sprintf(
			"Session: %s  |  Mode: %s  |  RTT: %dms  |  Blocks: %d  |  Compute: %d CU",
			sess, mode, s.RttMs, s.BlocksProcessed, cu,
		)
	}
	sessPT := formatSessionStatePT(sess)
	if role != "" {
		mode = fmt.Sprintf("%s:%s", mode, formatMeshRolePT(role))
	}
	return fmt.Sprintf(
		"Sessão: %s  |  Modo: %s  |  RTT: %dms  |  Blocos: %d  |  Processamento: %d CU",
		sessPT, mode, s.RttMs, s.BlocksProcessed, cu,
	)
}

var sessionStatePT = map[string]string{
	"CLOSED":           "FECHADA",
	"CONNECTING":       "CONECTANDO",
	"CONNECTED_UNAUTH": "CONECTADO (S/ AUT.)",
	"IDLE":             "OCIOSA",
	"IN_POOL":          "NO POOL",
	"PAUSE_DRAINING":   "DRENANDO PAUSA",
	"PAUSED":           "PAUSADA",
	"DRAINING":         "DRENANDO",
	"QUARANTINED":      "EM QUARENTENA",
	"DISCONNECTED":     "DESCONECTADA",
}

func formatSessionStatePT(raw string) string {
	if mapped, ok := sessionStatePT[strings.ToUpper(strings.TrimSpace(raw))]; ok {
		return mapped
	}
	return raw
}

func formatMeshRolePT(raw string) string {
	switch strings.ToUpper(strings.TrimSpace(raw)) {
	case "LEADER":
		return "LÍDER"
	case "PEER":
		return "PAR"
	default:
		return raw
	}
}
