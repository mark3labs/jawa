package orchestrator

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"github.com/mark3labs/mcp-go/client/transport"
	"golang.org/x/crypto/bcrypt"
	"golang.org/x/oauth2"
)

func TestMCPOAuthProvider(t *testing.T) {
	t.Run("dedicated", func(t *testing.T) { testMCPOAuthProvider(t, false) })
	t.Run("shared", func(t *testing.T) { testMCPOAuthProvider(t, true) })
}

func testMCPOAuthProvider(t *testing.T, shared bool) {
	ctx := t.Context()
	wf := actionWorkflow(t)
	hash, err := bcrypt.GenerateFromPassword([]byte("test-password"), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	if err = wf.s.CreateAdmin("operator", string(hash)); err != nil {
		t.Fatal(err)
	}
	o := &mcpOAuth{dashboard: &app{s: wf.s}}
	h := newMCPHTTPServer(ctx, wf.s, wf, nil, o).Handler
	if shared {
		h = (&mcpService{s: wf.s, w: wf, oauth: o}).sharedHandler(o.dashboard)
	}
	srv := httptest.NewTLSServer(h)
	defer srv.Close()
	request := func(path, body string, cookie *http.Cookie, status int) *httptest.ResponseRecorder {
		t.Helper()
		method := "GET"
		if body != "" {
			method = "POST"
		}
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		if cookie != nil {
			r.AddCookie(cookie)
		}
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != status {
			t.Fatalf("got %d for %s, expected %d", w.Code, r.URL.Path, status)
		}
		return w
	}
	request(serverMetadata, "", nil, 404)
	o.resource = srv.URL + "/mcp"
	if err = o.configure(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(request("/mcp", "", nil, 401).Header().Get("WWW-Authenticate"), srv.URL+protectedMetadata+"/mcp") {
		t.Fatal("wrong discovery challenge")
	}
	const redirect = "http://127.0.0.1:58422/callback"
	tokens := transport.NewMemoryTokenStore()
	agent := transport.NewOAuthHandler(transport.OAuthConfig{HTTPClient: srv.Client(), RedirectURI: redirect, PKCEEnabled: true, Scopes: []string{mcpOAuthScope}, TokenStore: tokens})
	agent.SetBaseURL(o.resource)
	if err = agent.RegisterClient(ctx, "test agent"); err != nil {
		t.Fatal(err)
	}
	verifier := oauth2.GenerateVerifier()
	auth, err := agent.GetAuthorizationURL(ctx, "state-value", oauth2.S256ChallengeFromVerifier(verifier))
	if err != nil {
		t.Fatal(err)
	}
	page := request(auth, "", nil, 200)
	if got := page.Header().Get("Referrer-Policy"); got != "origin" {
		t.Fatalf("consent Referrer-Policy = %q, want origin", got)
	}
	csrf := regexp.MustCompile(`name="_csrf" value="([a-f0-9]+)"`).FindStringSubmatch(page.Body.String())
	if len(csrf) != 2 {
		t.Fatal("missing consent form")
	}
	cookie := page.Result().Cookies()[0]
	form := url.Values{"_csrf": {csrf[1]}, "username": {"operator"}, "password": {"test-password"}, "decision": {"allow"}}
	request(auth, form.Encode(), nil, 403)
	request(auth+"&extra=x", form.Encode(), cookie, 403)
	request(auth+"&client_id=bad", "", nil, 400)
	request(strings.Replace(auth, "S256", "plain", 1), "", nil, 400)
	request(strings.Replace(auth, url.QueryEscape(redirect), url.QueryEscape("https://other.example/"), 1), "", nil, 400)
	form.Set("decision", "deny")
	if !strings.Contains(request(auth, form.Encode(), cookie, 303).Header().Get("Location"), "error=access_denied") {
		t.Fatal("denial did not return OAuth error")
	}
	form.Set("decision", "allow")
	callback, err := url.Parse(request(auth, form.Encode(), cookie, 303).Header().Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	if err = agent.ProcessAuthorizationCallback(ctx, callback.Query(), verifier); err != nil {
		t.Fatal(err)
	}
	first, err := tokens.GetToken(ctx)
	if err != nil || first.RefreshToken == "" {
		t.Fatal("missing refresh token")
	}
	next, err := agent.RefreshToken(ctx, first.RefreshToken)
	if err != nil {
		t.Fatal(err)
	}
	if next.RefreshToken == first.RefreshToken {
		t.Fatal("refresh not rotated")
	}
	local := httptest.NewServer(h)
	defer local.Close()
	mcpCall(t, mcpTestClient(t, local.URL, next.AccessToken), "list_projects", nil)
	_, key, err := wf.s.CreateAPIKey(ctx, "local")
	if err != nil {
		t.Fatal(err)
	}
	mcpTestClient(t, local.URL, key)
}

func TestMCPOAuthConfig(t *testing.T) {
	for _, raw := range []string{"http://example.org/mcp", "https://user@example.com/mcp", "https://example.com/other", "https://example.com/mcp?bad"} {
		o := mcpOAuth{resource: raw}
		if o.configure() == nil {
			t.Fatal("unsafe configuration accepted")
		}
	}
	for _, raw := range []string{"http://example.org/cb", "https://user@example.com/cb", "https://example.com/cb#fragment", "javascript:alert(1)", "http://localhost.example.com/cb", "https://example.com/cb?code=x"} {
		if validCallback(raw) {
			t.Fatal("unsafe callback accepted")
		}
	}
}
