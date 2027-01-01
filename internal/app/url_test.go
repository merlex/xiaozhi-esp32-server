package app

import (
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
)

func TestSettingsRejectURLCredentialsInPatchAndDraft(t *testing.T) {
	dir := t.TempDir()
	a, err := New(writeSettingsTestConfig(t, dir, filepath.Join(dir, "settings.yaml"), ""))
	if err != nil {
		t.Fatal(err)
	}
	defer a.shutdown()
	revision := a.loaded.Revision
	for _, rawURL := range []string{
		"https://user:private-password@example.com/mcp",
		"https://user:private-password@example.com:bad/mcp",
	} {
		patch := []byte(fmt.Sprintf(`{"expected_revision":%q,"mcp":{"servers":[{"op":"create","name":"test","url":%q}]}}`, revision, rawURL))
		for _, apply := range []func() (any, int){
			func() (any, int) { return a.ValidateSettings(t.Context(), patch) },
			func() (any, int) { return a.PatchSettings(t.Context(), patch) },
		} {
			resp, code := apply()
			if code != http.StatusBadRequest {
				t.Fatalf("credentials patch accepted: %d %+v", code, resp)
			}
			assertNoURLPassword(t, resp)
		}
		for _, kind := range []string{"mcp", "news", "radio", "search"} {
			body := []byte(fmt.Sprintf(`{"type":%q,"url":%q,"base_url":%q,"provider":"tavily","api_key":{"action":"set","value":"draft-key"}}`, kind, rawURL, rawURL))
			resp, code := a.TestSetting(t.Context(), body)
			if code != http.StatusOK {
				t.Fatalf("draft response code=%d: %+v", code, resp)
			}
			encoded, _ := json.Marshal(resp)
			if !strings.Contains(string(encoded), `"ok":false`) {
				t.Fatalf("credentials draft accepted: %s", encoded)
			}
			assertNoURLPassword(t, resp)
		}
	}
	if a.loaded.Revision != revision {
		t.Fatal("rejected credentials changed settings")
	}
	assertNoURLPassword(t, a.GetSettings())
}

func assertNoURLPassword(t *testing.T, value any) {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "private-password") {
		t.Fatalf("password leaked in response: %s", raw)
	}
}
