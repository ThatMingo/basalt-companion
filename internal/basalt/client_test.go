package basalt

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestDeriveURL(t *testing.T) {
	if got := DeriveURL("", 0); got != "http://127.0.0.1:8080" {
		t.Fatalf("got %q", got)
	}
	if got := DeriveURL("0.0.0.0", 8081); got != "http://127.0.0.1:8081" {
		t.Fatalf("got %q", got)
	}
	if got := DeriveURL("10.0.0.5", 8080); got != "http://10.0.0.5:8080" {
		t.Fatalf("got %q", got)
	}
}

func TestClientHealthModelsAndControls(t *testing.T) {
	keyFile := filepath.Join(t.TempDir(), "api-key")
	if err := os.WriteFile(keyFile, []byte("secret-test-key\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"service": "basalt", "status": "ok", "model": "qwen4", "max_context": 262144,
				"loaded": true, "loading": false, "api_key": true,
			})
			return
		}
		if r.Header.Get("Authorization") != "Bearer secret-test-key" {
			w.WriteHeader(http.StatusUnauthorized)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"message": "unauthorized"}})
			return
		}
		switch r.URL.Path {
		case "/v1/models":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"object": "list",
				"data": []map[string]any{
					{"id": "qwen4", "status": map[string]any{"value": "loaded"}, "context_length": 262144},
				},
			})
		case "/sleep":
			w.WriteHeader(http.StatusNotImplemented)
			_ = json.NewEncoder(w).Encode(map[string]any{"status": "unsupported", "reason": "sleep disabled"})
		case "/v1/trim":
			_ = json.NewEncoder(w).Encode(map[string]any{"status": "trimmed", "freed_mib": 512})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c := &Client{BaseURLFunc: func() string { return srv.URL }, APIKeyFile: keyFile}
	ctx := context.Background()

	h, err := c.Health(ctx)
	if err != nil || !h.Loaded || !h.APIKey || h.Model != "qwen4" {
		t.Fatalf("Health: h=%+v err=%v", h, err)
	}

	models, err := c.Models(ctx)
	if err != nil || len(models) != 1 || models[0].ID != "qwen4" || models[0].Status.Value != "loaded" {
		t.Fatalf("Models: %+v err=%v", models, err)
	}

	if _, err := c.Sleep(ctx, "qwen4"); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("expected ErrUnsupported, got %v", err)
	}

	res, err := c.Trim(ctx)
	if err != nil || res["status"] != "trimmed" {
		t.Fatalf("Trim: res=%+v err=%v", res, err)
	}

	// Missing key returns ErrUnauthorized
	cNoKey := &Client{BaseURLFunc: func() string { return srv.URL }}
	if _, err := cNoKey.Models(ctx); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("expected ErrUnauthorized without key, got %v", err)
	}
}
