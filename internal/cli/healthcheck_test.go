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
)

// newHealthServer returns a server answering every probe with 200 and a
// counter of requests it received.
func newHealthServer(t *testing.T) (*httptest.Server, *atomic.Int64) {
	t.Helper()
	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)
	return srv, &hits
}

// isolateConfigSearch removes ambient config and points the default config
// search at an empty directory so only what the test sets is visible.
func isolateConfigSearch(t *testing.T) {
	t.Helper()
	scrubAmbientEnv(t)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Chdir(t.TempDir())
}

func runHealthcheck(t *testing.T, args ...string) (string, error) {
	t.Helper()
	cmd := NewRootCmd()
	var out, errOut bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&errOut)
	cmd.SetArgs(append([]string{"healthcheck"}, args...))
	err := cmd.Execute()
	return out.String(), err
}

func writeBrokenConfig(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte("[daemon\nhealth_addr = "), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestHealthcheckBrokenConfigFileWithoutAddrFails(t *testing.T) {
	isolateConfigSearch(t)
	_, hits := newHealthServer(t)

	_, err := runHealthcheck(t, "--config", writeBrokenConfig(t))
	if err == nil || !strings.Contains(err.Error(), "load config") {
		t.Fatalf("healthcheck with broken config = %v, want load config error", err)
	}
	if n := hits.Load(); n != 0 {
		t.Fatalf("health server received %d probes, want none", n)
	}
}

func TestHealthcheckBrokenEnvConfigWithoutAddrFails(t *testing.T) {
	isolateConfigSearch(t)
	t.Setenv("THIMBLE_DAEMON_HEALTH_ADDR", "127.0.0.1:8080")
	t.Setenv("THIMBLE_DAEMON_SHUTDOWN_TIMEOUT", "not-a-duration")

	_, err := runHealthcheck(t)
	if err == nil || !strings.Contains(err.Error(), "load config") {
		t.Fatalf("healthcheck with invalid env config = %v, want load config error", err)
	}
}

func TestHealthcheckAddrOverridesBrokenConfig(t *testing.T) {
	isolateConfigSearch(t)
	srv, hits := newHealthServer(t)

	out, err := runHealthcheck(t, "--config", writeBrokenConfig(t), "--addr", srv.URL)
	if err != nil {
		t.Fatalf("healthcheck --addr with broken config: %v", err)
	}
	if hits.Load() != 1 || !strings.Contains(out, srv.URL+"/healthz") {
		t.Fatalf("healthcheck --addr probed %d times with output %q, want one probe of %s/healthz", hits.Load(), out, srv.URL)
	}
}

func TestHealthcheckDisabledHealthServerFails(t *testing.T) {
	isolateConfigSearch(t)

	_, err := runHealthcheck(t)
	if err == nil || !strings.Contains(err.Error(), "health server disabled") {
		t.Fatalf("healthcheck with no health_addr = %v, want health server disabled error", err)
	}
}

// TestHealthcheckUsesEnvHealthAddrWithoutConfigFile mirrors the OCI image,
// which runs a bare `thimble healthcheck` with no config file and
// THIMBLE_DAEMON_HEALTH_ADDR set to a wildcard bind address.
func TestHealthcheckUsesEnvHealthAddrWithoutConfigFile(t *testing.T) {
	isolateConfigSearch(t)
	srv, hits := newHealthServer(t)
	port := srv.URL[strings.LastIndex(srv.URL, ":")+1:]
	t.Setenv("THIMBLE_DAEMON_HEALTH_ADDR", "0.0.0.0:"+port)

	if _, err := runHealthcheck(t, "--ready"); err != nil {
		t.Fatalf("healthcheck from env health_addr: %v", err)
	}
	if hits.Load() != 1 {
		t.Fatalf("health server received %d probes, want 1", hits.Load())
	}
}
