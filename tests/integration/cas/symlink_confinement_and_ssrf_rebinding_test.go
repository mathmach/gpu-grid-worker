package cas_test

import (
	"archive/tar"
	"context"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mathmach/gpu-grid-worker/pkg/domain/derr"
	"github.com/mathmach/gpu-grid-worker/pkg/infrastructure/cas"
	"github.com/mathmach/gpu-grid-worker/tests/integration/testkit"
)

func TestTarGzSymlinkLexicalCollapseTraversalBlockedAndConfinedSharedLibAllowed(t *testing.T) {
	dir := t.TempDir()

	singleEscapeArchive := filepath.Join(dir, "single-escape.tar.gz")
	testkit.WriteTarGz(t, singleEscapeArchive, []testkit.TarEntrySpec{
		{Name: "a/b/", Typeflag: tar.TypeDir},
		{Name: "a/b/escape", Typeflag: tar.TypeSymlink, Linkname: "../../../outside"},
	})
	if err := cas.ExtractTarGzSafeWithLimits(singleEscapeArchive, filepath.Join(dir, "out-single"), cas.DefaultArchiveLimits()); err == nil {
		t.Fatal("expected relative symlink escaping extraction root to be rejected")
	}

	forwardCollapseArchive := filepath.Join(dir, "forward-collapse.tar.gz")
	testkit.WriteTarGz(t, forwardCollapseArchive, []testkit.TarEntrySpec{
		{Name: "a/b/c/", Typeflag: tar.TypeDir},
		{Name: "a/b/c/up", Typeflag: tar.TypeSymlink, Linkname: "../../.."},
		{Name: "a/b/c/escape", Typeflag: tar.TypeSymlink, Linkname: "up/../../outside"},
	})
	if err := cas.ExtractTarGzSafeWithLimits(forwardCollapseArchive, filepath.Join(dir, "out-forward"), cas.DefaultArchiveLimits()); err == nil {
		t.Fatal("expected two-symlink lexical collapse traversal (forward order) to be rejected")
	}

	reverseCollapseArchive := filepath.Join(dir, "reverse-collapse.tar.gz")
	testkit.WriteTarGz(t, reverseCollapseArchive, []testkit.TarEntrySpec{
		{Name: "a/b/c/", Typeflag: tar.TypeDir},
		{Name: "a/b/c/escape", Typeflag: tar.TypeSymlink, Linkname: "up/../../outside"},
		{Name: "a/b/c/up", Typeflag: tar.TypeSymlink, Linkname: "../../.."},
	})
	if err := cas.ExtractTarGzSafeWithLimits(reverseCollapseArchive, filepath.Join(dir, "out-reverse"), cas.DefaultArchiveLimits()); err == nil {
		t.Fatal("expected two-symlink lexical collapse traversal (reverse order) to be rejected")
	}

	testkit.RequireFileSymlinks(t)

	confinedLibArchive := filepath.Join(dir, "confined-lib.tar.gz")
	testkit.WriteTarGz(t, confinedLibArchive, []testkit.TarEntrySpec{
		{Name: "lib/", Typeflag: tar.TypeDir},
		{Name: "lib/libggml.so.0.9.4", Typeflag: tar.TypeReg, Body: []byte("ELF-FAKE-SHARED-OBJ")},
		{Name: "lib/libggml.so.0", Typeflag: tar.TypeSymlink, Linkname: "libggml.so.0.9.4"},
	})
	outConfined := filepath.Join(dir, "out-confined")
	if err := cas.ExtractTarGzSafeWithLimits(confinedLibArchive, outConfined, cas.DefaultArchiveLimits()); err != nil {
		t.Fatalf("expected confined shared library symlink inside tar.gz to extract cleanly, got %v", err)
	}
	gotBytes, err := os.ReadFile(filepath.Join(outConfined, "lib", "libggml.so.0"))
	if err != nil || string(gotBytes) != "ELF-FAKE-SHARED-OBJ" {
		t.Fatalf("unexpected confined symlink content: %q err=%v", string(gotBytes), err)
	}
}

func TestSSRFGuardBlocksZeroNetworkAndPublicRedirectToPrivateLAN(t *testing.T) {
	for _, blockedURL := range []string{
		"http://0.0.0.0:8080/models/evil.gguf",
		"http://100.64.0.10/metadata",
		"http://[64:ff9b::c0a8:0101]/internal",
	} {
		if _, _, err := cas.ValidateFetchURL(context.Background(), blockedURL); err == nil {
			t.Fatalf("expected %q to be rejected by ValidateFetchURL", blockedURL)
		}
	}

	customCalled := false
	customClient := &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			customCalled = true
			return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
		}),
	}
	dest := filepath.Join(t.TempDir(), "blocked.bin")
	adapter := cas.NewWorkerCASAdapter(cas.NewRuntimeArchiveVerifier(), customClient)
	if _, err := adapter.DownloadVerified(context.Background(), "http://0.0.0.0:8000/model.gguf", dest, strings.Repeat("a", 64)); err == nil || customCalled {
		t.Fatalf("expected custom RoundTripper guarded against restricted address, called=%v err=%v", customCalled, err)
	}

	assertHTTPRedirectAndDowngradeRejection(t)
	assertPublicOriginRedirectsBlocked(t)
	assertDNSRebindingPrivateIPRejected(t)
}

func assertHTTPRedirectAndDowngradeRejection(t *testing.T) {
	t.Helper()
	validSHA := strings.Repeat("a", 64)
	for _, loc := range []string{
		"http://169.254.169.254/latest/meta-data",
		"http://0.0.0.0:8080/evil.gguf",
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, loc, http.StatusFound)
		}))
		adapter := cas.NewWorkerCASAdapter(cas.NewRuntimeArchiveVerifier(), srv.Client())
		_, err := adapter.DownloadVerified(context.Background(), srv.URL+"/model.gguf", filepath.Join(t.TempDir(), "redir.gguf"), validSHA)
		srv.Close()
		if err == nil {
			t.Fatalf("expected 302 redirect to %s to be rejected by WorkerCASAdapter", loc)
		}
	}

	var tlsSrv *httptest.Server
	tlsSrv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		plainTarget := "http://" + strings.TrimPrefix(tlsSrv.URL, "https://") + "/downgraded.gguf"
		http.Redirect(w, r, plainTarget, http.StatusFound)
	}))
	t.Cleanup(tlsSrv.Close)

	tlsAdapter := cas.NewWorkerCASAdapter(cas.NewRuntimeArchiveVerifier(), tlsSrv.Client())
	_, err := tlsAdapter.DownloadVerified(context.Background(), tlsSrv.URL+"/model.gguf", filepath.Join(t.TempDir(), "downgrade.gguf"), validSHA)
	if appErr, ok := derr.AsAppError(err); !ok || appErr.Code != derr.CodeValidation {
		t.Fatalf("expected HTTPS->HTTP redirect downgrade rejected with CodeValidation, got %v", err)
	}
}

func assertPublicOriginRedirectsBlocked(t *testing.T) {
	t.Helper()
	publicOrigin := mustParseURL(t, "http://cdn.example.com/model.gguf")
	httpsOrigin := mustParseURL(t, "https://cdn.example.com/model.gguf")

	for _, target := range []string{
		"http://127.0.0.1:8080/admin",
		"http://169.254.169.254/latest/meta-data/",
		"http://192.168.1.1/config",
	} {
		nextURL := mustParseURL(t, target)
		req := &http.Request{URL: nextURL, Header: make(http.Header)}
		prev := &http.Request{URL: publicOrigin}
		if err := cas.CheckSafeRedirect(req, []*http.Request{prev}); err == nil {
			t.Fatalf("expected public->private redirect to %s to be rejected", target)
		}
	}

	downgradeURL := mustParseURL(t, "http://cdn.example.com/plain.gguf")
	reqDown := &http.Request{URL: downgradeURL, Header: make(http.Header)}
	if err := cas.CheckSafeRedirect(reqDown, []*http.Request{{URL: httpsOrigin}}); err == nil {
		t.Fatal("expected HTTPS->HTTP downgrade in CheckSafeRedirect to be rejected")
	}
}

func mustParseURL(t *testing.T, raw string) *url.URL {
	t.Helper()
	parsed, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("parse url %q: %v", raw, err)
	}
	return parsed
}

func assertDNSRebindingPrivateIPRejected(t *testing.T) {
	t.Helper()
	for _, reboundIP := range []string{
		"127.0.0.1",
		"169.254.169.254",
		"192.168.1.1",
		"10.0.0.42",
		"100.64.0.10",
		"::1",
		"fc00::1",
	} {
		ip := netip.MustParseAddr(reboundIP)
		policy := cas.SSRFPolicy{
			LookupNetIP: func(_ context.Context, _, _ string) ([]netip.Addr, error) {
				return []netip.Addr{ip}, nil
			},
		}
		if _, err := cas.ResolveSafeDialAddrs(context.Background(), "rebind.attacker.example", policy); err == nil {
			t.Fatalf("expected DNS rebinding to %s to be rejected by ResolveSafeDialAddrs", reboundIP)
		}
		dialCtx := cas.NewSSRFHardenedDialContext(policy)
		if _, err := dialCtx(context.Background(), "tcp", "rebind.attacker.example:443"); err == nil {
			t.Fatalf("expected SSRF hardened dialer to reject DNS rebinding to %s", reboundIP)
		}
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}
