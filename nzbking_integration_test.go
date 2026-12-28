package main

import (
	"fmt"
	"net/url"
	"os"
	"strings"
	"testing"

	"github.com/Tensai75/nzbparser"
)

// TestNZBKingLiveIntegration checks the real NZBKing sign-in, result parsing
// and NZB download flow. It is opt-in because it needs a real account and
// network access; it does not run as part of the credential-free test suite.
func TestNZBKingLiveIntegration(t *testing.T) {
	username := strings.TrimSpace(os.Getenv("NZBKING_TEST_USERNAME"))
	password := os.Getenv("NZBKING_TEST_PASSWORD")
	if username == "" || password == "" {
		t.Skip("set NZBKING_TEST_USERNAME and NZBKING_TEST_PASSWORD to run the live NZBKing integration test")
	}

	setupNZBKingTest(t)
	conf.Nzbking.Username = username
	conf.Nzbking.Password = password

	sanitize := func(err error) error {
		if err == nil {
			return nil
		}
		sanitized := strings.NewReplacer(username, "<username>", password, "<password>").Replace(err.Error())
		return fmt.Errorf("%s", sanitized)
	}

	engine := searchEngines["nzbking"]
	baseURL, err := nzbKingBaseURL(engine.searchURL)
	if err != nil {
		t.Fatalf("cannot derive NZBKing base URL: %v", err)
	}
	searchURL := fmt.Sprintf(
		engine.searchURL,
		url.QueryEscape(`"Big Buck Bunny 1080p part nzb" "BBB"`),
	) + "&gr=alt.binaries.test&from=2024-09-19&to=2024-09-19"
	body, err := getNZBKingAuthenticated(&sharedNZBKingSession, baseURL, searchURL, username, password)
	if err != nil {
		t.Fatalf("authenticated NZBKing search failed: %v", sanitize(err))
	}

	resultID, err := extractNZBKingResultID(string(body))
	if err != nil {
		t.Fatalf("authenticated NZBKing result extraction failed: %v", err)
	}
	const expectedResultID = "6742f6ae3a65439434dbce4d"
	if resultID != expectedResultID {
		t.Fatalf("NZBKing result ID = %q, want stable result %q", resultID, expectedResultID)
	}

	downloadURL := fmt.Sprintf(engine.downloadURL, url.PathEscape(resultID))
	body, err = getNZBKingAuthenticated(&sharedNZBKingSession, baseURL, downloadURL, username, password)
	if err != nil {
		t.Fatalf("authenticated NZB download failed: %v", sanitize(err))
	}
	nzb, err := nzbparser.ParseString(string(body))
	if err != nil {
		t.Fatalf("downloaded NZB did not parse: %v", err)
	}
	if nzb == nil || nzb.Files.Len() == 0 || nzb.Segments == 0 {
		t.Fatal("downloaded NZB is empty")
	}
	t.Logf("live NZBKing search returned a valid NZB with %d files and %d segments", nzb.Files.Len(), nzb.Segments)
}
