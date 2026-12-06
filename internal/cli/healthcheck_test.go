package cli

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/alyraffauf/thimble/internal/config"
)

func TestBuildHealthcheckURLNormalization(t *testing.T) {
	tests := []struct {
		addr  string
		ready bool
		want  string
	}{
		{addr: ":8080", ready: false, want: "http://127.0.0.1:8080/healthz"},
		{addr: "0.0.0.0:9090", ready: true, want: "http://127.0.0.1:9090/readyz"},
		{addr: "[::]:8080", ready: false, want: "http://[::1]:8080/healthz"},
		{addr: "127.0.0.1:8081", ready: true, want: "http://127.0.0.1:8081/readyz"},
		{addr: "http://127.0.0.1:8081", ready: true, want: "http://127.0.0.1:8081/readyz"},
	}
	for _, tc := range tests {
		got, err := buildHealthcheckURL(tc.addr, tc.ready)
		if err != nil {
			t.Fatalf("buildHealthcheckURL(%q, %v) error = %v", tc.addr, tc.ready, err)
		}
		if got != tc.want {
			t.Fatalf("buildHealthcheckURL(%q, %v) = %q, want %q", tc.addr, tc.ready, got, tc.want)
		}
	}
}

func TestHealthcheckCommandProbesHealthzAndReadyz(t *testing.T) {
	var ready atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/healthz":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"status":"ok"}`))
		case "/readyz":
			if ready.Load() {
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"status":"ready"}`))
				return
			}
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"status":"not_ready"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	addr := strings.TrimPrefix(srv.URL, "http://")
	t.Setenv("THIMBLE_DAEMON_HEALTH_ADDR", addr)

	// Default probe checks /healthz using THIMBLE_DAEMON_HEALTH_ADDR.
	var out bytes.Buffer
	cmd := NewRootCmdWithOptions(Options{HTTPClient: srv.Client()})
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs([]string{"healthcheck"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("healthcheck /healthz error = %v\noutput: %s", err, out.String())
	}
	if !strings.Contains(out.String(), "/healthz") {
		t.Fatalf("unexpected healthcheck output: %q", out.String())
	}

	// --ready fails while /readyz returns 503.
	out.Reset()
	cmd = NewRootCmdWithOptions(Options{HTTPClient: srv.Client()})
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs([]string{"healthcheck", "--ready"})
	if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "HTTP 503") {
		t.Fatalf("healthcheck --ready (not ready) = %v, want HTTP 503 error", err)
	}

	// --ready succeeds once /readyz returns 200.
	ready.Store(true)
	out.Reset()
	cmd = NewRootCmdWithOptions(Options{HTTPClient: srv.Client()})
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs([]string{"--json", "healthcheck", "--ready", "--addr", addr})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("healthcheck --ready error = %v", err)
	}
	if !strings.Contains(out.String(), `"ok": true`) || !strings.Contains(out.String(), "/readyz") {
		t.Fatalf("unexpected JSON healthcheck output: %s", out.String())
	}
}

func TestProviderAPIKeySupportsFileSecrets(t *testing.T) {
	dir := t.TempDir()
	keyFile := filepath.Join(dir, "anthropic.key")
	if err := os.WriteFile(keyFile, []byte("sk-ant-from-file\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-from-env")
	t.Setenv("ANTHROPIC_API_KEY_FILE", "")
	got, err := providerAPIKey(config.ProviderAnthropic)
	if err != nil || got != "sk-ant-from-env" {
		t.Fatalf("providerAPIKey(env) = (%q, %v), want sk-ant-from-env", got, err)
	}

	t.Setenv("ANTHROPIC_API_KEY_FILE", keyFile)
	got, err = providerAPIKey(config.ProviderAnthropic)
	if err != nil || got != "sk-ant-from-file" {
		t.Fatalf("providerAPIKey(file) = (%q, %v), want sk-ant-from-file", got, err)
	}

	t.Setenv("OPENAI_API_KEY_FILE", filepath.Join(dir, "missing.key"))
	if _, err := providerAPIKey(config.ProviderOpenAI); err == nil {
		t.Fatal("expected error for missing OPENAI_API_KEY_FILE")
	}

	emptyFile := filepath.Join(dir, "empty.key")
	if err := os.WriteFile(emptyFile, []byte("   \n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("OPENROUTER_API_KEY_FILE", emptyFile)
	if _, err := providerAPIKey(config.ProviderOpenRouter); err == nil {
		t.Fatal("expected error for empty OPENROUTER_API_KEY_FILE")
	}
}
