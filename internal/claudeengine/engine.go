// Package claudeengine runs Claude Code as the agent behind BONNIE's runtime.
//
// BONNIE keeps everything that makes a Jawa agent an agent to the
// orchestrator: the NATS channel, the journal, status, cancellation, answers
// and presence. This package only replaces the model loop. One turn is one
// headless `claude -p` process in the run's directory; later turns resume the
// same Claude Code session. Typed reports reach the orchestrator through a
// loopback MCP server bound to the report bridge, so identity never passes
// through the model.
//
// # It is not sandboxed
//
// Claude Code runs its own tools in this process's user account with
// permission checks bypassed. The run directory is where it starts, not a
// boundary. The host must be the isolation: run it in a container or on a
// machine whose files and credentials the tasks may reach.
package claudeengine

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/mark3labs/bonnie/runtime"
	kit "github.com/mark3labs/kit/pkg/kit"
	"jawa/internal/reportprotocol"
)

// sessionExt journals the Claude Code session a run owns, so a turn in a
// fresh process resumes the same conversation.
const sessionExt = "jawa_claude_session_v1"

const followupNotice = "Conversational follow-up only: previous task authority is revoked. Do not implement, approve, report workflow outcomes, or change external systems. Answer the latest operator message."

const toolNote = "\n\n## Typed report tools\n\nThe typed report tools are MCP tools here: `clarify`, `proposeSpec`, `completeTask` and `reportBlocker` are named `mcp__" + ServerName + "__clarify`, `mcp__" + ServerName + "__proposeSpec`, `mcp__" + ServerName + "__completeTask` and `mcp__" + ServerName + "__reportBlocker`. An accepted report ends your turn: stop immediately afterwards."

// Reporter is the report bridge as an engine sees it.
type Reporter interface {
	BeginTurn(ctx context.Context, runID string) (followup bool, err error)
	Report(ctx context.Context, runID, callID string, kind reportprotocol.Kind, p reportprotocol.Payload) (kit.ToolOutput, error)
	MissingReport(ctx context.Context, runID string) (bool, error)
}

// Config is host configuration, never model input.
type Config struct {
	// Binary is the Claude Code executable. Empty means "claude" on PATH.
	Binary string
	// Model is passed as --model. Empty keeps Claude Code's own default.
	Model string
	// WorkRoot holds one directory per run.
	WorkRoot string
	// Env is the subprocess environment. Nil inherits this process's.
	Env []string
	// Instructions are appended to Claude Code's system prompt.
	Instructions string
	// Reports binds typed reports. Nil leaves the tools failing closed.
	Reports Reporter
	// ReportPrompt is sent when a task turn ends without a typed report, at
	// most MaxContinuations times. Empty disables the check.
	ReportPrompt     string
	MaxContinuations int
	// HaltGrace is how long the process may take to exit after a committed
	// report before it is stopped. Zero means 30 seconds.
	HaltGrace time.Duration
	// MCPServers are additional Claude Code mcpServers entries.
	MCPServers map[string]any
}

// Engine owns the loopback report server and builds one agent per turn.
type Engine struct {
	mu    sync.Mutex
	cfg   Config
	ln    net.Listener
	http  *http.Server
	turns map[string]*turn
}

func New() *Engine { return &Engine{turns: map[string]*turn{}} }

// Configure replaces the configuration used by later turns.
func (e *Engine) Configure(c Config) {
	e.mu.Lock()
	e.cfg = c
	e.mu.Unlock()
}

// Factory is the runtime.AgentFactory.
func (e *Engine) Factory(ctx context.Context, s *runtime.Session) (runtime.Agent, error) {
	e.mu.Lock()
	cfg := e.cfg
	e.mu.Unlock()
	if cfg.WorkRoot == "" {
		return nil, errors.New("claudeengine: no work root configured")
	}
	if cfg.Binary == "" {
		cfg.Binary = "claude"
	}
	if cfg.HaltGrace <= 0 {
		cfg.HaltGrace = 30 * time.Second
	}
	a := &agent{engine: e, cfg: cfg, session: s}
	if cfg.Reports != nil {
		followup, err := cfg.Reports.BeginTurn(ctx, s.RunID())
		if err != nil {
			return nil, err
		}
		a.followup = followup
	}
	return a, nil
}

type agent struct {
	engine   *Engine
	cfg      Config
	session  *runtime.Session
	followup bool

	steerMu sync.Mutex
	steers  []string
}

var (
	_ runtime.Agent             = (*agent)(nil)
	_ runtime.ContinuationAgent = (*agent)(nil)
)

// InjectSteer queues operator input for the running turn. A headless process
// has no input channel once started, so the input is delivered to the same
// session as soon as the process finishes, before the turn returns. A turn
// that a committed report already ended does not receive it.
func (a *agent) InjectSteer(message string) {
	a.steerMu.Lock()
	a.steers = append(a.steers, message)
	a.steerMu.Unlock()
}

func (a *agent) takeSteers() string {
	a.steerMu.Lock()
	defer a.steerMu.Unlock()
	text := strings.Join(a.steers, "\n\n")
	a.steers = nil
	return text
}

func (a *agent) Close() error { return nil }

func (a *agent) PromptResult(ctx context.Context, message string) (*kit.TurnResult, error) {
	if _, err := a.session.AppendMessage(kit.NewLLMUserMessage(message)); err != nil {
		return nil, err
	}
	return a.run(ctx, message)
}

// ContinueResult continues a turn whose input is already in the journal.
// Claude Code may or may not have received that input before the
// interruption, so it is sent again, marked as a continuation.
func (a *agent) ContinueResult(ctx context.Context) (*kit.TurnResult, error) {
	last := ""
	for _, msg := range a.session.GetMessages() {
		if msg.Role != "user" {
			continue
		}
		var text strings.Builder
		for _, part := range msg.Content {
			if p, ok := part.(kit.LLMTextPart); ok {
				text.WriteString(p.Text)
			}
		}
		last = text.String()
	}
	if last == "" {
		return nil, fmt.Errorf("%w: no saved input", runtime.ErrContinuationUnsupported)
	}
	return a.run(ctx, "You were interrupted. Continue from where you stopped. The input you were working on was:\n\n"+last)
}

var safeRunID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

func runDir(root, runID string) string {
	if safeRunID.MatchString(runID) {
		return filepath.Join(root, runID)
	}
	sum := sha256.Sum256([]byte(runID))
	return filepath.Join(root, "run-"+hex.EncodeToString(sum[:16]))
}

func newSessionID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6], b[8] = b[6]&0x0f|0x40, b[8]&0x3f|0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// claudeSession returns the run's Claude Code session, creating and
// journalling an ID before first use so a crash cannot orphan the session.
func (a *agent) claudeSession(fresh bool) (id string, resume bool, err error) {
	if entries := a.session.GetExtensionData(sessionExt); len(entries) > 0 && !fresh {
		return entries[len(entries)-1].Data, true, nil
	}
	id = newSessionID()
	if _, err := a.session.AppendExtensionData(sessionExt, id); err != nil {
		return "", false, err
	}
	return id, false, nil
}

func (a *agent) run(ctx context.Context, prompt string) (*kit.TurnResult, error) {
	runID := a.session.RunID()
	dir := runDir(a.cfg.WorkRoot, runID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, errors.New("claudeengine: could not create the run directory")
	}
	dir, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	addr, err := a.engine.listen()
	if err != nil {
		return nil, err
	}
	t := a.engine.open(ctx, runID, a.cfg.Reports)
	defer a.engine.release(t)

	var lines []string
	if a.followup {
		lines = append(lines, followupNotice)
	}
	for _, line := range a.session.TurnContext() {
		if line != "" {
			lines = append(lines, line)
		}
	}
	text := prompt
	if len(lines) > 0 {
		text = "Context for this turn:\n" + strings.Join(lines, "\n") + "\n\n" + prompt
	}

	sid, resume, err := a.claudeSession(false)
	if err != nil {
		return nil, err
	}
	total := &kit.LLMUsage{}
	var out *output
	for continuations := 0; ; continuations++ {
		out, err = a.invoke(ctx, t, dir, addr, text, sid, resume)
		if err != nil && resume && out != nil && out.unknownSession {
			// The session ID was journalled but Claude Code never saved it.
			if sid, resume, err = a.claudeSession(true); err != nil {
				return nil, err
			}
			out, err = a.invoke(ctx, t, dir, addr, text, sid, resume)
		}
		if out != nil {
			addUsage(total, out.usage)
		}
		if err != nil {
			return nil, err
		}
		resume = true
		halted, _, _ := t.outcome()
		if halted {
			break
		}
		if steer := a.takeSteers(); steer != "" {
			// Operator input is not a continuation: it does not spend the
			// report budget.
			continuations--
			text = steer
			if _, err := a.session.AppendMessage(kit.NewLLMUserMessage(text)); err != nil {
				return nil, err
			}
			continue
		}
		if a.followup || a.cfg.Reports == nil || a.cfg.ReportPrompt == "" || continuations >= a.cfg.MaxContinuations {
			break
		}
		// The answer only steers the model; the orchestrator still decides
		// from typed reports alone.
		if missing, err := a.cfg.Reports.MissingReport(ctx, runID); err != nil || !missing {
			break
		}
		text = a.cfg.ReportPrompt
		if _, err := a.session.AppendMessage(kit.NewLLMUserMessage(text)); err != nil {
			return nil, err
		}
	}
	res := &kit.TurnResult{Response: out.response, SessionID: sid, StopReason: "stop", TotalUsage: total, Messages: a.session.GetMessages()}
	if halted, tool, value := t.outcome(); halted {
		res.FinalValue, res.HaltedByTool, res.StopReason = value, tool, "tool-calls"
	}
	return res, nil
}

func addUsage(total *kit.LLMUsage, u *usage) {
	if u == nil {
		return
	}
	total.InputTokens += u.InputTokens
	total.OutputTokens += u.OutputTokens
	total.CacheCreationTokens += u.CacheCreationInputTokens
	total.CacheReadTokens += u.CacheReadInputTokens
	total.TotalTokens = total.InputTokens + total.OutputTokens + total.CacheCreationTokens + total.CacheReadTokens
}

type usage struct {
	InputTokens              int64 `json:"input_tokens"`
	OutputTokens             int64 `json:"output_tokens"`
	CacheCreationInputTokens int64 `json:"cache_creation_input_tokens"`
	CacheReadInputTokens     int64 `json:"cache_read_input_tokens"`
}

// event is one line of `claude -p --output-format stream-json`.
type event struct {
	Type    string `json:"type"`
	Subtype string `json:"subtype"`
	Message *struct {
		Content json.RawMessage `json:"content"`
	} `json:"message"`
	ParentToolUseID *string `json:"parent_tool_use_id"`
	Result          string  `json:"result"`
	IsError         bool    `json:"is_error"`
	APIErrorStatus  int     `json:"api_error_status"`
	Usage           *usage  `json:"usage"`
}

type block struct {
	Type      string          `json:"type"`
	Text      string          `json:"text"`
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Input     json.RawMessage `json:"input"`
	ToolUseID string          `json:"tool_use_id"`
	Content   json.RawMessage `json:"content"`
	IsError   bool            `json:"is_error"`
}

type output struct {
	response       string
	usage          *usage
	unknownSession bool
}

// tail keeps the end of the subprocess's stderr for one diagnostic check.
type tail struct {
	mu  sync.Mutex
	buf []byte
}

func (t *tail) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, p...)
	if len(t.buf) > 4096 {
		t.buf = t.buf[len(t.buf)-4096:]
	}
	return len(p), nil
}

func (t *tail) contains(s string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return bytes.Contains(t.buf, []byte(s))
}

func (a *agent) invoke(ctx context.Context, t *turn, dir, addr, text, sid string, resume bool) (*output, error) {
	servers := map[string]any{}
	maps.Copy(servers, a.cfg.MCPServers)
	servers[ServerName] = map[string]any{
		"type": "http", "url": "http://" + addr + mcpPath,
		"headers": map[string]string{"Authorization": "Bearer " + t.token},
	}
	config, err := json.Marshal(map[string]any{"mcpServers": servers})
	if err != nil {
		return nil, err
	}
	// The token goes in a private file, not on the command line.
	private, err := os.MkdirTemp("", "jawa-claude-")
	if err != nil {
		return nil, errors.New("claudeengine: could not create the turn's private directory")
	}
	defer func() { _ = os.RemoveAll(private) }()
	configPath := filepath.Join(private, "mcp.json")
	if err := os.WriteFile(configPath, config, 0o600); err != nil {
		return nil, errors.New("claudeengine: could not write the turn's MCP configuration")
	}

	args := []string{"-p", "--output-format", "stream-json", "--verbose", "--dangerously-skip-permissions", "--strict-mcp-config", "--mcp-config", configPath}
	if resume {
		args = append(args, "--resume", sid)
	} else {
		args = append(args, "--session-id", sid)
	}
	if a.cfg.Model != "" {
		args = append(args, "--model", a.cfg.Model)
	}
	system := a.cfg.Instructions
	if a.cfg.Reports != nil {
		system += toolNote
	}
	if system != "" {
		args = append(args, "--append-system-prompt", system)
	}

	cmd := exec.CommandContext(ctx, a.cfg.Binary, args...)
	cmd.Dir = dir
	cmd.Env = a.cfg.Env
	cmd.Stdin = strings.NewReader(text)
	stderr := &tail{}
	cmd.Stderr = stderr
	ownProcessGroup(cmd)
	cmd.WaitDelay = 10 * time.Second
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, errors.New("claudeengine: could not start Claude Code; check that it is installed and on PATH")
	}

	// A committed report ends the turn. Give the process time to finish on
	// its own, then stop it: nothing after the report may change the work.
	exited := make(chan struct{})
	watched := make(chan struct{})
	go func() {
		defer close(watched)
		select {
		case <-exited:
			return
		case <-t.halt:
		}
		select {
		case <-exited:
		case <-time.After(a.cfg.HaltGrace):
			killProcessGroup(cmd)
		}
	}()

	out := &output{}
	trace := &trace{ctx: ctx, session: a.session}
	final := false
	failure := ""
	reader := bufio.NewReaderSize(stdout, 64<<10)
	for {
		line, readErr := reader.ReadBytes('\n')
		if len(bytes.TrimSpace(line)) > 0 {
			var ev event
			if json.Unmarshal(line, &ev) == nil {
				switch ev.Type {
				case "assistant", "user":
					// A subagent's messages belong to its own tool call.
					if ev.Message != nil && ev.ParentToolUseID == nil {
						var blocks []block
						if json.Unmarshal(ev.Message.Content, &blocks) == nil {
							if text := trace.add(ev.Type, blocks); text != "" {
								out.response = text
							}
						}
					}
				case "result":
					final = true
					out.usage = ev.Usage
					if ev.IsError {
						// Name the kind of failure only. The result text can
						// quote a provider response, which is never returned.
						switch {
						case ev.APIErrorStatus != 0:
							failure = fmt.Sprintf("an API error (status %d)", ev.APIErrorStatus)
						case ev.Subtype != "" && ev.Subtype != "success":
							failure = ev.Subtype
						default:
							failure = "an error"
						}
					} else if ev.Result != "" {
						out.response = ev.Result
					}
				}
			}
		}
		if readErr != nil {
			if readErr != io.EOF {
				killProcessGroup(cmd)
			}
			break
		}
	}
	waitErr := cmd.Wait()
	close(exited)
	<-watched
	trace.finish()

	if err := ctx.Err(); err != nil {
		return out, err
	}
	if halted, _, _ := t.outcome(); halted {
		return out, nil
	}
	if resume && !final && stderr.contains("No conversation found") {
		out.unknownSession = true
		return out, errors.New("claudeengine: Claude Code does not know the run's session")
	}
	switch {
	case failure != "":
		return out, fmt.Errorf("claudeengine: Claude Code ended the turn with %s", failure)
	case !final && waitErr != nil:
		return out, fmt.Errorf("claudeengine: Claude Code exited without a result (%s)", exitStatus(waitErr))
	case !final:
		return out, errors.New("claudeengine: Claude Code exited without a result")
	}
	return out, nil
}

func exitStatus(err error) string {
	if exit, ok := errors.AsType[*exec.ExitError](err); ok {
		return exit.String()
	}
	return "process error"
}

const maxToolText = 16 << 10

// trace mirrors Claude Code's steps into the BONNIE session, so the journal
// and the Runs view show the work. A step is an assistant message and the
// results of the tools it called; it is written only when complete, so the
// journal never holds a tool call without its result.
type trace struct {
	ctx     context.Context
	session *runtime.Session
	parts   []kit.LLMMessagePart
	results []kit.LLMMessagePart
	open    map[string]bool
}

// add records one message and returns its text when it is assistant text.
func (t *trace) add(role string, blocks []block) string {
	text := ""
	for _, b := range blocks {
		switch {
		case role == "assistant" && b.Type == "text" && b.Text != "":
			t.settle()
			t.parts = append(t.parts, kit.LLMTextPart{Text: b.Text})
			text = b.Text
		case role == "assistant" && b.Type == "tool_use" && b.ID != "":
			t.settle()
			input := string(b.Input)
			if input == "" {
				input = "{}"
			}
			t.parts = append(t.parts, kit.LLMToolCallPart{ToolCallID: b.ID, ToolName: b.Name, Input: input})
			if t.open == nil {
				t.open = map[string]bool{}
			}
			t.open[b.ID] = true
		case role == "user" && b.Type == "tool_result" && t.open[b.ToolUseID]:
			delete(t.open, b.ToolUseID)
			content := resultText(b.Content)
			var output kit.LLMToolResultOutputContent = kit.LLMToolResultOutputContentText{Text: content}
			if b.IsError {
				output = kit.LLMToolResultOutputContentError{Error: errors.New(content)}
			}
			t.results = append(t.results, kit.LLMToolResultPart{ToolCallID: b.ToolUseID, Output: output})
			if len(t.open) == 0 {
				t.flush()
			}
		}
	}
	return text
}

// settle writes a finished step before the next one starts.
func (t *trace) settle() {
	if len(t.results) > 0 && len(t.open) == 0 {
		t.flush()
	}
}

// finish writes what remains, without the calls that never got a result.
func (t *trace) finish() {
	if len(t.open) > 0 {
		kept := t.parts[:0]
		for _, part := range t.parts {
			if call, ok := part.(kit.LLMToolCallPart); ok && t.open[call.ToolCallID] {
				continue
			}
			kept = append(kept, part)
		}
		t.parts, t.open = kept, nil
	}
	t.flush()
}

func (t *trace) flush() {
	if len(t.parts) == 0 {
		t.results = nil
		return
	}
	msgs := []kit.LLMMessage{{Role: "assistant", Content: t.parts}}
	if len(t.results) > 0 {
		msgs = append(msgs, kit.LLMMessage{Role: "tool", Content: t.results})
	}
	// A journal failure loses trace detail, not the turn.
	_, _ = t.session.AppendStep(t.ctx, msgs)
	t.parts, t.results = nil, nil
}

// resultText flattens a tool_result's content, which is a string or a list
// of blocks, and bounds what one result adds to the journal.
func resultText(raw json.RawMessage) string {
	var text string
	if json.Unmarshal(raw, &text) != nil {
		var blocks []block
		if json.Unmarshal(raw, &blocks) == nil {
			var b strings.Builder
			for _, part := range blocks {
				if part.Type == "text" {
					b.WriteString(part.Text)
				}
			}
			text = b.String()
		}
	}
	if len(text) > maxToolText {
		text = strings.ToValidUTF8(text[:maxToolText], "") + "\n[truncated]"
	}
	return text
}
