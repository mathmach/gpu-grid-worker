package cas_test

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/mathmach/gpu-grid-worker/pkg/domain/derr"
	"github.com/mathmach/gpu-grid-worker/pkg/infrastructure/cas"
	"github.com/mathmach/gpu-grid-worker/tests/integration/testkit"
)

func TestZipSlipTraversalBlocked(t *testing.T) {
	dir := t.TempDir()
	zipPath := filepath.Join(dir, "evil.zip")
	writeSingleEntryZip(t, zipPath, "../../escaped.txt", []byte("pwned"))
	if err := cas.ExtractZipSafeWithLimits(zipPath, filepath.Join(dir, "out"), cas.DefaultArchiveLimits()); err == nil {
		t.Fatal("expected ZipSlip traversal entry to be rejected")
	}
}

func writeSingleEntryZip(t *testing.T, zipPath, name string, payload []byte) {
	t.Helper()
	f, err := os.Create(zipPath)
	if err != nil {
		t.Fatalf("create zip: %v", err)
	}
	zw := zip.NewWriter(f)
	w, err := zw.Create(name)
	if err != nil {
		t.Fatalf("create entry: %v", err)
	}
	if _, err := w.Write(payload); err != nil {
		t.Fatalf("write zip entry: %v", err)
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("close zip writer: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close zip file: %v", err)
	}
}

func TestDownloadVerifiedSHA256TamperDetection(t *testing.T) {
	payload := []byte("deterministic-vulkan-runtime-bytes")
	sum := sha256.Sum256(payload)
	goodHex := hex.EncodeToString(sum[:])

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, wErr := w.Write(payload); wErr != nil {
			t.Errorf("write payload: %v", wErr)
		}
	}))
	t.Cleanup(srv.Close)

	dir := t.TempDir()
	adapter := cas.NewWorkerCASAdapter(cas.NewRuntimeArchiveVerifier(), srv.Client())
	if _, err := adapter.DownloadVerified(context.Background(), srv.URL, filepath.Join(dir, "bad.bin"), strings.Repeat("0", 64)); err == nil {
		t.Fatal("expected tampered SHA-256 digest to fail verification")
	}
	if _, err := adapter.DownloadVerified(context.Background(), srv.URL, filepath.Join(dir, "empty-sha.bin"), ""); err == nil {
		t.Fatal("expected empty SHA-256 digest to fail closed")
	}
	got, err := adapter.DownloadVerified(context.Background(), srv.URL, filepath.Join(dir, "good.bin"), goodHex)
	if err != nil || got != goodHex {
		t.Fatalf("expected verified download, got=%s err=%v", got, err)
	}
}

func TestEnsureModelCachedStoresByDigestAndFastPathsVerifiedHit(t *testing.T) {
	payload := []byte("gguf-verified-model-tensor-payload-v1")
	sum := sha256.Sum256(payload)
	wantHex := hex.EncodeToString(sum[:])

	var downloads atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		downloads.Add(1)
		if _, wErr := w.Write(payload); wErr != nil {
			t.Errorf("write model payload: %v", wErr)
		}
	}))
	t.Cleanup(srv.Close)

	dataDir := t.TempDir()
	verifier := cas.NewRuntimeArchiveVerifier()
	expectedPath := filepath.Join(dataDir, "models", wantHex, "qwen2.5-3b.gguf")

	cachedPath, gotHex, err := verifier.EnsureModelCached(context.Background(), srv.Client(), srv.URL+"/models/qwen.gguf", dataDir, wantHex, "qwen2.5-3b.gguf")
	if err != nil || cachedPath != expectedPath || gotHex != wantHex || downloads.Load() != 1 {
		t.Fatalf("first EnsureModelCached mismatch: path=%s hex=%s downloads=%d err=%v", cachedPath, gotHex, downloads.Load(), err)
	}

	cachedAgain, gotHex2, err := verifier.EnsureModelCached(context.Background(), srv.Client(), srv.URL+"/models/qwen.gguf", dataDir, wantHex, "qwen2.5-3b.gguf")
	if err != nil || cachedAgain != expectedPath || gotHex2 != wantHex || downloads.Load() != 1 {
		t.Fatalf("cache-hit mismatch: path=%s hex=%s downloads=%d err=%v", cachedAgain, gotHex2, downloads.Load(), err)
	}

	if err := os.WriteFile(expectedPath, []byte("corrupted-local-bytes"), 0o600); err != nil {
		t.Fatalf("corrupt cached file: %v", err)
	}
	repairedPath, gotHex3, err := verifier.EnsureModelCached(context.Background(), srv.Client(), srv.URL+"/models/qwen.gguf", dataDir, wantHex, "qwen2.5-3b.gguf")
	if err != nil || repairedPath != expectedPath || gotHex3 != wantHex || downloads.Load() != 2 {
		t.Fatalf("repair mismatch: downloads=%d hex=%s err=%v", downloads.Load(), gotHex3, err)
	}
}

func TestEnsureModelCachedRejectsTraversalFileNames(t *testing.T) {
	dataDir := t.TempDir()
	validHex := strings.Repeat("a", 64)
	adapter := cas.NewWorkerCASAdapter(cas.NewRuntimeArchiveVerifier(), nil)
	for _, bad := range []string{"../escape.gguf", "..\\escape.gguf", "nested/model.gguf", "nested\\model.gguf", "..", "."} {
		destPath, gotDigest, err := adapter.EnsureModelCached(context.Background(), dataDir, "test-model", bad, "http://127.0.0.1:9/m.gguf", validHex, nil)
		appErr, ok := derr.AsAppError(err)
		if !ok || appErr.Code != derr.CodePathTraversal || destPath != "" || gotDigest != "" {
			t.Fatalf("expected CodePathTraversal for %q, got path=%q digest=%q err=%v", bad, destPath, gotDigest, err)
		}
	}
}

func TestEnsureModelCachedResumesInterruptedRangeDownload(t *testing.T) {
	fullPayload := []byte("0123456789abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ")
	sum := sha256.Sum256(fullPayload)
	wantHex := hex.EncodeToString(sum[:])

	dataDir := t.TempDir()
	partPath := filepath.Join(dataDir, "models", wantHex, "resumable.gguf.part")
	splitAt := 20
	seedPartialModelFile(t, partPath, fullPayload[:splitAt])

	var sawRange atomic.Bool
	srv := newRangeResumeServer(t, fullPayload, splitAt, &sawRange)

	adapter := cas.NewWorkerCASAdapter(cas.NewRuntimeArchiveVerifier(), srv.Client())
	dest, gotHex, err := adapter.EnsureModelCached(context.Background(), dataDir, "resumable", "resumable.gguf", srv.URL+"/resumable.gguf", wantHex, nil)
	if err != nil || !sawRange.Load() || gotHex != wantHex {
		t.Fatalf("EnsureModelCached resume failed: sawRange=%v gotHex=%s err=%v", sawRange.Load(), gotHex, err)
	}
	diskBytes, readErr := os.ReadFile(dest)
	if readErr != nil || !bytes.Equal(diskBytes, fullPayload) {
		t.Fatalf("unexpected resumed payload on disk: err=%v", readErr)
	}
}

func seedPartialModelFile(t *testing.T, partPath string, prefix []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(partPath), 0o755); err != nil {
		t.Fatalf("mkdir targetDir: %v", err)
	}
	if err := os.WriteFile(partPath, prefix, 0o600); err != nil {
		t.Fatalf("seed partial file: %v", err)
	}
}

func newRangeResumeServer(t *testing.T, fullPayload []byte, expectedSplit int, sawRange *atomic.Bool) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if serveExpectedRange(w, r, fullPayload, expectedSplit, sawRange) {
			return
		}
		w.WriteHeader(http.StatusOK)
		if _, wErr := w.Write(fullPayload); wErr != nil {
			t.Errorf("write full payload: %v", wErr)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func serveExpectedRange(w http.ResponseWriter, r *http.Request, fullPayload []byte, expectedSplit int, sawRange *atomic.Bool) bool {
	rng := r.Header.Get("Range")
	if !strings.HasPrefix(rng, "bytes=") {
		return false
	}
	sawRange.Store(true)
	offStr := strings.TrimSuffix(strings.TrimPrefix(rng, "bytes="), "-")
	off, err := strconv.Atoi(offStr)
	if err != nil || off != expectedSplit {
		return false
	}
	w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", off, len(fullPayload)-1, len(fullPayload)))
	w.WriteHeader(http.StatusPartialContent)
	if _, wErr := w.Write(fullPayload[off:]); wErr != nil {
		return true
	}
	return true
}

func TestArchiveBombEntryAndTotalLimitsEnforcedInZipAndTarGz(t *testing.T) {
	dir := t.TempDir()
	zipPath := filepath.Join(dir, "bomb.zip")
	writeChunkedZip(t, zipPath, 3, 512)

	if err := cas.ExtractZipSafeWithLimits(zipPath, filepath.Join(dir, "zip-entry-cap"), cas.ArchiveLimits{
		MaxEntryBytes: 256,
		MaxTotalBytes: 4096,
	}); err == nil {
		t.Fatal("expected zip entry exceeding MaxEntryBytes to be rejected")
	}
	if err := cas.ExtractZipSafeWithLimits(zipPath, filepath.Join(dir, "zip-total-cap"), cas.ArchiveLimits{
		MaxEntryBytes: 1024,
		MaxTotalBytes: 1024,
	}); err == nil {
		t.Fatal("expected zip archive exceeding MaxTotalBytes budget to be rejected")
	}

	tgzPath := filepath.Join(dir, "bomb.tar.gz")
	testkit.WriteTarGz(t, tgzPath, []testkit.TarEntrySpec{
		{Name: "part1.bin", Typeflag: tar.TypeReg, Body: bytes.Repeat([]byte("B"), 600)},
		{Name: "part2.bin", Typeflag: tar.TypeReg, Body: bytes.Repeat([]byte("C"), 600)},
	})
	if err := cas.ExtractTarGzSafeWithLimits(tgzPath, filepath.Join(dir, "tgz-total-cap"), cas.ArchiveLimits{
		MaxEntryBytes: 800,
		MaxTotalBytes: 1000,
	}); err == nil {
		t.Fatal("expected tar.gz archive exceeding MaxTotalBytes budget to be rejected")
	}
}

func writeChunkedZip(t *testing.T, zipPath string, chunks, chunkSize int) {
	t.Helper()
	zf, err := os.Create(zipPath)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(zf)
	for i := range chunks {
		w, cErr := zw.Create(fmt.Sprintf("chunk-%d.bin", i))
		if cErr != nil {
			t.Fatal(cErr)
		}
		if _, wErr := w.Write(bytes.Repeat([]byte("A"), chunkSize)); wErr != nil {
			t.Fatal(wErr)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := zf.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestExtractTarGzSafeBlocksEscapingSymlinksAndAllowsConfinedRelativeSymlink(t *testing.T) {
	dir := t.TempDir()
	escapeRel := filepath.Join(dir, "escape-rel.tar.gz")
	testkit.WriteTarGz(t, escapeRel, []testkit.TarEntrySpec{
		{Name: "sub/escape-link", Typeflag: tar.TypeSymlink, Linkname: "../../outside.txt"},
	})
	if err := cas.ExtractTarGzSafeWithLimits(escapeRel, filepath.Join(dir, "out-rel"), cas.DefaultArchiveLimits()); err == nil {
		t.Fatal("expected relative escaping tar symlink to be rejected")
	}

	escapeAbs := filepath.Join(dir, "escape-abs.tar.gz")
	testkit.WriteTarGz(t, escapeAbs, []testkit.TarEntrySpec{
		{Name: "bin/abs-link", Typeflag: tar.TypeSymlink, Linkname: "/etc/passwd"},
	})
	if err := cas.ExtractTarGzSafeWithLimits(escapeAbs, filepath.Join(dir, "out-abs"), cas.DefaultArchiveLimits()); err == nil {
		t.Fatal("expected absolute tar symlink target to be rejected")
	}

	t.Run("confined_relative_symlink", func(t *testing.T) {
		testkit.RequireFileSymlinks(t)
		validInternal := filepath.Join(dir, "valid-link.tar.gz")
		testkit.WriteTarGz(t, validInternal, []testkit.TarEntrySpec{
			{Name: "lib/libggml.so.0", Typeflag: tar.TypeReg, Body: []byte("ELF-STUB")},
			{Name: "bin/libggml.so", Typeflag: tar.TypeSymlink, Linkname: "../lib/libggml.so.0"},
		})
		outValid := filepath.Join(dir, "out-valid")
		if err := cas.ExtractTarGzSafeWithLimits(validInternal, outValid, cas.DefaultArchiveLimits()); err != nil {
			t.Fatalf("expected confined internal relative symlink to extract cleanly, got %v", err)
		}
		got, readErr := os.ReadFile(filepath.Join(outValid, "bin", "libggml.so"))
		if readErr != nil || string(got) != "ELF-STUB" {
			t.Fatalf("expected confined symlink readback ELF-STUB, got %q err=%v", string(got), readErr)
		}
	})
}

func TestAvailableDiskSpaceAndListCachedDigestsInventory(t *testing.T) {
	dataDir := t.TempDir()
	nonExistentChild := filepath.Join(dataDir, "nested", "models", "future")

	freeBytes, err := cas.AvailableDiskBytes(nonExistentChild)
	if err != nil || freeBytes == 0 {
		t.Fatalf("expected positive free disk bytes on ancestor of non-existent dir, bytes=%d err=%v", freeBytes, err)
	}
	freeMiB, err := cas.AvailableDiskMiB(nonExistentChild)
	if err != nil || freeMiB <= 0 {
		t.Fatalf("expected positive free disk MiB, mib=%d err=%v", freeMiB, err)
	}

	validA := strings.Repeat("a", 64)
	validB := strings.Repeat("f", 64)
	partOnlyDigest := strings.Repeat("e", 64)
	seedCachedDigestFile(t, dataDir, strings.ToUpper(validB), "model-b.gguf", "weights-b")
	seedCachedDigestFile(t, dataDir, validA, "model-a.gguf", "weights-a")
	seedCachedDigestFile(t, dataDir, partOnlyDigest, "incomplete.gguf.part", "partial")
	if err := os.MkdirAll(filepath.Join(dataDir, "models", "not-a-sha256"), 0o755); err != nil {
		t.Fatal(err)
	}

	adapter := cas.NewWorkerCASAdapter(cas.NewRuntimeArchiveVerifier(), nil)
	digests, err := adapter.ListCachedDigests(dataDir)
	if err != nil || len(digests) != 2 || digests[0] != validA || digests[1] != validB {
		t.Fatalf("expected sorted completed SHA-256 digests [%s %s], got %+v err=%v", validA, validB, digests, err)
	}
	adapterMiB, err := adapter.AvailableDiskMiB(dataDir)
	if err != nil || adapterMiB <= 0 {
		t.Fatalf("expected WorkerCASAdapter.AvailableDiskMiB > 0, got %d err=%v", adapterMiB, err)
	}
}

func seedCachedDigestFile(t *testing.T, dataDir, dirName, fileName, content string) {
	t.Helper()
	dir := filepath.Join(dataDir, "models", dirName)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, fileName), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestEnsureModelCachedPreservesPartFileOnMidStreamDropAndResumes(t *testing.T) {
	fullPayload := []byte("0123456789abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ-resumable-tail")
	sum := sha256.Sum256(fullPayload)
	wantHex := hex.EncodeToString(sum[:])
	splitAt := 28

	var sawResumeRange atomic.Bool
	srv := newMidStreamDropThenResumeServer(t, fullPayload, splitAt, &sawResumeRange)

	dataDir := t.TempDir()
	adapter := cas.NewWorkerCASAdapter(cas.NewRuntimeArchiveVerifier(), srv.Client())
	firstPath, firstHex, firstErr := adapter.EnsureModelCached(context.Background(), dataDir, "midstream", "midstream.gguf", srv.URL+"/midstream.gguf", wantHex, nil)
	if firstErr == nil {
		t.Fatalf("expected mid-stream TCP drop on attempt #1 to return an error, got path=%s hex=%s", firstPath, firstHex)
	}

	partPath := filepath.Join(dataDir, "models", wantHex, "midstream.gguf.part")
	st, statErr := os.Stat(partPath)
	if statErr != nil || st.Size() != int64(splitAt) {
		t.Fatalf("expected .part file preserved with %d bytes after mid-stream drop, stat=%+v err=%v", splitAt, st, statErr)
	}

	dest, gotHex, secondErr := adapter.EnsureModelCached(context.Background(), dataDir, "midstream", "midstream.gguf", srv.URL+"/midstream.gguf", wantHex, nil)
	if secondErr != nil || gotHex != wantHex || !sawResumeRange.Load() {
		t.Fatalf("expected Range resume on attempt #2 to succeed, sawRange=%v gotHex=%s err=%v", sawResumeRange.Load(), gotHex, secondErr)
	}
	if _, err := os.Stat(partPath); !os.IsNotExist(err) {
		t.Fatalf("expected .part file renamed/cleaned after completed resume, stat err=%v", err)
	}
	finalBytes, readErr := os.ReadFile(dest)
	if readErr != nil || !bytes.Equal(finalBytes, fullPayload) {
		t.Fatalf("expected exact resumed payload on disk, readErr=%v", readErr)
	}
}

func newMidStreamDropThenResumeServer(t *testing.T, fullPayload []byte, splitAt int, sawResumeRange *atomic.Bool) *httptest.Server {
	t.Helper()
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if attempts.Add(1) == 1 {
			writePartialThenDropConn(t, w, fullPayload, splitAt)
			return
		}
		if serveExactTailRange(w, r, fullPayload, splitAt, sawResumeRange) {
			return
		}
		w.WriteHeader(http.StatusOK)
		if _, wErr := w.Write(fullPayload); wErr != nil {
			t.Errorf("write fallback payload: %v", wErr)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func writePartialThenDropConn(t *testing.T, w http.ResponseWriter, fullPayload []byte, splitAt int) {
	w.Header().Set("Content-Length", strconv.Itoa(len(fullPayload)))
	w.WriteHeader(http.StatusOK)
	if _, wErr := w.Write(fullPayload[:splitAt]); wErr != nil {
		t.Logf("write partial payload before hijack: %v", wErr)
	}
	if fl, ok := w.(http.Flusher); ok {
		fl.Flush()
	}
	if hj, ok := w.(http.Hijacker); ok {
		if conn, rw, hErr := hj.Hijack(); hErr == nil && rw != nil {
			if cErr := conn.Close(); cErr != nil {
				t.Logf("hijacked conn close: %v", cErr)
			}
		}
	}
}

func serveExactTailRange(w http.ResponseWriter, r *http.Request, fullPayload []byte, splitAt int, sawResumeRange *atomic.Bool) bool {
	if r.Header.Get("Range") != fmt.Sprintf("bytes=%d-", splitAt) {
		return false
	}
	sawResumeRange.Store(true)
	w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", splitAt, len(fullPayload)-1, len(fullPayload)))
	w.WriteHeader(http.StatusPartialContent)
	if _, wErr := w.Write(fullPayload[splitAt:]); wErr != nil {
		return true
	}
	return true
}
