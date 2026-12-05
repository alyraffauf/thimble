package cli

import (
	"strings"
	"testing"
)

func TestParseOAuthCallback(t *testing.T) {
	expected := "http://127.0.0.1:43210/callback"

	t.Run("accepts matching callback with state and code", func(t *testing.T) {
		q, err := parseOAuthCallback(expected+"?state=abc&code=xyz&iss=https%3A%2F%2Fpds.example", expected)
		if err != nil {
			t.Fatalf("parseOAuthCallback error = %v", err)
		}
		if q.Get("state") != "abc" || q.Get("code") != "xyz" {
			t.Fatalf("unexpected query: %v", q)
		}
	})

	t.Run("accepts matching callback with state and error", func(t *testing.T) {
		q, err := parseOAuthCallback(expected+"?state=abc&error=access_denied", expected)
		if err != nil {
			t.Fatalf("parseOAuthCallback error = %v", err)
		}
		if q.Get("error") != "access_denied" {
			t.Fatalf("unexpected query: %v", q)
		}
	})

	badCases := []string{
		"https://127.0.0.1:43210/callback?state=a&code=b",
		"http://127.0.0.1:9999/callback?state=a&code=b",
		"http://127.0.0.1:43210/other?state=a&code=b",
		"http://user@127.0.0.1:43210/callback?state=a&code=b",
		expected + "?state=a&code=b#frag",
		expected + "?code=b",
		expected + "?state=a",
	}
	for _, raw := range badCases {
		if _, err := parseOAuthCallback(raw, expected); err == nil {
			t.Errorf("parseOAuthCallback(%q) succeeded, want error", raw)
		}
	}
}

func TestLoginPassword(t *testing.T) {
	pw, ok, err := loginPassword([]string{"bot.example.com"}, false, strings.NewReader(""))
	if err != nil || ok || pw != "" {
		t.Fatalf("no password = (%q, %v, %v), want empty/false/nil", pw, ok, err)
	}

	pw, ok, err = loginPassword([]string{"bot.example.com", "abcd-1234"}, false, strings.NewReader(""))
	if err != nil || !ok || pw != "abcd-1234" {
		t.Fatalf("arg password = (%q, %v, %v)", pw, ok, err)
	}

	pw, ok, err = loginPassword([]string{"bot.example.com"}, true, strings.NewReader("  stdin-secret\n"))
	if err != nil || !ok || pw != "stdin-secret" {
		t.Fatalf("stdin password = (%q, %v, %v)", pw, ok, err)
	}

	if _, _, err := loginPassword([]string{"bot.example.com", "arg"}, true, strings.NewReader("stdin")); err == nil {
		t.Fatal("expected error when both positional password and --password-stdin are provided")
	}

	if _, _, err := loginPassword([]string{"bot.example.com"}, true, strings.NewReader("   \n")); err == nil {
		t.Fatal("expected error on empty stdin password")
	}
}
