package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/alyraffauf/thimble/internal/config"
)

const defaultHealthcheckTimeout = 5 * time.Second

type healthcheckOutput struct {
	OK     bool   `json:"ok"`
	URL    string `json:"url"`
	Status int    `json:"status"`
}

func newHealthcheckCmd(loadCfg func() (*config.Config, error), opts Options) *cobra.Command {
	var (
		addr    string
		ready   bool
		timeout time.Duration
	)
	cmd := &cobra.Command{
		Use:   "healthcheck",
		Short: "Probe a running thimble daemon's /healthz or /readyz endpoint",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			target, err := healthcheckTarget(addr, loadCfg)
			if err != nil {
				return err
			}

			endpoint, err := buildHealthcheckURL(target, ready)
			if err != nil {
				return err
			}
			if timeout <= 0 {
				timeout = defaultHealthcheckTimeout
			}

			ctx, cancel := context.WithTimeout(cmd.Context(), timeout)
			defer cancel()

			client := opts.HTTPClient
			if client == nil {
				client = &http.Client{Timeout: timeout}
			}

			req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, http.NoBody)
			if err != nil {
				return fmt.Errorf("build healthcheck request: %w", err)
			}
			resp, err := client.Do(req)
			if err != nil {
				return fmt.Errorf("healthcheck %s failed: %w", endpoint, err)
			}
			body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()

			if resp.StatusCode < 200 || resp.StatusCode >= 300 {
				msg := strings.TrimSpace(string(body))
				if msg != "" {
					return fmt.Errorf("healthcheck %s returned HTTP %d: %s", endpoint, resp.StatusCode, msg)
				}
				return fmt.Errorf("healthcheck %s returned HTTP %d", endpoint, resp.StatusCode)
			}

			out := healthcheckOutput{
				OK:     true,
				URL:    endpoint,
				Status: resp.StatusCode,
			}
			return outputCommand(cmd, out, func(r healthcheckOutput) error {
				_, err := fmt.Fprintf(cmd.OutOrStdout(), "ok (%d %s)\n", r.Status, r.URL)
				return err
			})
		},
	}

	cmd.Flags().StringVar(&addr, "addr", "", "Daemon health address or URL (defaults to daemon.health_addr / THIMBLE_DAEMON_HEALTH_ADDR)")
	cmd.Flags().BoolVar(&ready, "ready", false, "Check /readyz (readiness) instead of /healthz (liveness)")
	cmd.Flags().DurationVar(&timeout, "timeout", defaultHealthcheckTimeout, "HTTP probe timeout")
	return cmd
}

// healthcheckTarget resolves the address to probe. An explicit --addr wins and
// skips config loading entirely, so operators can still probe a daemon whose
// config this process cannot read. Otherwise the address comes from
// daemon.health_addr; config.Load already tolerates a missing default config
// file, so any error here is a real problem (malformed TOML, bad env value,
// unreadable secret file) and is reported instead of silently probing a
// guessed address.
func healthcheckTarget(addr string, loadCfg func() (*config.Config, error)) (string, error) {
	if target := strings.TrimSpace(addr); target != "" {
		return target, nil
	}
	cfg, err := loadCfg()
	if err != nil {
		return "", fmt.Errorf("load config: %w", err)
	}
	target := strings.TrimSpace(cfg.Daemon.HealthAddr)
	if target == "" {
		return "", errors.New("health server disabled: daemon.health_addr (THIMBLE_DAEMON_HEALTH_ADDR) is not set; configure it or pass --addr")
	}
	return target, nil
}

func buildHealthcheckURL(rawAddr string, ready bool) (string, error) {
	path := "/healthz"
	if ready {
		path = "/readyz"
	}

	trimmed := strings.TrimSpace(rawAddr)
	if trimmed == "" {
		return "", errors.New("healthcheck address must not be empty")
	}

	if strings.HasPrefix(trimmed, "http://") || strings.HasPrefix(trimmed, "https://") {
		u, err := url.Parse(trimmed)
		if err != nil || u.Host == "" {
			return "", fmt.Errorf("invalid healthcheck URL %q", rawAddr)
		}
		if u.Path == "" || u.Path == "/" {
			u.Path = path
		}
		return u.String(), nil
	}

	host, port, err := net.SplitHostPort(trimmed)
	if err != nil {
		return "", fmt.Errorf("invalid healthcheck address %q (expected host:port): %w", rawAddr, err)
	}
	if strings.TrimSpace(port) == "" {
		return "", fmt.Errorf("invalid healthcheck address %q: missing port", rawAddr)
	}
	switch host {
	case "", "0.0.0.0":
		host = "127.0.0.1"
	case "::":
		host = "::1"
	}
	rawURL := "http://" + net.JoinHostPort(host, port) + path
	u, err := url.Parse(rawURL)
	if err != nil || u.Host == "" || u.User != nil || u.Path != path || u.RawQuery != "" || u.Fragment != "" {
		return "", fmt.Errorf("invalid healthcheck address %q", rawAddr)
	}
	return u.String(), nil
}
