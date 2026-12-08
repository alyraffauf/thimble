//go:build linux

package codexauth

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const bindMountHelperEnv = "THIMBLE_CODEX_BIND_MOUNT_HELPER_DATA"

// fileSourceManager stores expired insecure-file credentials under dataDir
// and returns a manager (without keyring) that must refresh them.
func fileSourceManager(t *testing.T, srv *mockCodexOAuthServer, dataDir string) *TokenManager {
	t.Helper()
	clock := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	mgr := NewTokenManager(ManagerOptions{
		DataDir:      dataDir,
		DisableRing:  true,
		CodexCLIPath: "-",
		Endpoints:    Endpoints{TokenURL: srv.srv.URL},
		HTTPClient:   srv.srv.Client(),
		Now:          func() time.Time { return clock },
	})
	if _, err := os.Stat(mgr.FilePath()); os.IsNotExist(err) {
		srv.register("rt-file")
		if err := writeCredentialsFile(mgr.FilePath(), Credentials{
			AccessToken: "acc", RefreshToken: "rt-file", AccountID: "acct-a", ExpiresAt: clock.Add(-time.Minute),
		}); err != nil {
			t.Fatal(err)
		}
	}
	return mgr
}

func assertRefusedBeforeExchange(t *testing.T, srv *mockCodexOAuthServer, mgr *TokenManager) {
	t.Helper()
	_, _, err := mgr.AccessToken(context.Background())
	if err == nil || !strings.Contains(err.Error(), "mounted separately") {
		t.Fatalf("AccessToken err = %v, want separate-mount refusal", err)
	}
	if calls := srv.calls.Load(); calls != 0 {
		t.Fatalf("token endpoint called %d times before refusing an unreplaceable file", calls)
	}
}

func TestRefreshRefusesFileWithDifferentMountID(t *testing.T) {
	t.Setenv(EnvAuthFileVar, "")
	srv := newMockCodexOAuthServer()
	defer srv.close()
	mgr := fileSourceManager(t, srv, t.TempDir())

	orig := mountIDOf
	t.Cleanup(func() { mountIDOf = orig })
	mountIDOf = func(path string) (uint64, bool, error) {
		if path == mgr.FilePath() {
			return 99, true, nil
		}
		return 1, true, nil
	}
	assertRefusedBeforeExchange(t, srv, mgr)

	// Same mount ID: the refresh proceeds.
	mountIDOf = func(string) (uint64, bool, error) { return 1, true, nil }
	if _, _, err := mgr.AccessToken(context.Background()); err != nil {
		t.Fatalf("AccessToken on same mount: %v", err)
	}
}

func TestRefreshRefusesFileListedAsMountPointInMountInfo(t *testing.T) {
	t.Setenv(EnvAuthFileVar, "")
	srv := newMockCodexOAuthServer()
	defer srv.close()
	dataDir := filepath.Join(t.TempDir(), "data dir") // space is escaped as \040
	mgr := fileSourceManager(t, srv, dataDir)

	origID, origInfo := mountIDOf, mountInfoPath
	t.Cleanup(func() { mountIDOf, mountInfoPath = origID, origInfo })
	mountIDOf = func(string) (uint64, bool, error) { return 0, false, nil }
	resolvedDir, err := filepath.EvalSymlinks(filepath.Dir(mgr.FilePath()))
	if err != nil {
		t.Fatal(err)
	}
	escaped := strings.ReplaceAll(filepath.Join(resolvedDir, "codex.json"), " ", `\040`)
	info := filepath.Join(t.TempDir(), "mountinfo")
	content := "22 1 8:1 / / rw - ext4 /dev/sda1 rw\n" +
		"40 22 8:1 /src/auth.json " + escaped + " rw,relatime - ext4 /dev/sda1 rw\n"
	if err := os.WriteFile(info, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	mountInfoPath = info
	assertRefusedBeforeExchange(t, srv, mgr)
}

func TestUnescapeMountInfo(t *testing.T) {
	for in, want := range map[string]string{
		`/plain`:            "/plain",
		`/a\040b`:           "/a b",
		`/tab\011x\012y`:    "/tab\tx\ny",
		`/back\134slash`:    `/back\slash`,
		`/short\04`:         `/short\04`,
		`/not\999octal`:     `/not\999octal`,
		`/trailing\`:        `/trailing\`,
		`/a\040\040spaces`:  "/a  spaces",
		`/mixed\040and\134`: `/mixed and\`,
	} {
		if got := unescapeMountInfo(in); got != want {
			t.Errorf("unescapeMountInfo(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestRefreshRefusesRealSingleFileBindMount bind-mounts a file over the
// credentials path inside an unprivileged user+mount namespace and runs the
// helper test there.
func TestRefreshRefusesRealSingleFileBindMount(t *testing.T) {
	if os.Getenv(bindMountHelperEnv) != "" {
		t.Skip("running as helper")
	}
	unshare, err := exec.LookPath("unshare")
	if err != nil {
		t.Skip("unshare not available")
	}
	if out, cmdErr := exec.CommandContext(t.Context(), unshare, "-rm", "true").CombinedOutput(); cmdErr != nil { //nolint:gosec // test probes unshare located via exec.LookPath
		t.Skipf("unprivileged user namespaces unavailable: %v %s", cmdErr, out)
	}
	dataDir := t.TempDir()
	authFile := filepath.Join(dataDir, "auth", "codex.json")
	if err = os.MkdirAll(filepath.Dir(authFile), 0o700); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(authFile, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(t.TempDir(), "mounted.json")
	creds, err := marshalCredentialsFile(Credentials{
		AccessToken: "acc", RefreshToken: "rt-file", AccountID: "acct-a",
		ExpiresAt: time.Date(2026, 6, 1, 11, 0, 0, 0, time.UTC),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(src, creds, 0o600); err != nil {
		t.Fatal(err)
	}

	cmd := exec.CommandContext(t.Context(), unshare, "-rm", "sh", "-c", `mount --bind "$1" "$2" && exec "$3" -test.run '^TestBindMountHelper$' -test.v`, //nolint:gosec // test re-execs current test binary in isolated mount namespace
		"sh", src, authFile, os.Args[0])
	cmd.Env = append(os.Environ(), bindMountHelperEnv+"="+dataDir)
	out, err := cmd.CombinedOutput()
	if err != nil {
		if strings.Contains(string(out), "mount:") {
			t.Skipf("bind mount not permitted in namespace: %s", out)
		}
		t.Fatalf("helper failed: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "BIND-MOUNT-HELPER-OK") {
		t.Fatalf("helper did not run:\n%s", out)
	}
}

func TestBindMountHelper(t *testing.T) {
	dataDir := os.Getenv(bindMountHelperEnv)
	if dataDir == "" {
		t.Skip("only runs inside TestRefreshRefusesRealSingleFileBindMount")
	}
	t.Setenv(EnvAuthFileVar, "")
	srv := newMockCodexOAuthServer()
	defer srv.close()
	srv.register("rt-file")
	mgr := fileSourceManager(t, srv, dataDir)
	assertRefusedBeforeExchange(t, srv, mgr)
	t.Log("BIND-MOUNT-HELPER-OK")
}
