package arch_test

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestPublicWorkerRepoZeroProprietaryLeak(t *testing.T) {
	root := findRepoRoot(t)
	selfFile := filepath.Clean(filepath.Join(root, "tests", "arch", "public_leak_guard_test.go"))
	assertRequiredOSSGovernanceFiles(t, root)

	forbiddenCaseInsensitive := []string{
		"gpu-grid/internal/",
		"gpu-grid/cmd/",
		`github.com/mathmach/gpu-grid"`,
		"stripe",
		"whsec_",
		"sqlite",
		"jackc/pgx",
		"pgxpool",
		"pgdialect",
		"persistence/postgres",
		"database_url",
		"db_schema",
		"uptrace/bun",
		"pressly/goose",
		"tiktoken",
		"caarlos0/env",
		"godotenv",
		"escrow_lot",
		"escrow",
		"credit_hold",
		"hold_credit",
		"settleinferencewithhold",
		"releasehold",
		"budget_limit_nano",
		"ledger_entries",
		"promo_credit",
		"pending_settlement",
		"waitlist_lead",
		"pending_registration",
		"domain/orderbook",
		"orderbook_matcher",
		"orderbookmatcher",
		"gatewayweb",
		"admin_listen_addr",
		"outbox_events",
		"system_admin",
		"grid_admin_session",
		"brl_per_credit_cents",
		"base_compute_rate_per_1m",
		"allow_dev_simulator",
		"smtp_",
		"admin_bootstrap",
	}

	walkErr := filepath.WalkDir(root, func(path string, d os.DirEntry, wErr error) error {
		if wErr != nil {
			return wErr
		}
		if d.IsDir() {
			if shouldSkipPublicLeakDir(root, path) {
				return filepath.SkipDir
			}
			return nil
		}
		if filepath.Clean(path) == selfFile {
			return nil
		}
		assertZeroProprietaryTokens(t, path, forbiddenCaseInsensitive)
		return nil
	})
	if walkErr != nil {
		t.Fatalf("walk repo root: %v", walkErr)
	}
}

func assertRequiredOSSGovernanceFiles(t *testing.T, root string) {
	t.Helper()
	requiredOSSFiles := []string{
		"LICENSE",
		"NOTICE",
		"README.md",
		"SECURITY.md",
		"CONTRIBUTING.md",
		"build.bat",
		"validate.bat",
		filepath.Join(".github", "workflows", "ci-release.yml"),
	}
	for _, req := range requiredOSSFiles {
		full := filepath.Join(root, req)
		if st, err := os.Stat(full); err != nil || st.IsDir() || st.Size() == 0 {
			t.Errorf("required OSS governance/build file missing or empty: %s", req)
		}
	}
}

func shouldSkipPublicLeakDir(root, path string) bool {
	if filepath.Clean(path) == filepath.Clean(root) {
		return false
	}
	base := filepath.Base(path)
	return slices.Contains([]string{
		".git", "dist", "build", "out", "coverage", "assets", "data", ".next", "_next", "node_modules",
	}, base)
}

func assertZeroProprietaryTokens(t *testing.T, path string, forbidden []string) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	if bytes.IndexByte(raw, 0) >= 0 {
		return
	}
	lower := strings.ToLower(string(raw))
	for _, tok := range forbidden {
		if strings.Contains(lower, tok) {
			t.Errorf("proprietary or gateway-only token %q leaked into public worker repo file %s", tok, path)
		}
	}
	scrubbedOrderBook := strings.ReplaceAll(lower, "orderbookrank", "")
	if strings.Contains(scrubbedOrderBook, "orderbook") {
		t.Errorf("proprietary or gateway-only token %q leaked into public worker repo file %s", "orderbook", path)
	}
}

func TestWorkerGitIgnoreAndZeroTrackedBuildArtifacts(t *testing.T) {
	root := findRepoRoot(t)
	assertWorkerGitIgnoreContainsRequiredLines(t, filepath.Join(root, ".gitignore"), []string{
		"/dist/",
		"/build/",
		"/out/",
		"/coverage/",
		"node_modules/",
		".next/",
		"_next/",
	})
	assertWorkerZeroTrackedGeneratedArtifacts(t, root)
}

func assertWorkerGitIgnoreContainsRequiredLines(t *testing.T, gitignorePath string, required []string) {
	t.Helper()
	raw, err := os.ReadFile(gitignorePath)
	if err != nil {
		t.Fatalf("read %s: %v", gitignorePath, err)
	}
	present := map[string]bool{}
	for _, line := range strings.Split(string(raw), "\n") {
		present[strings.TrimSpace(strings.TrimRight(line, "\r"))] = true
	}
	for _, req := range required {
		if !present[req] {
			t.Errorf("%s is missing required ignore rule %q", gitignorePath, req)
		}
	}
}

func assertWorkerZeroTrackedGeneratedArtifacts(t *testing.T, root string) {
	t.Helper()
	if _, err := os.Stat(filepath.Join(root, ".git")); err != nil {
		return
	}
	if _, err := exec.LookPath("git"); err != nil {
		return
	}
	out, err := exec.Command("git", "-C", root, "ls-files").Output()
	if err != nil {
		t.Fatalf("git ls-files %s: %v", root, err)
	}
	for _, rawLine := range strings.Split(string(out), "\n") {
		rel := strings.TrimSpace(strings.TrimRight(rawLine, "\r"))
		if rel != "" && isForbiddenWorkerTrackedArtifact(filepath.ToSlash(rel)) {
			t.Errorf("generated build artifact %q must not be tracked in git", rel)
		}
	}
}

func isForbiddenWorkerTrackedArtifact(slash string) bool {
	for _, prefix := range []string{"dist/", "build/", "out/", "coverage/", "assets/", "data/"} {
		if strings.HasPrefix(slash, prefix) {
			return true
		}
	}
	for _, part := range strings.Split(slash, "/") {
		if slices.Contains([]string{".next", "_next", "node_modules"}, part) {
			return true
		}
	}
	base := filepath.Base(slash)
	if base == ".env" || strings.HasPrefix(base, ".env.") {
		return true
	}
	for _, suffix := range []string{".exe", ".dll", ".so", ".dylib", ".test", ".tsbuildinfo", ".gguf", ".safetensors", ".onnx", ".env", ".pem", ".key"} {
		if strings.HasSuffix(strings.ToLower(slash), suffix) {
			return true
		}
	}
	return false
}
