package acpclient

import (
	"cmp"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/alyraffauf/thimble/internal/atpauth"
	"github.com/alyraffauf/thimble/internal/config"
	"github.com/alyraffauf/thimble/internal/mcpserver"
	"github.com/coder/acp-go-sdk"
)

func (r *Runner) resolveMCPBinary() string {
	if strings.TrimSpace(r.mcpBinary) != "" {
		return r.mcpBinary
	}
	if exe, err := os.Executable(); err == nil {
		return exe
	}
	return "thimble"
}

// BuildThimbleMCPServer constructs the ACP stdio McpServer entry for thimble's
// built-in reviewer MCP server (`thimble mcp`), forwarding native Tangled auth
// without placing raw passwords in command-line arguments.
func BuildThimbleMCPServer(binary string, tangledCfg config.TangledConfig, dataDir, metaFile, receiptsFile string) acp.McpServer {
	return BuildThimbleMCPServerWithAccount(binary, tangledCfg, dataDir, "", metaFile, receiptsFile)
}

// BuildThimbleMCPServerWithAccount behaves like BuildThimbleMCPServer and
// forwards an explicit --account override (or THIMBLE_ACCOUNT) plus any
// env-var app password source exclusively to the MCP server subprocess.
func BuildThimbleMCPServerWithAccount(binary string, tangledCfg config.TangledConfig, dataDir, account, metaFile, receiptsFile string) acp.McpServer {
	command := strings.TrimSpace(binary)
	if command == "" {
		command = "thimble"
	}
	if !filepath.IsAbs(command) {
		if resolved, err := exec.LookPath(command); err == nil {
			command = resolved
		}
	}

	args := []string{"mcp"}
	addFlag := func(flag, value string) {
		if strings.TrimSpace(value) != "" {
			args = append(args, flag, value)
		}
	}
	addFlag("--meta-file", metaFile)
	addFlag("--receipts-file", receiptsFile)
	addFlag("--appview-url", tangledCfg.AppViewURL)
	addFlag("--data-dir", dataDir)
	if tangledCfg.Timeout > 0 {
		args = append(args, "--timeout", tangledCfg.Timeout.String())
	}

	effectiveAccount := strings.TrimSpace(cmp.Or(account, atpauth.EnvAccount()))
	addFlag("--account", effectiveAccount)

	envVars := []acp.EnvVariable{}
	if path := strings.TrimSpace(os.Getenv(atpauth.EnvAppPasswordFileVar)); path != "" {
		envVars = append(envVars, acp.EnvVariable{Name: atpauth.EnvAppPasswordFileVar, Value: path})
	} else if pw := strings.TrimSpace(os.Getenv(atpauth.EnvAppPasswordVar)); pw != "" {
		envVars = append(envVars, acp.EnvVariable{Name: atpauth.EnvAppPasswordVar, Value: pw})
	}

	return acp.McpServer{
		Stdio: &acp.McpServerStdio{
			Name:    mcpserver.ServerName,
			Command: command,
			Args:    args,
			Env:     envVars,
		},
	}
}
