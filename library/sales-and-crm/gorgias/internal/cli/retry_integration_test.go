package cli

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
)

func captureStderrForTest(t *testing.T, fn func()) string {
	t.Helper()
	old := os.Stderr
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	os.Stderr = w
	outCh := make(chan string, 1)
	go func() {
		b, _ := io.ReadAll(r)
		outCh <- string(b)
	}()
	fn()
	_ = w.Close()
	os.Stderr = old
	_ = r.Close()
	return <-outCh
}

func TestExecute_RateLimitExhaustionPrintsAlertAndExitsNonzero(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		http.Error(w, "slow down", http.StatusTooManyRequests)
	}))
	defer srv.Close()

	t.Setenv("GORGIAS_BASE_URL", srv.URL)
	t.Setenv("GORGIAS_CONFIG", t.TempDir()+"/missing-config.toml")
	t.Setenv("GORGIAS_USERNAME", "")
	t.Setenv("GORGIAS_API_KEY", "")
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("GORGIAS_AUTO_REFRESH_TTL", "")
	t.Setenv("GORGIAS_PP_MAX_RETRIES", "1")
	t.Setenv("GORGIAS_PP_RETRY_BASE_DELAY_MS", "1")
	t.Setenv("GORGIAS_PP_RETRY_BUDGET_SECONDS", "5")

	oldArgs := os.Args
	os.Args = []string{"gorgias-pp-cli", "--data-source", "live", "account", "get"}
	defer func() { os.Args = oldArgs }()

	var execErr error
	stderr := captureStderrForTest(t, func() {
		execErr = Execute()
	})
	if execErr == nil {
		t.Fatal("Execute should fail when 429 retries are exhausted")
	}
	if got := ExitCode(execErr); got != 7 {
		t.Errorf("ExitCode = %d, want rate-limit exit code 7", got)
	}
	if !strings.Contains(stderr, "gorgias-pp-cli ALERT: Gorgias rate limit persisted after 1 retries") {
		t.Errorf("stderr missing single-line rate-limit alert: %q", stderr)
	}
	if !strings.Contains(stderr, "request NOT completed") {
		t.Errorf("stderr missing not-completed alert suffix: %q", stderr)
	}
	if got := atomic.LoadInt32(&calls); got != 2 {
		t.Errorf("server calls = %d, want initial try plus 1 retry", got)
	}
}

func TestExecute_MaxRetriesZeroFlagDisablesRetries(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		http.Error(w, "slow down", http.StatusTooManyRequests)
	}))
	defer srv.Close()

	t.Setenv("GORGIAS_BASE_URL", srv.URL)
	t.Setenv("GORGIAS_CONFIG", t.TempDir()+"/missing-config.toml")
	t.Setenv("GORGIAS_USERNAME", "")
	t.Setenv("GORGIAS_API_KEY", "")
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("GORGIAS_AUTO_REFRESH_TTL", "")
	t.Setenv("GORGIAS_PP_MAX_RETRIES", "5")

	oldArgs := os.Args
	os.Args = []string{"gorgias-pp-cli", "--data-source", "live", "--max-retries", "0", "account", "get"}
	defer func() { os.Args = oldArgs }()

	var execErr error
	_ = captureStderrForTest(t, func() {
		execErr = Execute()
	})
	if execErr == nil {
		t.Fatal("Execute should fail on 429")
	}
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Errorf("server calls = %d, want exactly 1 with --max-retries 0 overriding env", got)
	}
}
