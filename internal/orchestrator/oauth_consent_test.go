package orchestrator

import (
	"bytes"
	"os"
	"strings"
	"testing"
)

func TestOAuthConsentFixture(t *testing.T) {
	var page bytes.Buffer
	uri := "https://example.test/" + strings.Repeat("a", 100) + "?x=1&y=%2F"
	if err := oauthConsentPage("Client <script>", uri, "fixture", "Try again <script>").Render(t.Context(), &page); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(page.String(), "<script") || strings.Contains(page.String(), "action=") {
		t.Fatal("expected escaped text and a native same-URL form")
	}
	if path := os.Getenv("JAWA_OAUTH_HTML"); path != "" {
		if err := os.WriteFile(path, page.Bytes(), 0600); err != nil {
			t.Fatal(err)
		}
	}
}
