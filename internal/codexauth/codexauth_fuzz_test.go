package codexauth

import (
	"encoding/json"
	"strings"
	"testing"
)

func FuzzParseAuthJSON(f *testing.F) {
	jwtWithAcct := makeUnsignedJWT(map[string]any{
		"https://api.openai.com/auth": map[string]any{
			"chatgpt_account_id":      "acct-jwt",
			"chatgpt_account_user_id": "user-jwt",
			"chatgpt_plan_type":       "pro",
		},
		"https://api.openai.com/profile": map[string]any{
			"email": "User@Example.COM",
		},
		"exp": float64(1893456000),
	})

	// Native flat format seeds
	f.Add([]byte(`{"access_token":"tok","refresh_token":"rt","account_id":"acct-1","email":"a@b.c","plan":"plus"}`))
	f.Add([]byte(`{"access_token":"` + jwtWithAcct + `","refresh_token":"rt"}`))
	f.Add([]byte(`{"refresh_token":"only-rt","account_id":"acct-2"}`))

	// Codex CLI nested format seeds
	f.Add([]byte(`{"tokens":{"access_token":"cli-tok","refresh_token":"cli-rt","id_token":"` + jwtWithAcct + `","account_id":"acct-cli"}}`))
	f.Add([]byte(`{"tokens":{"access_token":"` + jwtWithAcct + `"}}`))
	f.Add([]byte(`{"tokens":{"refresh_token":"only-cli-rt","id_token":"` + jwtWithAcct + `"}}`))

	// Invalid / malformed / edge-case seeds
	f.Add([]byte(`{}`))
	f.Add([]byte(`{"access_token":"   ","refresh_token":"  ","account_id":"acct"}`))
	f.Add([]byte(`{"access_token":"tok"}`))
	f.Add([]byte(`{"tokens":null}`))
	f.Add([]byte(`{"tokens":{"access_token":"no-acct"}}`))
	f.Add([]byte(`{"tokens":{"access_token":"","refresh_token":""}}`))
	f.Add([]byte(`not-json`))
	f.Add([]byte(`[]`))
	f.Add([]byte{})

	f.Fuzz(func(t *testing.T, data []byte) {
		creds, format, err := parseAuthJSON(data)
		if err != nil {
			return
		}

		// Postconditions on every successful parse:
		if creds.AccountID == "" {
			t.Fatalf("parseAuthJSON succeeded with empty AccountID: %+v", creds)
		}
		if strings.TrimSpace(creds.AccessToken) == "" && strings.TrimSpace(creds.RefreshToken) == "" {
			t.Fatalf("parseAuthJSON succeeded with neither access_token nor refresh_token: %+v", creds)
		}
		if format != formatThimbleFlat && format != formatCodexCLI {
			t.Fatalf("unexpected credentialFormat %v", format)
		}

		// Round-trip idempotency: marshaling parsed Credentials as flat JSON and
		// re-parsing must always succeed as formatThimbleFlat with identical fields.
		encoded, merr := json.Marshal(creds) //nolint:gosec // fuzz test round-trips Credentials JSON
		if merr != nil {
			t.Fatalf("json.Marshal(parsed): %v", merr)
		}
		reparsed, reformat, rerr := parseAuthJSON(encoded)
		if rerr != nil {
			t.Fatalf("re-parsing marshaled creds failed: %v (raw=%s)", rerr, string(encoded))
		}
		if reformat != formatThimbleFlat {
			t.Fatalf("re-parsed format = %v, want formatThimbleFlat", reformat)
		}
		if reparsed.AccessToken != creds.AccessToken ||
			reparsed.RefreshToken != creds.RefreshToken ||
			reparsed.IDToken != creds.IDToken ||
			reparsed.AccountID != creds.AccountID ||
			reparsed.UserID != creds.UserID ||
			reparsed.Email != creds.Email ||
			reparsed.Plan != creds.Plan ||
			!reparsed.ExpiresAt.Equal(creds.ExpiresAt) {
			t.Fatalf("round-trip mismatch:\n  orig: %+v\nreparse: %+v", creds, reparsed)
		}
	})
}
