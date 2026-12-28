package orchestrator

import (
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"golang.org/x/oauth2"
)

const (
	protectedMetadata = "/.well-known/oauth-protected-resource"
	serverMetadata    = "/.well-known/oauth-authorization-server"
	mcpOAuthScope     = "jawa:mcp"
	consentCookie     = "__Host-jawa-consent"
)

// The issuer and audience come exclusively from configuration, never from
// forwarded headers or arbitrary Host values on the MCP listener.
type mcpOAuth struct {
	resource, issuer string
	dashboard        *app
}

func (o *mcpOAuth) configure() error {
	o.issuer = ""
	if o.resource == "" {
		return nil
	}
	u, err := url.Parse(o.resource)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.EscapedPath() != mcpEndpoint || o.resource != "https://"+u.Host+mcpEndpoint {
		return errors.New("MCP OAuth requires a public https://host/mcp resource URL")
	}
	o.issuer = "https://" + u.Host
	return nil
}
func (o *mcpOAuth) enabled() bool { return o != nil && o.issuer != "" }

func (o *mcpOAuth) challenge(w http.ResponseWriter, code string) {
	value := `Bearer realm="jawa", resource_metadata="` + o.issuer + protectedMetadata + mcpEndpoint + `", scope="` + mcpOAuthScope + `"`
	if code != "" {
		value += `, error="` + code + `"`
	}
	w.Header().Set("WWW-Authenticate", value)
	http.Error(w, "Unauthorized", http.StatusUnauthorized)
}

func oauthJSON(w http.ResponseWriter, status int, data any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(data)
}
func oauthError(w http.ResponseWriter, code string) {
	status := http.StatusBadRequest
	if code == "server_error" {
		status = http.StatusServiceUnavailable
	}
	oauthJSON(w, status, map[string]string{"error": code})
}

func (o *mcpOAuth) serve(w http.ResponseWriter, r *http.Request) bool {
	w.Header().Set("Referrer-Policy", "no-referrer")
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	switch r.URL.Path {
	case protectedMetadata, protectedMetadata + mcpEndpoint, serverMetadata, "/assets/style.css":
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return true
		}
		switch r.URL.Path {
		case "/assets/style.css":
			http.FileServer(http.FS(uiAssets)).ServeHTTP(w, r)
		case serverMetadata:
			oauthJSON(w, http.StatusOK, map[string]any{
				"issuer":                                o.issuer,
				"authorization_endpoint":                o.issuer + "/oauth/authorize",
				"token_endpoint":                        o.issuer + "/oauth/token",
				"registration_endpoint":                 o.issuer + "/oauth/register",
				"grant_types_supported":                 []string{"authorization_code", "refresh_token"},
				"response_types_supported":              []string{"code"},
				"token_endpoint_auth_methods_supported": []string{"none"},
				"code_challenge_methods_supported":      []string{"S256"},
				"scopes_supported":                      []string{mcpOAuthScope},
			})
		default:
			oauthJSON(w, http.StatusOK, map[string]any{"resource": o.resource, "authorization_servers": []string{o.issuer}, "scopes_supported": []string{mcpOAuthScope}, "bearer_methods_supported": []string{"header"}})
		}
	case "/oauth/authorize":
		o.authorize(w, r)
	case "/oauth/register", "/oauth/token":
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", "POST")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return true
		}
		if r.URL.Path == "/oauth/register" {
			o.register(w, r)
		} else {
			o.token(w, r)
		}
	default:
		return false
	}
	return true
}

// Public clients register exact callbacks. Permit plaintext only for local
// desktop agents, and exclude ambiguous URL syntax and response parameters.
func validCallback(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || len(raw) > 2048 || u.Hostname() == "" || u.User != nil || strings.ContainsAny(raw, "#\\") || u.String() != raw {
		return false
	}
	localHTTP := u.Scheme == "http" && slices.Contains([]string{"localhost", "127.0.0.1", "::1"}, u.Hostname())
	if u.Scheme != "https" && !localHTTP {
		return false
	}
	q, err := url.ParseQuery(u.RawQuery)
	return err == nil && !q.Has("code") && !q.Has("state") && !q.Has("error") && !q.Has("iss")
}

type oauthRegistration struct {
	ID        string   `json:"client_id"`
	Name      string   `json:"client_name"`
	Redirects []string `json:"redirect_uris"`
	Method    string   `json:"token_endpoint_auth_method"`
	Grants    []string `json:"grant_types"`
	Responses []string `json:"response_types"`
	Scope     string   `json:"scope"`
}

func (o *mcpOAuth) register(w http.ResponseWriter, r *http.Request) {
	var c oauthRegistration
	body, err := io.ReadAll(r.Body)
	media, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || media != "application/json" || json.Unmarshal(body, &c) != nil || len(c.Redirects) == 0 || len(c.Redirects) > 10 {
		oauthError(w, "invalid_client_metadata")
		return
	}
	for _, uri := range c.Redirects {
		if !validCallback(uri) {
			oauthError(w, "invalid_redirect_uri")
			return
		}
	}
	c.Name = strings.TrimSpace(c.Name)
	if c.Name == "" {
		c.Name = "MCP client"
	}
	if len(c.Name) > 128 || strings.IndexFunc(c.Name, func(r rune) bool { return !unicode.IsPrint(r) }) >= 0 || (c.Method != "" && c.Method != "none") || (c.Scope != "" && c.Scope != mcpOAuthScope) || (len(c.Responses) > 0 && !slices.Equal(c.Responses, []string{"code"})) {
		oauthError(w, "invalid_client_metadata")
		return
	}
	for _, grant := range c.Grants {
		if grant != "authorization_code" && grant != "refresh_token" {
			oauthError(w, "invalid_client_metadata")
			return
		}
	}
	c.ID, err = o.dashboard.s.registerOAuthClient(r.Context(), o.resource, c.Name, c.Redirects)
	if err != nil {
		oauthError(w, "server_error")
		return
	}
	c.Method, c.Scope = "none", mcpOAuthScope
	c.Grants = []string{"authorization_code", "refresh_token"}
	c.Responses = []string{"code"}
	oauthJSON(w, http.StatusCreated, c)
}

func singleParams(p url.Values) bool {
	for _, values := range p {
		if len(values) != 1 {
			return false
		}
	}
	return true
}
func oauthForm(r *http.Request) bool {
	media, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	return media == "application/x-www-form-urlencoded" && r.ParseForm() == nil && singleParams(r.PostForm)
}

func (o *mcpOAuth) validTarget(w http.ResponseWriter, p url.Values) bool {
	if p.Has("resource") && p.Get("resource") != o.resource {
		oauthError(w, "invalid_target")
		return false
	}
	if p.Has("scope") && p.Get("scope") != mcpOAuthScope {
		oauthError(w, "invalid_scope")
		return false
	}
	return true
}

func (o *mcpOAuth) authorize(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'self' 'unsafe-inline'; frame-ancestors 'none'; base-uri 'none'")
	w.Header().Set("X-Frame-Options", "DENY")
	if r.Method != http.MethodGet && r.Method != http.MethodPost {
		w.Header().Set("Allow", "GET, POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	q, err := url.ParseQuery(r.URL.RawQuery)
	challenge := q.Get("code_challenge")
	decoded, decodeErr := base64.RawURLEncoding.Strict().DecodeString(challenge)
	if err != nil || !singleParams(q) || q.Get("response_type") != "code" || q.Get("code_challenge_method") != "S256" || decodeErr != nil || len(decoded) != 32 || len(challenge) != 43 || q.Get("client_id") == "" {
		oauthError(w, "invalid_request")
		return
	}
	if !o.validTarget(w, q) {
		return
	}
	client, redirect := q.Get("client_id"), q.Get("redirect_uri")
	name, registered, err := o.dashboard.s.oauthClient(r.Context(), o.resource, client)
	if err != nil && !errors.Is(err, errAPIKeyInvalid) {
		oauthError(w, "server_error")
		return
	}
	if err != nil || !slices.Contains(registered, redirect) || !validCallback(redirect) {
		oauthError(w, "invalid_request")
		return
	}
	if r.Method == http.MethodGet {
		renderConsent(w, r, name, redirect, "")
		return
	}
	cookie, err := r.Cookie(consentCookie)
	if err != nil || !oauthForm(r) || len(r.PostForm.Get("_csrf")) != 64 || (r.Header.Get("Origin") != "" && r.Header.Get("Origin") != o.issuer) || subtle.ConstantTimeCompare([]byte(cookie.Value), []byte(tokenHash(r.PostForm.Get("_csrf")+"\x00"+r.URL.RawQuery))) != 1 {
		http.Error(w, "invalid consent request", http.StatusForbidden)
		return
	}
	response := url.Values{}
	if q.Has("state") {
		response.Set("state", q.Get("state"))
	}
	switch r.PostForm.Get("decision") {
	case "deny":
		response.Set("error", "access_denied")
	case "allow":
		if !o.dashboard.allowLogin(r) {
			w.Header().Set("Retry-After", "60")
			http.Error(w, "too many login attempts", http.StatusTooManyRequests)
			return
		}
		if !o.dashboard.validLogin(r.PostForm.Get("username"), r.PostForm.Get("password")) {
			renderConsent(w, r, name, redirect, "Invalid username or password")
			return
		}
		code, err := o.dashboard.s.issueOAuthCode(r.Context(), o.resource, client, redirect, challenge)
		if err != nil {
			oauthError(w, "server_error")
			return
		}
		response.Set("code", code)
	default:
		oauthError(w, "invalid_request")
		return
	}
	cookie.MaxAge = -1
	cookie.Path = "/"
	cookie.Secure = true
	cookie.HttpOnly = true
	http.SetCookie(w, cookie)
	separator := "?"
	if strings.Contains(redirect, "?") {
		separator = "&"
	}
	// 303 forces a fresh GET: never forward the login POST to the client.
	w.Header().Set("Location", redirect+separator+response.Encode())
	w.WriteHeader(http.StatusSeeOther)
}

func renderConsent(w http.ResponseWriter, r *http.Request, name, redirect, message string) {
	// Keep the POST Origin for CSRF checks without sending the authorization query as Referer.
	w.Header().Set("Referrer-Policy", "origin")
	nonce := newID()
	http.SetCookie(w, &http.Cookie{Name: consentCookie, Value: tokenHash(nonce + "\x00" + r.URL.RawQuery), Path: "/", Secure: true, HttpOnly: true, SameSite: http.SameSiteStrictMode, MaxAge: 600})
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if message != "" {
		w.WriteHeader(http.StatusUnauthorized)
	}
	_ = oauthConsentPage(name, redirect, nonce, message).Render(r.Context(), w)
}

var pkceVerifier = regexp.MustCompile(`^[A-Za-z0-9._~-]{43,128}$`)

func (o *mcpOAuth) token(w http.ResponseWriter, r *http.Request) {
	if !oauthForm(r) || r.URL.RawQuery != "" || r.Header.Get("Authorization") != "" || r.PostForm.Has("client_secret") || r.PostForm.Get("client_id") == "" {
		oauthError(w, "invalid_request")
		return
	}
	p := r.PostForm
	if !o.validTarget(w, p) {
		return
	}
	var code, redirect, challenge, refresh string
	switch p.Get("grant_type") {
	case "authorization_code":
		code, redirect = p.Get("code"), p.Get("redirect_uri")
		verifier := p.Get("code_verifier")
		if code == "" || redirect == "" || !pkceVerifier.MatchString(verifier) {
			oauthError(w, "invalid_grant")
			return
		}
		challenge = oauth2.S256ChallengeFromVerifier(verifier)
	case "refresh_token":
		refresh = p.Get("refresh_token")
		if refresh == "" {
			oauthError(w, "invalid_grant")
			return
		}
	default:
		oauthError(w, "unsupported_grant_type")
		return
	}
	access, next, err := o.dashboard.s.exchangeOAuth(r.Context(), o.resource, p.Get("client_id"), code, redirect, challenge, refresh)
	if errors.Is(err, errAPIKeyInvalid) {
		oauthError(w, "invalid_grant")
		return
	}
	if err != nil {
		oauthError(w, "server_error")
		return
	}
	oauthJSON(w, http.StatusOK, map[string]any{"access_token": access, "refresh_token": next, "expires_in": 3600, "token_type": "Bearer", "scope": mcpOAuthScope})
}
