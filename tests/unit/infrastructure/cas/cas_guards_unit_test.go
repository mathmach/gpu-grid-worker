package cas_test

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mathmach/gpu-grid-worker/pkg/domain/derr"
	"github.com/mathmach/gpu-grid-worker/pkg/infrastructure/cas"
	"github.com/mathmach/gpu-grid-worker/tests/unit/testkit"
)

type zipEntryInput struct {
	name    string
	mode    fs.FileMode
	payload string
}

func buildInMemoryZip(t *testing.T, entries []zipEntryInput) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, ent := range entries {
		hdr := &zip.FileHeader{Name: ent.name, Method: zip.Deflate}
		if ent.mode != 0 {
			hdr.SetMode(ent.mode)
		}
		w, err := zw.CreateHeader(hdr)
		testkit.MustNoErr(t, err, "zip CreateHeader")
		_, err = io.WriteString(w, ent.payload)
		testkit.MustNoErr(t, err, "zip WriteString")
	}
	testkit.MustNoErr(t, zw.Close(), "zip Close")
	return buf.Bytes()
}

func buildInMemoryTarGz(t *testing.T, headers []*tar.Header, bodies []string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gzw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gzw)
	for idx, hdr := range headers {
		writeInMemoryTarEntry(t, tw, hdr, bodies[idx])
	}
	testkit.MustNoErr(t, tw.Close(), "tar Close")
	testkit.MustNoErr(t, gzw.Close(), "gzip Close")
	return buf.Bytes()
}

func writeInMemoryTarEntry(t *testing.T, tw *tar.Writer, hdr *tar.Header, body string) {
	t.Helper()
	if hdr.Typeflag == tar.TypeReg {
		hdr.Size = int64(len(body))
	}
	testkit.MustNoErr(t, tw.WriteHeader(hdr), "tar WriteHeader")
	if hdr.Typeflag == tar.TypeReg && len(body) > 0 {
		_, err := io.WriteString(tw, body)
		testkit.MustNoErr(t, err, "tar WriteString")
	}
}

func TestSafeJoinAndInMemoryZipTarArchiveTraversalAndSymlinkGuards(t *testing.T) {
	limits := cas.DefaultArchiveLimits()
	if limits.MaxEntryBytes != cas.DefaultMaxArchiveEntryBytes || limits.MaxTotalBytes != cas.DefaultMaxArchiveTotalBytes {
		t.Fatalf("unexpected DefaultArchiveLimits: %+v", limits)
	}
	assertSafeJoinGuards(t)
	assertProductionZipStreamGuards(t, limits)
	assertProductionTarGzStreamGuards(t, limits)
}

func assertSafeJoinGuards(t *testing.T) {
	t.Helper()
	virtualRoot := filepath.Join("virtual-sandbox", "runtime-root")
	joined, err := cas.SafeJoin(virtualRoot, "bin/llama-server")
	if err != nil || !strings.HasSuffix(filepath.ToSlash(joined), "runtime-root/bin/llama-server") {
		t.Fatalf("expected clean SafeJoin inside root, got %q err=%v", joined, err)
	}
	for _, badEntry := range []string{
		"../escape.dll",
		"bin/../../../etc/passwd",
		"/etc/shadow",
		`\windows\system32\cmd.exe`,
		"file\x00null.so",
	} {
		if _, jErr := cas.SafeJoin(virtualRoot, badEntry); !testkit.HasCode(jErr, derr.CodePathTraversal) {
			t.Fatalf("expected CodePathTraversal for %q, got %v", badEntry, jErr)
		}
	}
}

func assertProductionZipStreamGuards(t *testing.T, limits cas.ArchiveLimits) {
	t.Helper()
	zipTraversal := buildInMemoryZip(t, []zipEntryInput{{name: "../../outside.exe", mode: 0o644, payload: "mz"}})
	if err := cas.ValidateZipStreamWithLimits(bytes.NewReader(zipTraversal), int64(len(zipTraversal)), limits); !testkit.HasCode(err, derr.CodePathTraversal) {
		t.Fatalf("expected zip traversal rejection, got %v", err)
	}

	zipSymlink := buildInMemoryZip(t, []zipEntryInput{{name: "bin/link-out", mode: fs.ModeSymlink | 0o777, payload: "../../etc/passwd"}})
	if err := cas.ValidateZipStreamWithLimits(bytes.NewReader(zipSymlink), int64(len(zipSymlink)), limits); !testkit.HasCode(err, derr.CodePathTraversal) {
		t.Fatalf("expected zip symlink rejection, got %v", err)
	}

	zipBomb := buildInMemoryZip(t, []zipEntryInput{{name: "bin/oversized.bin", mode: 0o644, payload: strings.Repeat("Z", 128)}})
	bombLimits := cas.ArchiveLimits{MaxEntryBytes: 32, MaxTotalBytes: 64}
	if err := cas.ValidateZipStreamWithLimits(bytes.NewReader(zipBomb), int64(len(zipBomb)), bombLimits); !testkit.HasCode(err, derr.CodeValidation) {
		t.Fatalf("expected zip entry byte ceiling rejection, got %v", err)
	}
}

func assertProductionTarGzStreamGuards(t *testing.T, limits cas.ArchiveLimits) {
	t.Helper()
	badCases := []struct {
		name    string
		headers []*tar.Header
		bodies  []string
		code    derr.Code
	}{
		{
			name:    "escaping_symlink",
			headers: []*tar.Header{{Name: "lib/escape_sym.so", Typeflag: tar.TypeSymlink, Linkname: "../../../etc/ld.so.preload", Mode: 0o777}},
			bodies:  []string{""},
			code:    derr.CodePathTraversal,
		},
		{
			name:    "windows_drive_symlink",
			headers: []*tar.Header{{Name: "lib/drive_sym.so", Typeflag: tar.TypeSymlink, Linkname: `C:\Windows\System32\evil.dll`, Mode: 0o777}},
			bodies:  []string{""},
			code:    derr.CodePathTraversal,
		},
		{
			name:    "unc_symlink",
			headers: []*tar.Header{{Name: "lib/unc_sym.so", Typeflag: tar.TypeSymlink, Linkname: `\\attacker\share\evil.dll`, Mode: 0o777}},
			bodies:  []string{""},
			code:    derr.CodePathTraversal,
		},
		{
			name: "multi_hop_reverse_collapse",
			headers: []*tar.Header{
				{Name: "a/b/c/escape", Typeflag: tar.TypeSymlink, Linkname: "up/../../outside", Mode: 0o777},
				{Name: "a/b/c/up", Typeflag: tar.TypeSymlink, Linkname: "../../..", Mode: 0o777},
			},
			bodies: []string{"", ""},
			code:   derr.CodePathTraversal,
		},
		{
			name:    "hardlink",
			headers: []*tar.Header{{Name: "lib/hardlink.so", Typeflag: tar.TypeLink, Linkname: "bin/llama-server", Mode: 0o644}},
			bodies:  []string{""},
			code:    derr.CodePathTraversal,
		},
	}
	for _, tc := range badCases {
		raw := buildInMemoryTarGz(t, tc.headers, tc.bodies)
		if err := cas.ValidateTarGzStreamWithLimits(bytes.NewReader(raw), limits); !testkit.HasCode(err, tc.code) {
			t.Fatalf("[%s] expected %s rejection, got %v", tc.name, tc.code, err)
		}
	}

	tarSafe := buildInMemoryTarGz(t, []*tar.Header{
		{Name: "lib/libggml.so.0.1", Typeflag: tar.TypeReg, Mode: 0o755},
		{Name: "lib/libggml.so", Typeflag: tar.TypeSymlink, Linkname: "libggml.so.0.1", Mode: 0o777},
	}, []string{"ELF-BINARY", ""})
	if err := cas.ValidateTarGzStreamWithLimits(bytes.NewReader(tarSafe), limits); err != nil {
		t.Fatalf("expected internal relative tar symlink to pass production validation, got %v", err)
	}
}

func TestDownloadVerifiedAndEnsureModelCachedInputAndSSRFGuards(t *testing.T) {
	validSHA := strings.Repeat("b", 64)
	ctx := context.Background()
	adapter := cas.NewWorkerCASAdapter(cas.NewRuntimeArchiveVerifier(), nil)

	if _, err := adapter.DownloadVerified(ctx, "https://cdn.example.com/model.gguf", "virtual/model.gguf", "bad-sha"); !testkit.HasCode(err, derr.CodeDigestMismatch) {
		t.Fatalf("expected CodeDigestMismatch on invalid SHA-256 hex, got %v", err)
	}
	assertBlockedDownloadURLs(t, ctx, adapter, validSHA)
	assertEnsureModelCachedPathGuards(t, ctx, adapter, validSHA)
	assertGatewayWSAndExternalURLGuards(t)
}

func assertBlockedDownloadURLs(t *testing.T, ctx context.Context, adapter *cas.WorkerCASAdapter, validSHA string) {
	t.Helper()
	for _, blockedURL := range []string{
		"",
		"ftp://cdn.example.com/model.gguf",
		"https://admin:secret@cdn.example.com/model.gguf",
		"http://0.0.0.0:8080/model.gguf",
		"http://[::]:8080/model.gguf",
		"http://169.254.169.254/latest/meta-data/",
		"http://[fe80::1]/metadata",
		"http://100.64.12.34/cgnat-internal",
		"http://224.0.0.1/multicast",
	} {
		if _, err := adapter.DownloadVerified(ctx, blockedURL, "virtual/model.gguf", validSHA); !testkit.HasCode(err, derr.CodeValidation) {
			t.Fatalf("expected SSRF/URL CodeValidation for %q, got %v", blockedURL, err)
		}
	}
}

func assertEnsureModelCachedPathGuards(t *testing.T, ctx context.Context, adapter *cas.WorkerCASAdapter, validSHA string) {
	t.Helper()
	if _, _, err := adapter.EnsureModelCached(ctx, "", "qwen-7b", "qwen.gguf", "https://cdn.example.com/qwen.gguf", validSHA, nil); !testkit.HasCode(err, derr.CodeValidation) {
		t.Fatalf("expected empty cacheRoot rejection, got %v", err)
	}
	for _, badFile := range []string{"../qwen.gguf", "sub/qwen.gguf", `sub\qwen.gguf`, "C:qwen.gguf", "qwen\x00.gguf"} {
		if _, _, err := adapter.EnsureModelCached(ctx, "virtual-cache", "qwen-7b", badFile, "https://cdn.example.com/qwen.gguf", validSHA, nil); !testkit.HasCode(err, derr.CodePathTraversal) {
			t.Fatalf("expected CodePathTraversal for model fileName %q, got %v", badFile, err)
		}
	}
}

func assertGatewayWSAndExternalURLGuards(t *testing.T) {
	t.Helper()
	gw := cas.NewGatewayClient()
	if _, err := gw.BuildWorkerWSURL("http://public.grid.example.com", false); !testkit.HasCode(err, derr.CodeValidation) {
		t.Fatalf("expected public WAN plain HTTP gateway to reject ws:// when allowInsecureWS=false, got %v", err)
	}
	wssURL, err := gw.BuildWorkerWSURL("https://public.grid.example.com/", false)
	if err != nil || wssURL != "wss://public.grid.example.com/ws/worker" {
		t.Fatalf("expected wss:// worker URL, got %q err=%v", wssURL, err)
	}
	lanWS, err := gw.BuildWorkerWSURL("http://192.168.10.25:8000", false)
	if err != nil || lanWS != "ws://192.168.10.25:8000/ws/worker" {
		t.Fatalf("expected LAN ws:// worker URL, got %q err=%v", lanWS, err)
	}

	for _, badBrowserURL := range []string{
		"http://:8080/portal",
		"https://:443/checkout",
		"http:///missing-host",
		"javascript:alert(1)",
		"https://user:pass@example.com/portal",
	} {
		if _, err := cas.ValidateExternalBrowserURL(badBrowserURL); !testkit.HasCode(err, derr.CodeValidation) {
			t.Fatalf("expected ValidateExternalBrowserURL(%q) to fail with CodeValidation, got %v", badBrowserURL, err)
		}
	}
	cleanPortal, err := cas.ValidateExternalBrowserURL("https://portal.example.com/provider/payouts")
	if err != nil || cleanPortal != "https://portal.example.com/provider/payouts" {
		t.Fatalf("expected valid external browser URL to pass, got %q err=%v", cleanPortal, err)
	}
}
