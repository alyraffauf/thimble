package cli

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"
)

const (
	oauthHeaderTimeout   = 10 * time.Second
	oauthCallbackTimeout = 30 * time.Second
	oauthShutdownTimeout = 5 * time.Second
)

type oauthLoopbackOptions struct {
	// Listener, if non-nil, is owned and closed by runOAuthLoopbackFlow.
	Listener net.Listener
	// BindErr records a pre-existing listener bind error when the caller
	// attempted to bind a fixed port and wants to fall back to manual paste.
	BindErr error

	CallbackPath   string
	ExpectedURL    string
	AuthorizeURL   string
	OpeningMessage string
	SuccessMessage string
	NoBrowser      bool
	ManualEOFError error
	Stdin          io.Reader
	Stderr         io.Writer
	IsIgnoredError func(error) bool
	FinishCallback func(context.Context, url.Values) error
}

// runOAuthLoopbackFlow owns the shared loopback HTTP callback server, browser
// launcher, optional manual callback paste prompt, and bounded shutdown
// lifecycle for both ATProto and Codex OAuth logins.
func runOAuthLoopbackFlow(ctx context.Context, opts oauthLoopbackOptions) error {
	flowCtx, cancelFlow := context.WithCancel(ctx)
	defer cancelFlow()

	resultCh := make(chan error, 1)
	server := startOAuthCallbackServer(flowCtx, opts, resultCh)
	if server != nil {
		defer shutdownHTTPServer(ctx, server)
	}

	manualCallback := make(chan url.Values, 1)
	pasteOnly := server == nil || opts.NoBrowser

	var browserResult chan error
	if opts.NoBrowser || opts.BindErr != nil || server == nil {
		if opts.BindErr != nil {
			_, _ = fmt.Fprintf(opts.Stderr, "Note: could not bind local callback listener (%v); using manual callback paste.\n", opts.BindErr)
		}
		startManualOAuthPrompt(flowCtx, opts, pasteOnly, manualCallback, resultCh)
	} else {
		msg := opts.OpeningMessage
		if msg == "" {
			msg = "Opening browser to complete login..."
		}
		_, _ = fmt.Fprintln(opts.Stderr, msg)
		browserResult = make(chan error, 1)
		go func() { browserResult <- openBrowser(flowCtx, opts.AuthorizeURL) }()
	}

	for {
		select {
		case err := <-browserResult:
			browserResult = nil
			if err != nil {
				_, _ = fmt.Fprintln(opts.Stderr, "Could not open browser.")
				startManualOAuthPrompt(flowCtx, opts, pasteOnly, manualCallback, resultCh)
			}
		case query := <-manualCallback:
			callCtx, cancel := context.WithTimeout(flowCtx, oauthCallbackTimeout)
			err := opts.FinishCallback(callCtx, query)
			cancel()
			if err != nil {
				return err
			}
			return nil
		case err := <-resultCh:
			return err
		case <-flowCtx.Done():
			return flowCtx.Err()
		}
	}
}

func startOAuthCallbackServer(flowCtx context.Context, opts oauthLoopbackOptions, resultCh chan<- error) *http.Server {
	if opts.Listener == nil {
		return nil
	}
	mux := http.NewServeMux()
	mux.HandleFunc(opts.CallbackPath, func(w http.ResponseWriter, r *http.Request) {
		callCtx, cancel := context.WithTimeout(flowCtx, oauthCallbackTimeout)
		defer cancel()

		err := opts.FinishCallback(callCtx, r.URL.Query())
		if err != nil && opts.IsIgnoredError != nil && opts.IsIgnoredError(err) {
			http.Error(w, "invalid or expired login state", http.StatusBadRequest)
			return
		}
		if err != nil {
			select {
			case resultCh <- err:
			default:
			}
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		select {
		case resultCh <- nil:
		default:
		}
		msg := opts.SuccessMessage
		if msg == "" {
			msg = "Authenticated successfully. You can close this tab."
		}
		_, _ = fmt.Fprintln(w, msg)
	})

	server := &http.Server{
		Addr:              opts.Listener.Addr().String(),
		Handler:           mux,
		ReadHeaderTimeout: oauthHeaderTimeout,
	}
	go func() {
		if err := server.Serve(opts.Listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			select {
			case resultCh <- fmt.Errorf("callback server: %w", err):
			default:
			}
		}
	}()
	return server
}

func startManualOAuthPrompt(
	flowCtx context.Context,
	opts oauthLoopbackOptions,
	pasteOnly bool,
	manualCallback chan<- url.Values,
	resultCh chan<- error,
) {
	_, _ = fmt.Fprintf(opts.Stderr, "Open this URL in your browser:\n%s\n", opts.AuthorizeURL)
	_, _ = fmt.Fprintln(opts.Stderr, "After authorizing, copy the full callback URL from your browser's address bar and paste it here.")
	go func() {
		query, err := promptOAuthCallback(flowCtx, opts.Stdin, opts.Stderr, opts.ExpectedURL)
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return
		}
		if errors.Is(err, io.EOF) {
			if pasteOnly && opts.ManualEOFError != nil {
				select {
				case resultCh <- opts.ManualEOFError:
				case <-flowCtx.Done():
				}
			}
			return
		}
		if err != nil {
			select {
			case resultCh <- err:
			case <-flowCtx.Done():
			}
			return
		}
		select {
		case manualCallback <- query:
		case <-flowCtx.Done():
		}
	}()
}

func promptOAuthCallback(ctx context.Context, reader io.Reader, writer io.Writer, expectedURL string) (url.Values, error) {
	buffered := bufio.NewReader(reader)
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		_, _ = fmt.Fprint(writer, "Callback URL: ")
		line, readErr := buffered.ReadString('\n')
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if readErr != nil && readErr != io.EOF {
			return nil, fmt.Errorf("read callback URL: %w", readErr)
		}
		if readErr == io.EOF && strings.TrimSpace(line) == "" {
			return nil, io.EOF
		}
		query, err := parseOAuthCallback(line, expectedURL)
		if err == nil {
			return query, nil
		}
		_, _ = fmt.Fprintln(writer, err)
		if readErr == io.EOF {
			return nil, io.EOF
		}
	}
}

func parseOAuthCallback(line, expectedURL string) (url.Values, error) {
	callback, err := url.Parse(strings.TrimSpace(line))
	if err != nil {
		return nil, fmt.Errorf("parse callback URL: %w", err)
	}
	expected, err := url.Parse(expectedURL)
	if err != nil {
		return nil, err
	}
	if callback.Scheme != expected.Scheme || callback.Host != expected.Host || callback.Path != expected.Path || callback.User != nil || callback.Fragment != "" {
		return nil, fmt.Errorf("callback URL must start with %s", expectedURL)
	}
	query, err := url.ParseQuery(callback.RawQuery)
	if err != nil {
		return nil, fmt.Errorf("parse callback query: %w", err)
	}
	if query.Get("state") == "" || (query.Get("code") == "" && query.Get("error") == "") {
		return nil, errors.New("callback URL must include state and code or error parameters")
	}
	return query, nil
}

func shutdownHTTPServer(ctx context.Context, srv *http.Server) {
	if srv == nil {
		return
	}
	shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), oauthShutdownTimeout)
	defer cancel()
	_ = srv.Shutdown(shutdownCtx)
}

func openBrowser(ctx context.Context, targetURL string) error {
	var (
		cmd  string
		args []string
	)
	switch runtime.GOOS {
	case "darwin":
		cmd = "open"
		args = []string{targetURL}
	case "windows":
		cmd = "cmd"
		args = []string{"/c", "start", targetURL}
	default:
		if isWSL() {
			cmd = "powershell.exe"
			args = []string{"-NoProfile", "-Command", "Start-Process -FilePath $args[0]", targetURL}
		} else {
			cmd = "xdg-open"
			args = []string{targetURL}
		}
	}
	//nolint:gosec // executes fixed platform browser launcher with OAuth authorize URL
	return exec.CommandContext(ctx, cmd, args...).Run()
}

func isWSL() bool {
	if os.Getenv("WSL_DISTRO_NAME") != "" {
		return true
	}
	data, err := os.ReadFile("/proc/sys/kernel/osrelease")
	if err != nil {
		return false
	}
	s := strings.ToLower(string(data))
	return strings.Contains(s, "microsoft") || strings.Contains(s, "wsl")
}
