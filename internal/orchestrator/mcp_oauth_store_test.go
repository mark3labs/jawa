package orchestrator

import (
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestOAuthStoreGrant(t *testing.T) {
	ctx, s := t.Context(), testStore(t)
	name := strings.Repeat("界", 70)
	redirects := []string{"https://example.org/cb", "http://127.0.0.1:1234/"}
	id, err := s.registerOAuthClient(ctx, "res", name, redirects)
	if err != nil {
		t.Fatal(err)
	}
	if got, uris, err := s.oauthClient(ctx, "res", id); err != nil || got != name || !slices.Equal(uris, redirects) {
		t.Fatal("client round trip", err)
	}
	if _, _, err := s.oauthClient(ctx, "other", id); err != errAPIKeyInvalid {
		t.Fatal("wrong resource", err)
	}
	if _, err := s.issueOAuthCode(ctx, "res", id, "bad", "challenge"); err != errAPIKeyInvalid {
		t.Fatal("unregistered redirect", err)
	}
	code, err := s.issueOAuthCode(ctx, "res", id, redirects[1], "challenge")
	if err != nil {
		t.Fatal(err)
	}
	var expires int64
	if err := s.db.QueryRow(`SELECT expires_at FROM oauth_codes WHERE code_hash=?`, tokenHash(code)).Scan(&expires); err != nil || expires < time.Now().Unix()+115 || expires > time.Now().Unix()+120 {
		t.Fatal("code hash/expiry", err)
	}
	for _, bad := range [][4]string{{"other", id, redirects[1], "challenge"}, {"res", "bad", redirects[1], "challenge"}, {"res", id, redirects[0], "challenge"}, {"res", id, redirects[1], "bad"}} {
		if _, _, err := s.exchangeOAuth(ctx, bad[0], bad[1], code, bad[2], bad[3], ""); err != errAPIKeyInvalid {
			t.Fatal("invalid grant", err)
		}
	}
	if keys, err := s.APIKeys(ctx); err != nil || len(keys) != 0 {
		t.Fatal("premature principal", err)
	}
	access, refresh, err := s.exchangeOAuth(ctx, "res", id, code, redirects[1], "challenge", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.exchangeOAuth(ctx, "res", id, code, redirects[1], "challenge", ""); err != errAPIKeyInvalid {
		t.Fatal("reused code", err)
	}
	key, err := s.authenticateOAuth(ctx, "res", access)
	if err != nil || key.Prefix != "OAuth" || !strings.HasPrefix(key.Name, "OAuth 界") || utf8.RuneCountInString(key.Name) > 64 {
		t.Fatal("operator", err)
	}
	for _, v := range []string{code, access, refresh} {
		if strings.HasPrefix(v, apiKeyPrefix) || len(v) != 64 {
			t.Fatal("unexpected secret format")
		}
	}
	if _, err = s.authenticateOAuth(ctx, "other", access); err != errAPIKeyInvalid {
		t.Fatal("wrong audience", err)
	}
	if _, err = s.authenticateOAuth(ctx, "res", refresh); err != errAPIKeyInvalid {
		t.Fatal("refresh as access", err)
	}
	var a, r int64
	if err = s.db.QueryRow(`SELECT access_expires_at,refresh_expires_at FROM oauth_tokens WHERE access_hash=? AND refresh_hash=?`, tokenHash(access), tokenHash(refresh)).Scan(&a, &r); err != nil || a < time.Now().Unix()+3595 || r-a != 29*86400+23*3600 {
		t.Fatal("token hashes/expiry", err)
	}
	if _, err = s.db.Exec(`UPDATE oauth_tokens SET access_expires_at=0,refresh_expires_at=0`); err != nil {
		t.Fatal(err)
	}
	if _, err = s.authenticateOAuth(ctx, "res", access); err != errAPIKeyInvalid {
		t.Fatal("expired access", err)
	}
	if _, _, err = s.exchangeOAuth(ctx, "res", id, "", "", "", refresh); err != errAPIKeyInvalid {
		t.Fatal("expired refresh", err)
	}
}

func TestOAuthStoreRevocation(t *testing.T) {
	ctx, s := t.Context(), testStore(t)
	id, err := s.registerOAuthClient(ctx, "res", "client", []string{"cb"})
	if err != nil {
		t.Fatal(err)
	}
	grant := func() (string, string) {
		t.Helper()
		code, err := s.issueOAuthCode(ctx, "res", id, "cb", "challenge")
		if err != nil {
			t.Fatal(err)
		}
		a, r, err := s.exchangeOAuth(ctx, "res", id, code, "cb", "challenge", "")
		if err != nil {
			t.Fatal(err)
		}
		return a, r
	}
	access, refresh := grant()
	otherAccess, otherRefresh := grant()
	key, err := s.authenticateOAuth(ctx, "res", access)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = s.exchangeOAuth(ctx, "res", "other", "", "", "", refresh); err != errAPIKeyInvalid {
		t.Fatal("wrong client", err)
	}
	if _, _, err = s.exchangeOAuth(ctx, "other", id, "", "", "", refresh); err != errAPIKeyInvalid {
		t.Fatal("wrong resource", err)
	}
	rotate := func(r string) (string, string, error) { return s.exchangeOAuth(ctx, "res", id, "", "", "", r) }
	next, replacement, err := rotate(refresh)
	if err != nil || next == access || replacement == refresh {
		t.Fatal("rotation", err)
	}
	if got, err := s.authenticateOAuth(ctx, "res", next); err != nil || got.ID != key.ID {
		t.Fatal("operator changed", err)
	}
	if _, _, err = rotate(refresh); err != errAPIKeyInvalid {
		t.Fatal("replay accepted", err)
	}
	for _, token := range []string{access, next} {
		if _, err = s.authenticateOAuth(ctx, "res", token); err != errAPIKeyInvalid {
			t.Fatal("family access survived", err)
		}
	}
	if _, _, err = rotate(replacement); err != errAPIKeyInvalid {
		t.Fatal("family refresh survived", err)
	}
	other, err := s.authenticateOAuth(ctx, "res", otherAccess)
	if err != nil || other.ID == key.ID {
		t.Fatal("independent grant affected", err)
	}
	if err = s.RevokeAPIKey(ctx, other.ID); err != nil {
		t.Fatal(err)
	}
	if _, err = s.authenticateOAuth(ctx, "res", otherAccess); err != errAPIKeyInvalid {
		t.Fatal("revoked access", err)
	}
	if _, _, err = rotate(otherRefresh); err != errAPIKeyInvalid {
		t.Fatal("revoked refresh", err)
	}
	keys, err := s.APIKeys(ctx)
	if err != nil || len(keys) != 2 || keys[0].RevokedAt.IsZero() || keys[1].RevokedAt.IsZero() {
		t.Fatal("revocation audit", err)
	}
}

func TestOAuthStorePruning(t *testing.T) {
	ctx, s := t.Context(), testStore(t)
	id, err := s.registerOAuthClient(ctx, "res", "active", []string{"cb"})
	if err != nil {
		t.Fatal(err)
	}
	code, err := s.issueOAuthCode(ctx, "res", id, "cb", "challenge")
	if err != nil {
		t.Fatal(err)
	}
	// Fill the anonymous registration budget without thousands of transactions.
	_, err = s.db.Exec(`WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i<1024)
 INSERT INTO oauth_clients SELECT 'client'||i,'res','unused','[]' FROM n`)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.registerOAuthClient(ctx, "res", "new", []string{"cb"}); err != nil {
		t.Fatal(err)
	}
	if _, _, err = s.oauthClient(ctx, "res", "client1"); err != errAPIKeyInvalid {
		t.Fatal("old registration not pruned", err)
	}
	if _, _, err = s.exchangeOAuth(ctx, "res", id, code, "cb", "challenge", ""); err != nil {
		t.Fatal("pending client evicted", err)
	}
	_, err = s.db.Exec(`WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i<1024)
 INSERT INTO oauth_codes SELECT 'code'||i,?,'cb','challenge',unixepoch()+120 FROM n`, id)
	if err != nil {
		t.Fatal(err)
	}
	code, err = s.issueOAuthCode(ctx, "res", id, "cb", "challenge")
	if err != nil {
		t.Fatal(err)
	}
	var count int
	if err = s.db.QueryRow(`SELECT COUNT(*) FROM oauth_codes`).Scan(&count); err != nil || count != 1024 {
		t.Fatal(count, err)
	}
	if _, err = s.db.Exec(`UPDATE oauth_codes SET expires_at=0`); err != nil {
		t.Fatal(err)
	}
	if _, _, err = s.exchangeOAuth(ctx, "res", id, code, "cb", "challenge", ""); err != errAPIKeyInvalid {
		t.Fatal("expired code accepted", err)
	}
}
