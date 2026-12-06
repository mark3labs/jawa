package claudeengine_test

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	natschannel "github.com/mark3labs/bonnie/channel/nats"
	bonnienats "github.com/mark3labs/bonnie/client/nats"
	"github.com/mark3labs/bonnie/runtime"
	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"jawa/internal/claudeengine"
	"jawa/internal/reportbridge"
	"jawa/internal/reportprotocol"
)

// The test binary doubles as the Claude Code executable. It speaks the same
// stream-json output and calls the report tools over real MCP, so the engine,
// the loopback server, the bridge and BONNIE's NATS channel are all real.
func TestMain(m *testing.M) {
	if script := os.Getenv("JAWA_FAKE_CLAUDE"); script != "" {
		os.Exit(fakeClaude(script))
	}
	os.Exit(m.Run())
}

type invocation struct {
	Args   []string `json:"args"`
	Prompt string   `json:"prompt"`
	Dir    string   `json:"dir"`
	NATS   string   `json:"nats"`
}

func (i invocation) flag(name string) string {
	for n, arg := range i.Args {
		if arg == name && n+1 < len(i.Args) {
			return i.Args[n+1]
		}
	}
	return ""
}

func emit(v any) {
	data, _ := json.Marshal(v)
	fmt.Println(string(data))
}

func message(role string, content ...map[string]any) map[string]any {
	return map[string]any{"type": role, "message": map[string]any{"role": role, "content": content}, "parent_tool_use_id": nil}
}

func callReport(inv invocation, tool, input string) (string, bool) {
	raw, err := os.ReadFile(inv.flag("--mcp-config"))
	if err != nil {
		return err.Error(), true
	}
	var config struct {
		MCPServers map[string]struct {
			URL     string            `json:"url"`
			Headers map[string]string `json:"headers"`
		} `json:"mcpServers"`
	}
	if err := json.Unmarshal(raw, &config); err != nil {
		return err.Error(), true
	}
	srv := config.MCPServers[claudeengine.ServerName]
	c, err := client.NewStreamableHttpClient(srv.URL, transport.WithHTTPHeaders(srv.Headers))
	if err != nil {
		return err.Error(), true
	}
	defer func() { _ = c.Close() }()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := c.Start(ctx); err != nil {
		return err.Error(), true
	}
	if _, err := c.Initialize(ctx, mcp.InitializeRequest{}); err != nil {
		return err.Error(), true
	}
	var args map[string]any
	_ = json.Unmarshal([]byte(input), &args)
	req := mcp.CallToolRequest{}
	req.Params.Name, req.Params.Arguments = tool, args
	res, err := c.CallTool(ctx, req)
	if err != nil {
		return err.Error(), true
	}
	text := ""
	for _, part := range res.Content {
		if t, ok := part.(mcp.TextContent); ok {
			text += t.Text
		}
	}
	return text, res.IsError
}

// report plays one report tool call the way Claude Code prints it.
func report(inv invocation, tool, input string) {
	id := "toolu_report_" + tool
	emit(message("assistant", map[string]any{"type": "tool_use", "id": id, "name": "mcp__jawa__" + tool, "input": json.RawMessage(input)}))
	text, failed := callReport(inv, tool, input)
	emit(message("user", map[string]any{"type": "tool_result", "tool_use_id": id, "content": text, "is_error": failed}))
}

func fakeClaude(script string) int {
	prompt, _ := io.ReadAll(os.Stdin)
	dir, _ := os.Getwd()
	inv := invocation{Args: os.Args[1:], Prompt: string(prompt), Dir: dir, NATS: os.Getenv("NATS_TOKEN")}
	if log := os.Getenv("JAWA_FAKE_LOG"); log != "" {
		f, err := os.OpenFile(log, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		if err == nil {
			data, _ := json.Marshal(inv)
			_, _ = f.Write(append(data, '\n'))
			_ = f.Close()
		}
	}
	resumed := inv.flag("--resume") != ""
	done := func(text string) int {
		emit(message("assistant", map[string]any{"type": "text", "text": text}))
		emit(map[string]any{"type": "result", "subtype": "success", "is_error": false, "result": text, "usage": map[string]any{"input_tokens": 10, "output_tokens": 5}})
		return 0
	}
	emit(map[string]any{"type": "system", "subtype": "init"})
	kind, rest, _ := strings.Cut(script, ":")
	switch kind {
	case "report":
		tool, input, _ := strings.Cut(rest, ":")
		if resumed {
			return done("continued after the answer")
		}
		emit(message("assistant", map[string]any{"type": "text", "text": "Looking."}, map[string]any{"type": "tool_use", "id": "toolu_ls", "name": "Bash", "input": map[string]any{"command": "ls"}}))
		emit(message("user", map[string]any{"type": "tool_result", "tool_use_id": "toolu_ls", "content": []map[string]any{{"type": "text", "text": "README.md"}}}))
		report(inv, tool, input)
		return done("reported")
	case "late":
		if !resumed {
			return done("All finished, the PR is open.")
		}
		report(inv, "completeTask", `{"pr_number":9}`)
		return done("reported")
	case "hang":
		report(inv, "completeTask", `{"pr_number":3}`)
		time.Sleep(time.Hour)
	case "sleep":
		time.Sleep(time.Hour)
	case "steer":
		// The first process runs until the test releases it.
		if !resumed {
			for {
				if _, err := os.Stat(rest); err == nil {
					break
				}
				time.Sleep(20 * time.Millisecond)
			}
			return done("first pass")
		}
		report(inv, "completeTask", `{"pr_number":8}`)
		return done("reported")
	case "fail":
		emit(map[string]any{"type": "result", "subtype": "error_during_execution", "is_error": true})
		return 1
	case "apierror":
		// What Claude Code prints when the provider refuses the request.
		emit(message("assistant", map[string]any{"type": "text", "text": "API Error: provider-body"}))
		emit(map[string]any{"type": "result", "subtype": "success", "is_error": true, "result": "API Error: provider-body", "api_error_status": 403})
		return 0
	case "lost":
		if resumed {
			fmt.Fprintln(os.Stderr, "No conversation found with session ID: "+inv.flag("--resume"))
			return 1
		}
		report(inv, "completeTask", `{"pr_number":5}`)
		return done("reported")
	}
	return 0
}

var harnessTimeout = 30 * time.Second

type harness struct {
	t       *testing.T
	ctx     context.Context
	nc      *nats.Conn
	client  *bonnienats.Client
	runner  *runtime.Runner
	journal runtime.Journal
	engine  *claudeengine.Engine
	reports chan reportprotocol.Request
	results chan bonnienats.Outcome
	log     string
	root    string
}

func start(t *testing.T, script string, tune func(*claudeengine.Config)) *harness {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), harnessTimeout)
	t.Cleanup(cancel)
	s, err := server.NewServer(&server.Options{Port: -1, JetStream: true, StoreDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	go s.Start()
	if !s.ReadyForConnections(5 * time.Second) {
		t.Fatal("NATS not ready")
	}
	t.Cleanup(s.Shutdown)
	nc, err := nats.Connect(s.ClientURL())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(nc.Close)
	h := &harness{t: t, ctx: ctx, nc: nc, reports: make(chan reportprotocol.Request, 8), results: make(chan bonnienats.Outcome, 8), log: filepath.Join(t.TempDir(), "calls.jsonl"), root: t.TempDir()}
	// The orchestrator's side of the typed report protocol.
	if _, err := nc.Subscribe(reportprotocol.Subject("test"), func(m *nats.Msg) {
		var r reportprotocol.Request
		if err := json.Unmarshal(m.Data, &r); err != nil || r.Validate() != nil {
			t.Errorf("invalid report: %v", err)
			return
		}
		h.reports <- r
		data, _ := json.Marshal(reportprotocol.Ack{Version: 1, ReportID: r.ReportID, Accepted: true, AwaitGuidance: r.Kind == reportprotocol.ReportBlocker})
		_ = m.Respond(data)
	}); err != nil {
		t.Fatal(err)
	}

	var bridge reportbridge.Bridge
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cfg := claudeengine.Config{
		Binary: self, WorkRoot: h.root, Reports: &bridge,
		Env:          append(os.Environ(), "JAWA_FAKE_CLAUDE="+script, "JAWA_FAKE_LOG="+h.log),
		Instructions: "You are a coding agent.", ReportPrompt: "Send a typed report.", MaxContinuations: 2,
	}
	if tune != nil {
		tune(&cfg)
	}
	h.engine = claudeengine.New()
	h.engine.Configure(cfg)
	t.Cleanup(func() { _ = h.engine.Close() })
	h.journal = runtime.NewMemoryJournal()
	h.runner = runtime.NewRunner(h.journal, h.engine.Factory)
	channel, err := bridge.New(h.runner, natschannel.Config{Conn: nc, RootSubject: "test", AgentID: "claude-agent", CreateStream: true, TargetedTasks: true})
	if err != nil {
		t.Fatal(err)
	}
	lifecycle := channel.(interface {
		Start(context.Context) error
		Shutdown(context.Context) error
	})
	if err := lifecycle.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		stop, done := context.WithTimeout(context.Background(), 10*time.Second)
		defer done()
		_ = lifecycle.Shutdown(stop)
	})
	h.client, err = bonnienats.New(nc, bonnienats.Config{RootSubject: "test", CreateStream: true, TargetedTasks: true})
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		_ = h.client.Consume(ctx, func(_ context.Context, o bonnienats.Outcome) error {
			h.results <- o
			return nil
		})
	}()
	return h
}

func (h *harness) submit(text string, context ...string) {
	h.t.Helper()
	if _, err := h.client.Submit(h.ctx, bonnienats.Task{Version: 1, TaskID: "card-task", Text: text, Context: context}); err != nil {
		h.t.Fatal(err)
	}
}

func (h *harness) report() reportprotocol.Request {
	h.t.Helper()
	select {
	case r := <-h.reports:
		return r
	case o := <-h.results:
		h.t.Fatalf("the turn ended before a typed report: %+v", o)
	case <-h.ctx.Done():
		h.t.Fatal("no typed report arrived")
	}
	return reportprotocol.Request{}
}

func (h *harness) result() bonnienats.Outcome {
	h.t.Helper()
	select {
	case o := <-h.results:
		return o
	case <-h.ctx.Done():
		h.t.Fatal("no result arrived")
	}
	return bonnienats.Outcome{}
}

func (h *harness) calls() []invocation {
	h.t.Helper()
	f, err := os.Open(h.log)
	if err != nil {
		h.t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	var calls []invocation
	scanner := bufio.NewScanner(f)
	scanner.Buffer(nil, 1<<20)
	for scanner.Scan() {
		var inv invocation
		if err := json.Unmarshal(scanner.Bytes(), &inv); err != nil {
			h.t.Fatal(err)
		}
		calls = append(calls, inv)
	}
	return calls
}

func TestTypedReportsReachTheOrchestratorWithTrustedIdentity(t *testing.T) {
	for _, tc := range []struct {
		tool, input string
		kind        reportprotocol.Kind
		state       runtime.RunState
	}{
		{"clarify", `{"questions":["Which region?"]}`, reportprotocol.Clarify, runtime.RunWaiting},
		{"proposeSpec", `{"spec":"Inspect and implement","repo_commit":"` + strings.Repeat("a", 40) + `"}`, reportprotocol.ProposeSpec, runtime.RunWaiting},
		{"completeTask", `{"pr_number":23}`, reportprotocol.CompleteTask, runtime.RunCompleted},
		{"reportBlocker", `{"reason":"missing access"}`, reportprotocol.ReportBlocker, runtime.RunWaiting},
	} {
		t.Run(tc.tool, func(t *testing.T) {
			h := start(t, "report:"+tc.tool+":"+tc.input, nil)
			h.submit("Do the assigned task.", "Project: demo")
			report := h.report()
			if report.TaskID != "card-task" || report.AgentID != "claude-agent" || report.RunID == "" || report.AttemptID == "" || report.TurnID == "" || !strings.HasPrefix(report.ToolCallID, "claude-") || report.Kind != tc.kind {
				t.Fatalf("untrusted report: %+v", report)
			}
			out := h.result()
			if out.Error != "" || out.State != tc.state || out.RunID != report.RunID || out.AttemptID != report.AttemptID {
				t.Fatalf("outcome: %+v", out)
			}
			calls := h.calls()
			if len(calls) != 1 {
				t.Fatalf("an accepted report did not end the turn: %d invocations", len(calls))
			}
			call := calls[0]
			if !strings.Contains(call.Prompt, "Do the assigned task.") || !strings.Contains(call.Prompt, "Project: demo") {
				t.Fatalf("prompt lost the task or its context: %q", call.Prompt)
			}
			if call.flag("--session-id") == "" || call.flag("--resume") != "" || !strings.Contains(call.flag("--append-system-prompt"), "mcp__jawa__completeTask") {
				t.Fatalf("arguments: %v", call.Args)
			}
			if filepath.Dir(call.Dir) != h.root {
				t.Fatalf("ran in %s", call.Dir)
			}
			for _, secret := range []string{report.AttemptID, report.TurnID} {
				if strings.Contains(call.Prompt, secret) || strings.Contains(strings.Join(call.Args, " "), secret) {
					t.Fatal("identity reached the subprocess")
				}
			}
			if tc.state != runtime.RunWaiting {
				return
			}
			if out.Suspend == nil || out.Suspend.ToolCallID != report.ToolCallID {
				t.Fatalf("suspension: %+v", out.Suspend)
			}
			// The operator's answer resumes the same Claude Code session.
			if _, err := h.client.Answer(h.ctx, out, []runtime.InputResponse{{Text: "eu-west"}}); err != nil {
				t.Fatal(err)
			}
			if next := h.result(); next.State != runtime.RunCompleted || next.Response != "continued after the answer" {
				t.Fatalf("resumed outcome: %+v", next)
			}
			calls = h.calls()
			if len(calls) < 2 || calls[1].flag("--resume") != call.flag("--session-id") || !strings.Contains(calls[1].Prompt, "eu-west") || calls[1].Dir != call.Dir {
				t.Fatalf("answer did not resume the session: %+v", calls)
			}
			// An approved proposal ends naturally. An answered question or
			// blocker still owes a report, so the model is asked for one.
			if want := map[reportprotocol.Kind]int{reportprotocol.ProposeSpec: 2}[tc.kind]; want != 0 && len(calls) != want {
				t.Fatalf("%d invocations after approval", len(calls))
			}
			if tc.kind != reportprotocol.ProposeSpec && (len(calls) != 4 || calls[3].Prompt != "Send a typed report.") {
				t.Fatalf("%d invocations after an answer without a report", len(calls))
			}
		})
	}
}

func TestStepsAreJournalledForTheTrace(t *testing.T) {
	h := start(t, `report:completeTask:{"pr_number":23}`, nil)
	h.submit("Do the assigned task.")
	out := h.result()
	records, err := h.journal.Replay(h.ctx, out.RunID)
	if err != nil {
		t.Fatal(err)
	}
	var roles []string
	payloads := ""
	for _, rec := range records {
		if rec.Kind == runtime.RecordMessage {
			roles = append(roles, rec.Role)
			payloads += string(rec.Payload)
		}
	}
	if got := strings.Join(roles, ","); got != "user,assistant,tool,assistant,tool,assistant" {
		t.Fatalf("roles: %s", got)
	}
	for _, want := range []string{"Do the assigned task.", "toolu_ls", "README.md", "mcp__jawa__completeTask", "Typed report committed."} {
		if !strings.Contains(payloads, want) {
			t.Fatalf("journal lacks %q", want)
		}
	}
	// A restored session must accept what the engine wrote.
	if _, err := runtime.Restore(h.ctx, out.RunID, h.journal); err != nil {
		t.Fatal(err)
	}
}

func TestEndingWithoutAReportPromptsForOne(t *testing.T) {
	h := start(t, "late", nil)
	h.submit("Do the assigned task.")
	if report := h.report(); report.Kind != reportprotocol.CompleteTask || report.Payload.PRNumber != 9 {
		t.Fatalf("report: %+v", report)
	}
	if out := h.result(); out.State != runtime.RunCompleted || out.Error != "" {
		t.Fatalf("outcome: %+v", out)
	}
	calls := h.calls()
	if len(calls) != 2 || calls[1].Prompt != "Send a typed report." || calls[1].flag("--resume") != calls[0].flag("--session-id") {
		t.Fatalf("invocations: %+v", calls)
	}
}

func TestProcessThatKeepsRunningAfterAReportIsStopped(t *testing.T) {
	h := start(t, "hang", func(c *claudeengine.Config) { c.HaltGrace = 200 * time.Millisecond })
	h.submit("Do the assigned task.")
	h.report()
	if out := h.result(); out.State != runtime.RunCompleted || out.Error != "" {
		t.Fatalf("outcome: %+v", out)
	}
}

func TestCancelStopsTheProcess(t *testing.T) {
	h := start(t, "sleep", nil)
	events, err := h.nc.SubscribeSync("test.events")
	if err != nil {
		t.Fatal(err)
	}
	h.submit("Do the assigned task.")
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(h.log); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("Claude Code never started")
		}
		time.Sleep(20 * time.Millisecond)
	}
	msg, err := events.NextMsgWithContext(h.ctx)
	if err != nil {
		t.Fatal(err)
	}
	var status bonnienats.StatusEvent
	if err := json.Unmarshal(msg.Data, &status); err != nil || status.RunID == "" {
		t.Fatalf("status event: %s %v", msg.Data, err)
	}
	if err := h.runner.Cancel(status.RunID); err != nil {
		t.Fatal(err)
	}
	if out := h.result(); out.State != runtime.RunCancelled {
		t.Fatalf("outcome: %+v", out)
	}
}

func TestInputForARunningTurnIsDeliveredToTheSameSession(t *testing.T) {
	gate := filepath.Join(t.TempDir(), "release")
	h := start(t, "steer:"+gate, nil)
	events, err := h.nc.SubscribeSync("test.events")
	if err != nil {
		t.Fatal(err)
	}
	h.submit("Do the assigned task.")
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(h.log); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("Claude Code never started")
		}
		time.Sleep(20 * time.Millisecond)
	}
	msg, err := events.NextMsgWithContext(h.ctx)
	if err != nil {
		t.Fatal(err)
	}
	var status bonnienats.StatusEvent
	if err := json.Unmarshal(msg.Data, &status); err != nil {
		t.Fatal(err)
	}
	if err := h.runner.Steer(status.RunID, "Use the staging branch."); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(gate, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	h.report()
	if out := h.result(); out.State != runtime.RunCompleted {
		t.Fatalf("outcome: %+v", out)
	}
	calls := h.calls()
	if len(calls) != 2 || calls[1].Prompt != "Use the staging branch." || calls[1].flag("--resume") != calls[0].flag("--session-id") {
		t.Fatalf("invocations: %+v", calls)
	}
}

func TestFailedTurnFailsTheRun(t *testing.T) {
	h := start(t, "fail", nil)
	h.submit("Do the assigned task.")
	out := h.result()
	if out.State != runtime.RunFailed || !strings.Contains(out.Error, "error_during_execution") {
		t.Fatalf("outcome: %+v", out)
	}
}

func TestProviderRefusalFailsTheRunWithoutItsBody(t *testing.T) {
	h := start(t, "apierror", nil)
	h.submit("Do the assigned task.")
	out := h.result()
	if out.State != runtime.RunFailed || !strings.Contains(out.Error, "status 403") || strings.Contains(out.Error, "provider-body") {
		t.Fatalf("outcome: %+v", out)
	}
}

func TestSessionClaudeCodeNeverSavedStartsFresh(t *testing.T) {
	h := start(t, "lost", nil)
	// A previous process journalled a session and died before Claude Code
	// saved it.
	run, err := h.runner.Start(h.ctx, "lost-run", runtime.Input{Text: "warm-up"})
	if run == nil || err != nil {
		t.Fatalf("warm-up: %+v %v", run, err)
	}
	next, err := h.runner.Start(h.ctx, run.ID, runtime.Input{Text: "again"})
	if err != nil || next.State != runtime.RunCompleted {
		t.Fatalf("second turn: %+v %v", next, err)
	}
	calls := h.calls()
	if len(calls) != 3 || calls[1].flag("--resume") != calls[0].flag("--session-id") || calls[2].flag("--session-id") == "" || calls[2].flag("--session-id") == calls[0].flag("--session-id") {
		t.Fatalf("invocations: %+v", calls)
	}
}

func TestSubprocessEnvironmentIsTheConfiguredOne(t *testing.T) {
	t.Setenv("NATS_TOKEN", "broker-secret")
	h := start(t, `report:completeTask:{"pr_number":1}`, func(c *claudeengine.Config) {
		kept := c.Env[:0:0]
		for _, kv := range c.Env {
			if !strings.HasPrefix(kv, "NATS_") {
				kept = append(kept, kv)
			}
		}
		c.Env = kept
	})
	h.submit("Do the assigned task.")
	h.result()
	if calls := h.calls(); len(calls) != 1 || calls[0].NATS != "" {
		t.Fatalf("broker credentials reached the subprocess: %+v", calls)
	}
}

// The real Claude Code CLI against the same harness. It spends model usage,
// so it runs only on request: JAWA_CLAUDE_E2E=1 go test ./internal/claudeengine -run RealClaudeCode
func TestRealClaudeCodeReportsAndResumes(t *testing.T) {
	if os.Getenv("JAWA_CLAUDE_E2E") != "1" {
		t.Skip("set JAWA_CLAUDE_E2E=1 to run against the installed Claude Code")
	}
	harnessTimeout = 5 * time.Minute
	h := start(t, "", func(c *claudeengine.Config) {
		c.Binary, c.Env = "claude", nil
		c.Model = os.Getenv("JAWA_CLAUDE_E2E_MODEL")
		c.Instructions = "You are being exercised by an integration test. Follow the task literally and do nothing else."
	})
	ctx := h.ctx
	h.submit("Ask the operator one clarification question, exactly \"Which pull request number?\", using the clarify tool. When the answer arrives, write it to a file named answer.txt in the current directory, then call the completeTask tool with that number as pr_number.")
	if report := h.report(); report.Kind != reportprotocol.Clarify || len(report.Payload.Questions) != 1 {
		t.Fatalf("first report: %+v", report)
	}
	waiting := h.result()
	if waiting.State != runtime.RunWaiting || waiting.Error != "" {
		t.Fatalf("outcome: %+v", waiting)
	}
	if _, err := h.client.Answer(ctx, waiting, []runtime.InputResponse{{Text: "41"}}); err != nil {
		t.Fatal(err)
	}
	if report := h.report(); report.Kind != reportprotocol.CompleteTask || report.Payload.PRNumber != 41 || report.RunID != waiting.RunID {
		t.Fatalf("second report: %+v", report)
	}
	if done := h.result(); done.State != runtime.RunCompleted || done.Error != "" {
		t.Fatalf("outcome: %+v", done)
	}
	entries, err := os.ReadDir(h.root)
	if err != nil || len(entries) != 1 {
		t.Fatalf("run directories: %v %v", entries, err)
	}
	answer, err := os.ReadFile(filepath.Join(h.root, entries[0].Name(), "answer.txt"))
	if err != nil || strings.TrimSpace(string(answer)) != "41" {
		t.Fatalf("answer.txt: %q %v", answer, err)
	}
	records, err := h.journal.Replay(ctx, waiting.RunID)
	if err != nil {
		t.Fatal(err)
	}
	tools := 0
	for _, rec := range records {
		if rec.Kind == runtime.RecordMessage && rec.Role == "tool" {
			tools++
		}
	}
	if tools < 3 {
		t.Fatalf("trace has %d tool results", tools)
	}
}
