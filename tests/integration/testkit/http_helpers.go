package testkit

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func NewTestHTTPClient(srv *httptest.Server, timeout time.Duration) *http.Client {
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	if srv == nil {
		return &http.Client{Timeout: timeout}
	}
	base := srv.Client()
	cloned := *base
	cloned.Timeout = timeout
	return &cloned
}

func DoJSONRequest(tb testing.TB, cli *http.Client, method, targetURL, rawJSON string, headers map[string]string) *http.Response {
	tb.Helper()
	req, err := http.NewRequest(method, targetURL, strings.NewReader(rawJSON))
	if err != nil {
		tb.Fatalf("build %s %s: %v", method, targetURL, err)
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := cli.Do(req)
	if err != nil {
		tb.Fatalf("%s %s: %v", method, targetURL, err)
	}
	return resp
}
