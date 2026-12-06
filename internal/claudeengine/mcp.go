package claudeengine

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"jawa/internal/reportprotocol"
	"jawa/internal/reporttools"
)

// ServerName is the MCP server Claude Code sees. Its tools are therefore named
// mcp__jawa__<tool>.
const ServerName = "jawa"

const mcpPath = "/mcp"

// turn is one active engine turn. Its bearer token is the only thing the
// subprocess holds: task, agent, run, attempt and turn identity stay in the
// host, as they do for Kit tools.
type turn struct {
	token   string
	runID   string
	ctx     context.Context
	reports Reporter

	mu     sync.Mutex
	halted bool
	tool   string
	value  any
	halt   chan struct{}
}

func (t *turn) stop(tool string, value any) {
	t.mu.Lock()
	defer t.mu.Unlock()
	// The first committed report decides the turn, as in Kit.
	if t.halted {
		return
	}
	t.halted, t.tool, t.value = true, tool, value
	close(t.halt)
}

func (t *turn) outcome() (bool, string, any) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.halted, t.tool, t.value
}

type turnKey struct{}

type reportArgs struct {
	Questions  []string `json:"questions"`
	Spec       string   `json:"spec"`
	RepoCommit string   `json:"repo_commit"`
	PRNumber   int      `json:"pr_number"`
	Reason     string   `json:"reason"`
}

var reportKinds = map[string]reportprotocol.Kind{
	"clarify":       reportprotocol.Clarify,
	"proposeSpec":   reportprotocol.ProposeSpec,
	"completeTask":  reportprotocol.CompleteTask,
	"reportBlocker": reportprotocol.ReportBlocker,
}

// reportServer mirrors the Kit report tools: same names, descriptions and
// input schemas, taken from their definitions.
func reportServer() (*server.MCPServer, error) {
	srv := server.NewMCPServer(ServerName, "1", server.WithToolCapabilities(false), server.WithRecovery())
	for _, tool := range reporttools.Tools(reporttools.Binding{}) {
		info := tool.Info()
		kind, ok := reportKinds[info.Name]
		if !ok {
			return nil, errors.New("claudeengine: unknown report tool " + info.Name)
		}
		schema, err := json.Marshal(map[string]any{"type": "object", "properties": info.Parameters, "required": info.Required})
		if err != nil {
			return nil, err
		}
		name := info.Name
		srv.AddTool(mcp.NewToolWithRawSchema(name, info.Description, schema), func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			t, _ := ctx.Value(turnKey{}).(*turn)
			if t == nil || t.reports == nil {
				return mcp.NewToolResultError("typed report tools require a trusted managed NATS task"), nil
			}
			var args reportArgs
			if err := req.BindArguments(&args); err != nil {
				return mcp.NewToolResultError("invalid report arguments"), nil
			}
			// The turn's context, not the request's: a dropped HTTP
			// connection must not abandon a report mid-commit.
			out, err := t.reports.Report(t.ctx, t.runID, "claude-"+rand.Text(), kind, reportprotocol.Payload{
				Questions: args.Questions, Spec: args.Spec, RepoCommit: args.RepoCommit, PRNumber: args.PRNumber, Reason: args.Reason,
			})
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			if out.IsError {
				return mcp.NewToolResultError(out.Content), nil
			}
			if out.Halt {
				t.stop(name, out.FinalValue)
				return mcp.NewToolResultText(out.Content + " This turn is over: stop now, without further tool calls or changes."), nil
			}
			return mcp.NewToolResultText(out.Content), nil
		})
	}
	return srv, nil
}

// listen starts the loopback report server once.
func (e *Engine) listen() (string, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.ln != nil {
		return e.ln.Addr().String(), nil
	}
	srv, err := reportServer()
	if err != nil {
		return "", err
	}
	transport := server.NewStreamableHTTPServer(srv, server.WithEndpointPath(mcpPath), server.WithStateLess(true), server.WithDisableLocalhostProtection(true))
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", errors.New("claudeengine: could not open the loopback report listener")
	}
	e.ln = ln
	httpServer := &http.Server{
		ReadHeaderTimeout: 10 * time.Second,
		MaxHeaderBytes:    32 << 10,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "no-store")
			if r.URL.Path != mcpPath {
				http.NotFound(w, r)
				return
			}
			// Browser clients are never the subprocess.
			if _, present := r.Header["Origin"]; present {
				http.Error(w, "browser origins are not allowed", http.StatusForbidden)
				return
			}
			token, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
			t := e.lookup(token)
			if t == nil {
				http.Error(w, "unknown turn", http.StatusUnauthorized)
				return
			}
			r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
			transport.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), turnKey{}, t)))
		}),
	}
	e.http = httpServer
	go func() { _ = httpServer.Serve(ln) }()
	return ln.Addr().String(), nil
}

func (e *Engine) lookup(token string) *turn {
	if token == "" {
		return nil
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	for known, t := range e.turns {
		if subtle.ConstantTimeCompare([]byte(known), []byte(token)) == 1 {
			return t
		}
	}
	return nil
}

func (e *Engine) open(ctx context.Context, runID string, reports Reporter) *turn {
	t := &turn{token: rand.Text() + rand.Text(), runID: runID, ctx: ctx, reports: reports, halt: make(chan struct{})}
	e.mu.Lock()
	e.turns[t.token] = t
	e.mu.Unlock()
	return t
}

func (e *Engine) release(t *turn) {
	e.mu.Lock()
	delete(e.turns, t.token)
	e.mu.Unlock()
}

// Close stops the report listener. Active turns lose their report tools.
func (e *Engine) Close() error {
	e.mu.Lock()
	srv := e.http
	e.http, e.ln = nil, nil
	e.mu.Unlock()
	if srv == nil {
		return nil
	}
	return srv.Close()
}
