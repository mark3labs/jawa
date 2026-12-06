package main

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	client "github.com/mark3labs/bonnie/client/nats"
	"github.com/mark3labs/bonnie/presence"
	presencenats "github.com/mark3labs/bonnie/presence/nats"
	"github.com/mark3labs/bonnie/runtime"
	server "github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
)

func TestSelectedEngine(t *testing.T) {
	for _, tc := range []struct {
		name, env string
		args      []string
		want      string
		invalid   bool
	}{
		{name: "default", want: engineKit},
		{name: "environment", env: engineClaude, want: engineClaude},
		{name: "flag", args: []string{"serve", "--engine", engineClaude}, want: engineClaude},
		{name: "flag with equals overrides environment", env: engineClaude, args: []string{"--engine=kit"}, want: engineKit},
		{name: "after terminator", args: []string{"--", "--engine", engineClaude}, want: engineKit},
		{name: "unknown flag", args: []string{"--engine=other"}, invalid: true},
		{name: "unknown environment", env: "other", invalid: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("JAWA_ENGINE", tc.env)
			got, err := selectedEngine(tc.args)
			if (err != nil) != tc.invalid || got != tc.want {
				t.Fatalf("got %q, %v", got, err)
			}
		})
	}
}

func TestClaudeCodeEnvDropsBrokerAndUnsetCodingCredentials(t *testing.T) {
	env := claudeCodeEnv(
		[]string{"PATH=/bin", "NATS_PASSWORD=broker", "NATS_URL=nats://user:pw@host", "GITHUB_TOKEN=inherited", "FORGEJO_TOKEN=inherited", "JAWA_FORGEJO_TOKEN=inherited", "ANTHROPIC_API_KEY=model"},
		map[string]string{"GITHUB_TOKEN": "selected", "GH_PROMPT_DISABLED": "1"},
	)
	slices.Sort(env)
	if got := strings.Join(env, " "); got != "ANTHROPIC_API_KEY=model GH_PROMPT_DISABLED=1 GITHUB_TOKEN=selected PATH=/bin" {
		t.Fatalf("environment: %s", got)
	}
}

func TestClaudeCodeConfigRequiresTheExecutable(t *testing.T) {
	if _, err := claudeCodeConfig(filepath.Join(t.TempDir(), "missing"), "", t.TempDir(), nil); err == nil || !strings.Contains(err.Error(), "JAWA_CLAUDE_BIN") {
		t.Fatalf("error: %v", err)
	}
}

// TestCLISmokeClaudeCode runs the actual executable with --engine claude-code
// and a stand-in Claude Code. It proves the binary serves with a host-owned
// agent factory, advertises the engine, runs a task in the selected workspace
// and asks for the missing typed report. Typed reports themselves are covered
// in internal/claudeengine.
func TestCLISmokeClaudeCode(t *testing.T) {
	if os.Getenv("JAWA_CLI_SMOKE") != "1" {
		t.Skip("set JAWA_CLI_SMOKE=1")
	}
	dir := t.TempDir()
	binary := filepath.Join(dir, "jawa")
	if output, err := exec.CommandContext(t.Context(), "go", "build", "-o", binary, ".").CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, output)
	}
	calls := filepath.Join(dir, "calls")
	fake := filepath.Join(dir, "claude")
	script := "#!/bin/sh\ncat >/dev/null\n{ echo \"dir=$PWD\"; echo \"nats=${NATS_PASSWORD:-unset}\"; echo \"args=$*\"; } >> " + calls + "\n" +
		`echo '{"type":"system","subtype":"init"}'` + "\n" +
		`echo '{"type":"assistant","message":{"content":[{"type":"text","text":"smoke done"}]},"parent_tool_use_id":null}'` + "\n" +
		`echo '{"type":"result","subtype":"success","is_error":false,"result":"smoke done"}'` + "\n"
	if err := os.WriteFile(fake, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	broker, err := server.NewServer(&server.Options{Host: "127.0.0.1", Port: -1, JetStream: true, StoreDir: filepath.Join(dir, "broker"), Username: "smoke", Password: "smoke-password"})
	if err != nil {
		t.Fatal(err)
	}
	go broker.Start()
	if !broker.ReadyForConnections(5 * time.Second) {
		t.Fatal("broker not ready")
	}
	defer broker.Shutdown()
	nc, err := nats.Connect(broker.ClientURL(), nats.UserInfo("smoke", "smoke-password"))
	if err != nil {
		t.Fatal(err)
	}
	defer nc.Close()
	events := make(chan client.StatusEvent, 64)
	if _, err := nc.Subscribe("cc_smoke.events", func(m *nats.Msg) {
		var event client.StatusEvent
		if json.Unmarshal(m.Data, &event) == nil {
			events <- event
		}
	}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, binary, "serve", "--engine", engineClaude, "--claude-bin="+fake, "--claude-model=smoke-model", "--addr=127.0.0.1:0",
		"--nats-url="+broker.ClientURL(), "--nats-username=smoke", "--nats-password=smoke-password", "--nats-agent-id=cc-agent", "--nats-root-subject=cc_smoke",
		"--nats-presence-bucket=cc_agents", "--sandbox-root="+filepath.Join(dir, "work"), "--nats-api=false")
	cmd.Dir = dir
	for _, item := range os.Environ() {
		if key, _, _ := strings.Cut(item, "="); key == "PATH" || key == "HOME" {
			cmd.Env = append(cmd.Env, item)
		}
	}
	// The broker password also arrives by environment, as in production.
	cmd.Env = append(cmd.Env, "NATS_PASSWORD=smoke-password")
	logFile, err := os.Create(filepath.Join(dir, "agent.log"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = logFile.Close() }()
	cmd.Stdout, cmd.Stderr = logFile, logFile
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	defer func() {
		_ = cmd.Process.Signal(os.Interrupt)
		select {
		case err := <-done:
			if err != nil {
				t.Logf("agent shutdown: %v", err)
			}
		case <-time.After(10 * time.Second):
			_ = cmd.Process.Kill()
			if err := <-done; err != nil {
				t.Logf("agent killed: %v", err)
			}
		}
		output, _ := os.ReadFile(logFile.Name())
		t.Logf("agent log:\n%s", output)
	}()
	js, err := nc.JetStream()
	if err != nil {
		t.Fatal(err)
	}
	for {
		store, bucketErr := presencenats.New(ctx, nc, presencenats.Config{Bucket: "cc_agents", TTL: 30 * time.Second})
		var records []presence.Record
		if bucketErr == nil {
			records, bucketErr = store.Discover(ctx, presence.Filter{})
		}
		_, streamErr := js.StreamNameBySubject("cc_smoke.tasks.agent.cc-agent")
		if bucketErr == nil && streamErr == nil && len(records) == 1 {
			if labels := records[0].Labels; labels["jawa.provider"] != engineClaude || labels["jawa.model"] != "smoke-model" {
				t.Fatalf("labels: %v", labels)
			}
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("startup timeout")
		case err := <-done:
			done <- err
			t.Fatalf("agent exited: %v", err)
		case <-time.After(100 * time.Millisecond):
		}
	}
	if _, err := js.Publish("cc_smoke.tasks.agent.cc-agent", []byte(`{"version":1,"task_id":"cc-smoke-task","text":"Reply with a brief smoke confirmation."}`)); err != nil {
		t.Fatal(err)
	}
	for {
		select {
		case event := <-events:
			if event.State == runtime.RunFailed {
				t.Fatalf("run failed: %+v", event)
			}
			if event.TaskID != "cc-smoke-task" || event.State != runtime.RunCompleted {
				continue
			}
			raw, err := os.ReadFile(calls)
			if err != nil {
				t.Fatal(err)
			}
			log := string(raw)
			// One task turn, then one prompt per allowed continuation.
			if got := strings.Count(log, "args="); got != 1+maxCompletionContinuations {
				t.Fatalf("%d invocations:\n%s", got, log)
			}
			for _, want := range []string{"dir=" + filepath.Join(dir, "work"), "nats=unset", "--model smoke-model", "--session-id ", "--resume ", "You are a coding agent.", "mcp__jawa__completeTask"} {
				if !strings.Contains(log, want) {
					t.Fatalf("invocation lacks %q:\n%s", want, log)
				}
			}
			return
		case <-ctx.Done():
			t.Fatal("task completion timeout")
		}
	}
}
