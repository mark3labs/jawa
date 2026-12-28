package orchestrator

import (
	"bytes"
	"context"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

type mcpStartupOutput struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (o *mcpStartupOutput) Write(b []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.buf.Write(b)
}
func (o *mcpStartupOutput) String() string { o.mu.Lock(); defer o.mu.Unlock(); return o.buf.String() }
func startupAddr(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := listener.Addr().String()
	_ = listener.Close()
	return addr
}

func TestCommandMCPListener(t *testing.T) {
	for _, mode := range []string{"disabled", "shared", "separate", "keys"} {
		t.Run(mode, func(t *testing.T) {
			dashboard := startupAddr(t)
			addr := dashboard
			separate := ""
			if mode == "separate" || mode == "keys" {
				separate = startupAddr(t)
				addr = separate
			}
			resource := ""
			if mode == "shared" || mode == "separate" {
				resource = "https://jawa.example.com/mcp"
			}
			t.Setenv("JAWA_ORCHESTRATOR_MCP_OAUTH_RESOURCE", resource)
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			output := &mcpStartupOutput{}
			cmd := Command()
			cmd.SetOut(output)
			cmd.SetErr(output)
			cmd.SetArgs([]string{"--data-dir", t.TempDir(), "--listen", dashboard, "--nats-listen", "127.0.0.1:0", "--mcp-listen", separate})
			done := make(chan error, 1)
			go func() { done <- cmd.ExecuteContext(ctx) }()
			ready := false
			client := &http.Client{Timeout: time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
			check := func(host, path string, status int) http.Header {
				t.Helper()
				res, err := client.Get("http://" + host + path)
				if err != nil {
					t.Fatal(err)
				}
				_ = res.Body.Close()
				if res.StatusCode != status {
					t.Fatalf("%s: got %d, want %d", path, res.StatusCode, status)
				}
				return res.Header
			}
			for ctx.Err() == nil {
				req, err := http.NewRequestWithContext(ctx, "POST", "http://"+addr+"/mcp", strings.NewReader("{}"))
				if err != nil {
					t.Fatal(err)
				}
				res, err := client.Do(req)
				if err == nil {
					_ = res.Body.Close()
					if res.StatusCode == 401 || mode == "disabled" && res.StatusCode == 303 {
						ready = true
						break
					}
				}
				select {
				case err := <-done:
					t.Fatalf("early exit: %v", err)
				case <-time.After(20 * time.Millisecond):
				}
			}
			if ready {
				check(dashboard, "/settings", 303)
				if mode != "shared" {
					check(dashboard, serverMetadata, 303)
					check(dashboard, mcpEndpoint, 303)
				}
				if resource != "" {
					for _, path := range []string{serverMetadata, protectedMetadata, protectedMetadata + mcpEndpoint} {
						if check(addr, path, 200).Get("Content-Type") != "application/json" {
							t.Fatal("expected JSON metadata")
						}
					}
					if !strings.Contains(check(addr, mcpEndpoint, 401).Get("WWW-Authenticate"), "resource_metadata=") {
						t.Fatal("missing OAuth challenge")
					}
				}
			}
			cancel()
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(15 * time.Second):
				t.Fatal("shutdown timed out")
			}
			if !ready || strings.Contains(output.String(), "MCP endpoint ready") != (mode != "disabled") {
				t.Fatal("MCP listener not ready")
			}
		})
	}
}
func TestSettingsMCPListenOverride(t *testing.T) {
	a := testApp(t)
	session, csrf := setupTest(t, a)
	form := url.Values{"_csrf": {csrf.Value}, "mcp-listen": {"127.0.0.1:8090"}}
	status(t, request(a, "POST", "/settings/orchestrator", form, session, csrf), 303)
	values, err := a.s.DashboardOverrides()
	if err != nil || values["mcp-listen"] != "127.0.0.1:8090" {
		t.Fatal(values, err)
	}
	form.Set("mcp-listen", "bad")
	if res := request(a, "POST", "/settings/orchestrator", form, session, csrf); res.Code < 400 {
		t.Fatal("invalid MCP address accepted")
	}
}
