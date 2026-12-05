package atpauth

import (
	"fmt"
	"os"
	"strings"
)

const (
	// EnvAccountVar identifies the ATProto account (handle or DID) to use.
	EnvAccountVar = "THIMBLE_ACCOUNT"
	// EnvAppPasswordVar supplies an ATProto app password directly via environment variable.
	EnvAppPasswordVar = "THIMBLE_APP_PASSWORD"
	// EnvAppPasswordFileVar points to a file containing the ATProto app password
	// (e.g. systemd LoadCredential, agenix, or sops-nix).
	EnvAppPasswordFileVar = "THIMBLE_APP_PASSWORD_FILE"
)

// EnvAccount returns the account handle or DID set in THIMBLE_ACCOUNT, if any.
func EnvAccount() string {
	return strings.TrimSpace(os.Getenv(EnvAccountVar))
}

// HasEnvAppPassword reports whether either THIMBLE_APP_PASSWORD_FILE or
// THIMBLE_APP_PASSWORD is set in the current process environment.
func HasEnvAppPassword() bool {
	return strings.TrimSpace(os.Getenv(EnvAppPasswordFileVar)) != "" ||
		strings.TrimSpace(os.Getenv(EnvAppPasswordVar)) != ""
}

// ResolveEnvAppPassword resolves the app password from THIMBLE_APP_PASSWORD_FILE
// or THIMBLE_APP_PASSWORD (in that precedence order).
func ResolveEnvAppPassword() (string, error) {
	if path := strings.TrimSpace(os.Getenv(EnvAppPasswordFileVar)); path != "" {
		raw, err := os.ReadFile(path)
		if err != nil {
			return "", fmt.Errorf("read %s %q: %w", EnvAppPasswordFileVar, path, err)
		}
		password := strings.TrimSpace(string(raw))
		if password == "" {
			return "", fmt.Errorf("%s %q is empty", EnvAppPasswordFileVar, path)
		}
		return password, nil
	}
	return strings.TrimSpace(os.Getenv(EnvAppPasswordVar)), nil
}

// EnvSecretVars returns the environment variable names that carry credentials
// and must be scrubbed from untrusted subprocesses (such as ACP LLM harnesses).
func EnvSecretVars() []string {
	return []string{EnvAppPasswordVar, EnvAppPasswordFileVar}
}
