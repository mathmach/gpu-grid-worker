package tunnel

import (
	"context"
	"crypto/tls"
	"net/url"
	"strings"
	"time"

	"github.com/gorilla/websocket"

	"github.com/mathmach/gpu-grid-worker/pkg/domain/derr"
	"github.com/mathmach/gpu-grid-worker/pkg/infrastructure/cas"
	"github.com/mathmach/gpu-grid-worker/pkg/wsconn"
)

type SafeWSConn = wsconn.Conn

func NewSafeWSConn(conn *websocket.Conn) *SafeWSConn {
	return wsconn.New(conn)
}

type WSClientDialer struct {
	AllowInsecureWS bool
}

func NewWSClientDialer() *WSClientDialer {
	return &WSClientDialer{}
}

func (d *WSClientDialer) DialWorkerSocket(ctx context.Context, wsURL string) (*SafeWSConn, error) {
	parsedURL, isLocal, err := validateWorkerWSURL(wsURL, d != nil && d.AllowInsecureWS)
	if err != nil {
		return nil, err
	}
	dialCtx := cas.WithSSRFOriginLocal(ctx, isLocal)
	dialer := websocket.Dialer{
		Proxy:            nil,
		NetDialContext:   cas.NewSSRFHardenedDialContext(cas.SSRFPolicy{}),
		TLSClientConfig:  &tls.Config{MinVersion: tls.VersionTLS12},
		HandshakeTimeout: 10 * time.Second,
		ReadBufferSize:   64 * 1024,
		WriteBufferSize:  64 * 1024,
	}
	rawWS, resp, err := dialer.DialContext(dialCtx, parsedURL.String(), nil)
	if resp != nil && resp.Body != nil {
		if closeErr := resp.Body.Close(); closeErr != nil && err == nil {
			err = closeErr
		}
	}
	if err != nil {
		if rawWS != nil {
			if closeErr := rawWS.Close(); closeErr != nil {
				return nil, err
			}
		}
		return nil, err
	}
	rawWS.SetReadLimit(64 * 1024 * 1024)
	return NewSafeWSConn(rawWS), nil
}

func validateWorkerWSURL(rawURL string, allowInsecureWS bool) (*url.URL, bool, error) {
	parsed, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return nil, false, derr.Wrap(derr.CodeValidation, 400, "invalid WebSocket URL", err)
	}
	if parsed == nil || parsed.User != nil {
		return nil, false, derr.New(derr.CodeValidation, 400, "invalid WebSocket URL", nil)
	}
	scheme := strings.ToLower(strings.TrimSpace(parsed.Scheme))
	if scheme != "ws" && scheme != "wss" {
		return nil, false, derr.New(derr.CodeValidation, 400, "WebSocket URL must use ws or wss", nil)
	}
	host := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(parsed.Hostname())), ".")
	if host == "" {
		return nil, false, derr.New(derr.CodeValidation, 400, "WebSocket URL host is required", nil)
	}
	isLocal := cas.IsLocalOriginHost(host)
	if scheme == "ws" && !isLocal && !allowInsecureWS {
		return nil, false, derr.New(derr.CodeValidation, 400, "plaintext ws:// is restricted to local or private gateway hosts", nil)
	}
	return parsed, isLocal, nil
}
