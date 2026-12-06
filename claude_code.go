package main

import (
	"errors"
	"os"
	"os/exec"
	"strings"

	"jawa/internal/claudeengine"
)

const (
	engineKit    = "kit"
	engineClaude = "claude-code"
)

// claudeCode is the one engine behind the claude-code agent. It is configured
// after flags are parsed and before the first task is admitted.
var claudeCode = claudeengine.New()

// selectedEngine resolves --engine, then JAWA_ENGINE, then Kit. BONNIE fixes
// who builds the agent when it is constructed, which is before Cobra parses
// flags, so the flag is read from the arguments here.
func selectedEngine(args []string) (string, error) {
	engine := envOr("JAWA_ENGINE", engineKit)
	for i, arg := range args {
		if arg == "--" {
			break
		}
		if value, ok := strings.CutPrefix(arg, "--engine="); ok {
			engine = value
		} else if arg == "--engine" && i+1 < len(args) {
			engine = args[i+1]
		}
	}
	if engine != engineKit && engine != engineClaude {
		return "", errors.New("jawa: unknown engine; expected kit or claude-code")
	}
	return engine, nil
}

// claudeCodeConfig binds the engine to the trusted report bridge. Claude Code
// runs in workRoot/<run> with permission checks bypassed and no sandbox: the
// host is the isolation. Its environment is this process's without the broker
// credentials, plus the coding settings a Kit sandbox would receive.
func claudeCodeConfig(binary, model, workRoot string, coding map[string]string) (claudeengine.Config, error) {
	path, err := exec.LookPath(binary)
	if err != nil {
		return claudeengine.Config{}, errors.New("jawa: the claude-code engine needs the Claude Code executable; install it or set JAWA_CLAUDE_BIN")
	}
	config := claudeengine.Config{
		Binary:           path,
		Model:            model,
		WorkRoot:         workRoot,
		Env:              claudeCodeEnv(os.Environ(), coding),
		Instructions:     _instructions,
		Reports:          &trustedReports,
		ReportPrompt:     reportGeneric,
		MaxContinuations: maxCompletionContinuations,
	}
	if _, err := exec.LookPath("lightpanda"); err == nil {
		config.MCPServers = map[string]any{"lightpanda": map[string]any{
			"type": "stdio", "command": "lightpanda", "args": []string{"mcp"},
			"env": map[string]string{"LIGHTPANDA_DISABLE_TELEMETRY": "true"},
		}}
	}
	return config, nil
}

func claudeCodeEnv(inherited []string, coding map[string]string) []string {
	env := make([]string, 0, len(inherited)+len(coding))
	for _, kv := range inherited {
		name, _, _ := strings.Cut(kv, "=")
		if _, replaced := coding[name]; replaced || strings.HasPrefix(name, "NATS_") {
			continue
		}
		// A credential the operator removed for coding must not come back
		// from the inherited environment.
		if name == "GITHUB_TOKEN" || name == "FORGEJO_TOKEN" || name == "JAWA_FORGEJO_TOKEN" {
			continue
		}
		env = append(env, kv)
	}
	for name, value := range coding {
		env = append(env, name+"="+value)
	}
	return env
}
