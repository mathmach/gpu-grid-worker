package nodecore

import (
	"encoding/json"
	"strings"

	"github.com/mathmach/gpu-grid-worker/pkg/domain/derr"
)

type WorkerToken string
type PoolID string
type ModelID string
type GatewayURL string
type StreamID uint32

func unmarshalOptionalNominal[T ~string](dst *T, data []byte, label string, parse func(string) (T, error)) error {
	var raw string
	if err := json.Unmarshal(data, &raw); err != nil {
		return derr.Wrap(derr.CodeValidation, 400, "invalid "+label+" JSON string", err)
	}
	if strings.TrimSpace(raw) == "" {
		*dst = ""
		return nil
	}
	parsed, err := parse(raw)
	if err != nil {
		return err
	}
	*dst = parsed
	return nil
}

func ParseWorkerToken(raw string) (WorkerToken, error) {
	clean := strings.TrimSpace(raw)
	if clean == "" || strings.ContainsAny(clean, " \t\r\n\x00") {
		return "", derr.New(derr.CodeValidation, 400, "workerToken must be a non-empty token without whitespace", nil)
	}
	return WorkerToken(clean), nil
}

func (t WorkerToken) String() string               { return string(t) }
func (t WorkerToken) IsZero() bool                 { return strings.TrimSpace(string(t)) == "" }
func (t WorkerToken) MarshalJSON() ([]byte, error) { return json.Marshal(string(t)) }
func (t *WorkerToken) UnmarshalJSON(b []byte) error {
	return unmarshalOptionalNominal(t, b, "workerToken", ParseWorkerToken)
}

func ParsePoolID(raw string) (PoolID, error) {
	clean := strings.TrimSpace(raw)
	if clean == "" || strings.ContainsAny(clean, " \t\r\n\x00") {
		return "", derr.New(derr.CodeValidation, 400, "poolId must be a non-empty identifier without whitespace", nil)
	}
	return PoolID(clean), nil
}

func (id PoolID) String() string               { return string(id) }
func (id PoolID) IsZero() bool                 { return strings.TrimSpace(string(id)) == "" }
func (id PoolID) MarshalJSON() ([]byte, error) { return json.Marshal(string(id)) }
func (id *PoolID) UnmarshalJSON(b []byte) error {
	return unmarshalNominal(id, b, "poolId", ParsePoolID)
}

func ParseModelID(raw string) (ModelID, error) {
	norm := NormalizeModelID(raw)
	if norm == "" || strings.ContainsAny(norm, " \t\r\n\x00") {
		return "", derr.New(derr.CodeValidation, 400, "modelId must be a non-empty identifier", nil)
	}
	return ModelID(norm), nil
}

func (id ModelID) String() string               { return string(id) }
func (id ModelID) IsZero() bool                 { return strings.TrimSpace(string(id)) == "" }
func (id ModelID) MarshalJSON() ([]byte, error) { return json.Marshal(string(id)) }
func (id *ModelID) UnmarshalJSON(b []byte) error {
	return unmarshalOptionalNominal(id, b, "modelId", ParseModelID)
}

func ParseGatewayURL(raw string) (GatewayURL, error) {
	norm, err := NormalizeGatewayURL(raw)
	if err != nil {
		return "", err
	}
	return GatewayURL(norm), nil
}

func (u GatewayURL) String() string               { return string(u) }
func (u GatewayURL) IsZero() bool                 { return strings.TrimSpace(string(u)) == "" }
func (u GatewayURL) MarshalJSON() ([]byte, error) { return json.Marshal(string(u)) }
func (u *GatewayURL) UnmarshalJSON(b []byte) error {
	return unmarshalOptionalNominal(u, b, "gatewayUrl", ParseGatewayURL)
}

func ParseStreamID(raw uint32) (StreamID, error) {
	if raw == 0 {
		return 0, derr.New(derr.CodeValidation, 400, "streamId must be non-zero", nil)
	}
	return StreamID(raw), nil
}

func (id StreamID) Uint32() uint32 { return uint32(id) }
func (id StreamID) IsZero() bool   { return id == 0 }
func (id StreamID) IsWorkerInitiated() bool {
	return (uint32(id) & 0x80000000) != 0
}
