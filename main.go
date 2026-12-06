// Command serves the agent defined by this tree.
//
// This file is yours; BONNIE never rewrites it. The tree's data lives at its
// default paths — instructions.md is the system prompt, context/ supplies the
// agent's root for files — and the tools under tools/ are wired by codegen
// into bonnie_gen.go. Everything else is an option below.
package main

import (
	"errors"
	"fmt"
	"jawa/internal/agentconcurrency"
	"jawa/internal/orchestrator"
	"log"
	"os"
	"strconv"
	"time"

	"github.com/mark3labs/bonnie"
	natschannel "github.com/mark3labs/bonnie/channel/nats"
	"github.com/mark3labs/bonnie/sandbox"
	kit "github.com/mark3labs/kit/pkg/kit"
	"github.com/spf13/cobra"
	"github.com/subosito/gotenv"
)

const (
	defaultModel          = "opencode/glm-5.3-flash"
	defaultSandboxRoot    = ".bonnie/workspaces"
	defaultSandboxImage   = "ghcr.io/mark3labs/jawa:latest"
	defaultPresenceBucket = "jawa_agents"
)

// Load preserves exported environment values and ignores an absent file.
// Parser errors may contain secrets, so do not include them in diagnostics.
func loadEnvFile(path string) error {
	if err := gotenv.Load(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("could not load %s; check permissions and dotenv syntax", path)
	}
	return nil
}

func main() {
	if err := loadEnvFile(".env"); err != nil {
		log.Print(err)
		os.Exit(1)
	}
	engine, err := selectedEngine(os.Args[1:])
	if err != nil {
		log.Print(err)
		os.Exit(1)
	}
	options := []bonnie.Option{
		// Default to loopback outside Docker. Container port publishing must
		// restrict access to this unauthenticated API.
		bonnie.WithAddr(envOr("JAWA_HTTP_ADDR", "127.0.0.1:8080")),
		bonnie.WithCommand(func(root *cobra.Command, agent *bonnie.Agent) {
			root.AddCommand(orchestrator.Command())
			configureServingFor(root, agent, engine)
			// BONNIE also exposes an explicit `serve` command.
			for _, cmd := range root.Commands() {
				if cmd.Name() == "serve" {
					configureServingFor(cmd, agent, engine)
				}
			}
		}),
		bonnie.WithActivityLogger(newRedactedActivity(os.Stdout)),
	}
	if engine == engineClaude {
		// The factory owns the agent: BONNIE refuses the Kit options below
		// beside it. The engine does their work itself (see claude_code.go).
		options = append(options, bonnie.WithAgentFactory(claudeCode.Factory))
	} else {
		options = append(options,
			bonnie.WithModel(startupModel()),
			bonnie.WithRunSandboxCleanup(sandboxCleanupPolicy()),
			bonnie.WithCompletionHook(completionPolicy(trustedReports.MissingReport)),
			bonnie.WithKitSetup(trustedReports.Setup),
			bonnie.WithoutHumanInput(),
			bonnie.WithKit(func(o *kit.Options) {
				o.MCPConfig = lightpandaMCPConfig()
			}),

			// Local provides run directories, NOT isolation. Commands inherit the
			// server environment and can access other container files. Only run
			// trusted tasks; use Docker/microVM sandboxes for stronger isolation.
			//
			//	bonnie.WithSandbox(sandbox.Docker()),
			//	bonnie.WithNetwork(sandbox.NetworkPolicy{Mode: sandbox.NetworkDenyAll}),

			// Chat channels mount beside the HTTP channel. Their credentials
			// come from the environment, never from this file.
			//
			//	bonnie.WithSlack(slack.Config{}),
			//	bonnie.WithDiscord(discord.Config{}),
			//	bonnie.WithTelegram(telegram.Config{Username: "mybot"}),
			//	bonnie.WithGitHub(github.Config{BotName: "mybot"}),
		)
	}
	bonnie.New(options...).Serve()
}

// Apply serving configuration after Cobra parses flags, not during registration.
// Register the NATS channel only once: channel options are additive.
func servingFlags(root *cobra.Command, apply func(string, natschannel.Config)) {
	servingFlagsE(root, func(name string, cfg natschannel.Config) error {
		apply(name, cfg)
		return nil
	})
}

func servingFlagsE(root *cobra.Command, apply func(string, natschannel.Config) error) {
	cfg := natsAuthConfig(natsConfig())
	name := envOr("JAWA_NAME", "jawa")
	concurrency := envOr("JAWA_CONCURRENCY", strconv.Itoa(agentconcurrency.Default))
	root.Flags().StringVar(&concurrency, "concurrency", concurrency, "maximum concurrent executions per agent, 1–1024 (JAWA_CONCURRENCY; dashboard overrides)")
	root.Flags().StringVar(&name, "name", name, "agent display name")
	root.Flags().StringVar(&cfg.AgentID, "nats-agent-id", cfg.AgentID, "unique, stable NATS agent ID (required)")
	root.Flags().StringVar(&cfg.RootSubject, "nats-root-subject", cfg.RootSubject, "NATS subject prefix (JAWA_NATS_ROOT_SUBJECT)")
	root.Flags().StringVar(&cfg.Consumer, "nats-consumer", cfg.Consumer, "shared task consumer (JAWA_NATS_CONSUMER)")
	root.Flags().BoolVar(&cfg.CreateStream, "nats-create-stream", cfg.CreateStream, "allow JetStream stream and presence bucket creation (JAWA_NATS_CREATE_STREAM)")
	for _, spec := range []struct {
		name, env string
		target    *string
	}{
		{"nats-url", "NATS_URL", &cfg.URL},
		{"nats-username", "NATS_USERNAME", &cfg.Username},
		{"nats-password", "NATS_PASSWORD", &cfg.Password},
		{"nats-token", "NATS_TOKEN", &cfg.Token},
		{"nats-nkey-seed", "NATS_NKEY_SEED", &cfg.NKeySeed},
	} {
		root.Flags().StringVar(spec.target, spec.name, *spec.target, "NATS connection setting ("+spec.env+"); prefer environment for secrets")
		root.Flags().Lookup(spec.name).DefValue = ""
	}
	previous := root.PreRunE
	root.PreRunE = func(cmd *cobra.Command, args []string) error {
		if previous != nil {
			if err := previous(cmd, args); err != nil {
				return err
			}
		}
		limit, err := agentconcurrency.Parse(concurrency)
		if err != nil {
			return err
		}
		cfg.Concurrency = limit
		return apply(name, cfg)
	}
}

func codingSandboxes() []sandbox.Provider {
	return codingSandboxesWith(envOr("JAWA_SANDBOX_ROOT", defaultSandboxRoot), envOr("JAWA_SANDBOX_IMAGE", defaultSandboxImage))
}

func codingSandboxesWith(root, image string) []sandbox.Provider {
	return []sandbox.Provider{
		sandbox.Local(sandbox.WithLocalRoot(root)),
		sandbox.Microsandbox(
			sandbox.WithMicrosandboxImage(image),
			sandbox.WithMicrosandboxMemory(4096),
			sandbox.WithMicrosandboxCPUs(2),
		),
	}
}

func sandboxCleanupPolicy() bonnie.SandboxCleanupPolicy {
	return bonnie.SandboxCleanupPolicy{
		CompletedAfter: 7 * 24 * time.Hour,
		FailedAfter:    14 * 24 * time.Hour,
		CancelledAfter: 3 * 24 * time.Hour,
		RetiredAfter:   3 * 24 * time.Hour,
	}
}

// Authentication is loaded by withNATS from NATS_* environment variables,
// not included in model prompts. Local commands inherit these credentials.
func natsConfig() natschannel.Config {
	return natschannel.Config{
		URL:           envOr("NATS_URL", "nats://127.0.0.1:4222"),
		RootSubject:   envOr("JAWA_NATS_ROOT_SUBJECT", "bonnie"),
		AgentID:       os.Getenv("JAWA_NATS_AGENT_ID"),
		Consumer:      os.Getenv("JAWA_NATS_CONSUMER"),
		CreateStream:  envOr("JAWA_NATS_CREATE_STREAM", "true") == "true",
		TargetedTasks: true,
	}
}

// Lightpanda uses local stdio transport; KIT manages the MCP subprocess.
func lightpandaMCPConfig() *kit.Config {
	return &kit.Config{
		MCPServers: map[string]kit.MCPServerConfig{
			"lightpanda": {
				Type:        "local",
				Command:     []string{"lightpanda", "mcp"},
				Environment: map[string]string{"LIGHTPANDA_DISABLE_TELEMETRY": "true"},
			},
		},
	}
}

// codingEnv returns explicit coding settings, including optional commit identity.
// Local also inherits the server environment,
// including NATS and model-provider credentials; this is not an allowlist.
func codingEnv() map[string]string {
	env := map[string]string{"GH_PROMPT_DISABLED": "1", "LIGHTPANDA_DISABLE_TELEMETRY": "true"}
	if token := os.Getenv("GITHUB_TOKEN"); token != "" {
		env["GITHUB_TOKEN"] = token
	}
	if token := forgejoToken(); token != "" {
		env["FORGEJO_TOKEN"] = token
	}
	if name := os.Getenv("JAWA_GIT_USER_NAME"); name != "" {
		env["GIT_AUTHOR_NAME"] = name
		env["GIT_COMMITTER_NAME"] = name
	}
	if email := os.Getenv("JAWA_GIT_USER_EMAIL"); email != "" {
		env["GIT_AUTHOR_EMAIL"] = email
		env["GIT_COMMITTER_EMAIL"] = email
	}
	return env
}

// forgejoToken returns the agent's Forgejo credential: JAWA_FORGEJO_TOKEN,
// falling back to FORGEJO_TOKEN. Coding commands receive it as FORGEJO_TOKEN.
func forgejoToken() string {
	return envOr("JAWA_FORGEJO_TOKEN", os.Getenv("FORGEJO_TOKEN"))
}

func envOr(key, fallback string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return fallback
}

func startupModel() string {
	return envOr("JAWA_MODEL", defaultModel)
}
