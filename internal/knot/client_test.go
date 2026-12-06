package knot_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/alyraffauf/thimble/internal/knot"
	"github.com/alyraffauf/thimble/internal/lex"
)

func TestKnotNewSecurityGuards(t *testing.T) {
	if _, err := knot.New("https://knot.example.com", "", knot.Options{}); err == nil {
		t.Fatal("expected error for empty bearer token")
	}
	if _, err := knot.New("http://knot.example.com", "tok", knot.Options{}); err == nil {
		t.Fatal("expected error for plain HTTP remote knot")
	}
	if _, err := knot.New("http://knot.example.com", "tok", knot.Options{AllowInsecureLoopback: true}); err == nil {
		t.Fatal("expected error for plain HTTP non-loopback knot even with AllowInsecureLoopback")
	}
	if _, err := knot.New("http://127.0.0.1:8080", "tok", knot.Options{}); err == nil {
		t.Fatal("expected error for plain HTTP loopback knot without AllowInsecureLoopback")
	}
	if _, err := knot.New("http://127.0.0.1:8080", "tok", knot.Options{AllowInsecureLoopback: true}); err != nil {
		t.Fatalf("expected loopback HTTP allowed with opt-in, got %v", err)
	}
	if _, err := knot.New("https://user:pass@knot.example.com", "tok", knot.Options{}); err == nil {
		t.Fatal("expected error for knot URL containing credentials")
	}
}

func TestKnotDisablesRedirectsOnAuthenticatedWrites(t *testing.T) {
	targetHit := false
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		targetHit = true
		w.WriteHeader(http.StatusOK)
	}))
	defer target.Close()

	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/xrpc/com.atproto.repo.createRecord", http.StatusTemporaryRedirect)
	}))
	defer redirector.Close()

	cli, err := knot.New(redirector.URL, "secret-jwt", knot.Options{
		HTTPClient:            redirector.Client(),
		AllowInsecureLoopback: true,
	})
	if err != nil {
		t.Fatalf("knot.New: %v", err)
	}

	var out knot.Receipt
	if err := cli.Procedure(context.Background(), "com.atproto.repo.createRecord", map[string]any{"x": 1}, &out); err == nil {
		t.Fatal("expected redirect to be rejected")
	}
	if targetHit {
		t.Fatal("redirect target was contacted; bearer token would have leaked")
	}
}

func TestDescribeKnotNotSupportedAndCapabilities(t *testing.T) {
	mux := http.NewServeMux()
	mode := "supported"
	mux.HandleFunc("/xrpc/org.tangled.knot.describeKnot", func(w http.ResponseWriter, _ *http.Request) {
		switch mode {
		case "supported":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"did":          "did:web:knot.example.com",
				"capabilities": []string{knot.CapabilitySocialWrites},
			})
		case "unsupported":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":"XRPCNotSupported","message":"not implemented"}`))
		}
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	cli, err := knot.NewPublic(srv.URL, knot.Options{
		HTTPClient:            srv.Client(),
		AllowInsecureLoopback: true,
	})
	if err != nil {
		t.Fatalf("knot.NewPublic: %v", err)
	}

	desc, err := cli.DescribeKnot(context.Background())
	if err != nil {
		t.Fatalf("DescribeKnot(supported): %v", err)
	}
	if !desc.SupportsSocialWrites() {
		t.Fatalf("expected SupportsSocialWrites=true, got %+v", desc)
	}

	mode = "unsupported"
	if _, err := cli.DescribeKnot(context.Background()); !errors.Is(err, knot.ErrDescribeNotSupported) {
		t.Fatalf("DescribeKnot(unsupported) err = %v, want ErrDescribeNotSupported", err)
	}
}

func TestGetRecordVerifiesReturnedURIAndBoundsBody(t *testing.T) {
	const (
		repoDID = "did:plc:repo11111111111111111111"
		rkey    = "3lf4comm12345"
		cid     = "bafyreihdwdcefgh4dqkjv67uzcmw7ojee6xedzdetojuzjevtenxquvyku"
	)

	var returnedURI string
	var hugeBody bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if hugeBody {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"uri":   "at://" + repoDID + "/" + lex.CollectionComment + "/" + rkey,
				"cid":   cid,
				"value": map[string]any{"pad": strings.Repeat("x", 4096)},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"uri":   returnedURI,
			"cid":   cid,
			"value": map[string]any{"ok": true},
		})
	}))
	defer srv.Close()

	cli, err := knot.NewPublic(srv.URL, knot.Options{
		HTTPClient:            srv.Client(),
		MaxResponseBytes:      512,
		AllowInsecureLoopback: true,
	})
	if err != nil {
		t.Fatalf("knot.NewPublic: %v", err)
	}

	// Matching URI succeeds.
	returnedURI = "at://" + repoDID + "/" + lex.CollectionComment + "/" + rkey
	rec, err := cli.GetRecord(context.Background(), repoDID, lex.CollectionComment, rkey)
	if err != nil {
		t.Fatalf("GetRecord(matching): %v", err)
	}
	if rec.URI != returnedURI || rec.CID != cid {
		t.Fatalf("unexpected record: %+v", rec)
	}

	// Mismatched URI is rejected.
	returnedURI = "at://" + repoDID + "/" + lex.CollectionComment + "/otherkey"
	if _, err := cli.GetRecord(context.Background(), repoDID, lex.CollectionComment, rkey); err == nil {
		t.Fatal("expected mismatched record URI to fail")
	}

	// Oversized response body is rejected.
	hugeBody = true
	if _, err := cli.GetRecord(context.Background(), repoDID, lex.CollectionComment, rkey); !errors.Is(err, knot.ErrResponseTooLarge) {
		t.Fatalf("oversized GetRecord err = %v, want ErrResponseTooLarge", err)
	}
}

func TestValidateReceipt(t *testing.T) {
	const (
		repoDID = "did:plc:repo11111111111111111111"
		rkey    = "3lf4comm12345"
		cid     = "bafyreihdwdcefgh4dqkjv67uzcmw7ojee6xedzdetojuzjevtenxquvyku"
	)
	good := knot.Receipt{
		URI: "at://" + repoDID + "/" + lex.CollectionComment + "/" + rkey,
		CID: cid,
	}
	if err := knot.ValidateReceipt(good, repoDID, lex.CollectionComment, rkey); err != nil {
		t.Fatalf("ValidateReceipt(good): %v", err)
	}
	if err := knot.ValidateReceipt(good, repoDID, lex.CollectionComment, "different"); err == nil {
		t.Fatal("expected mismatched expectedRkey to fail")
	}
}
