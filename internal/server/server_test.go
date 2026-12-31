package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ThatMingo/basalt-companion/internal/auth"
	"github.com/ThatMingo/basalt-companion/internal/engine"
	"github.com/ThatMingo/basalt-companion/internal/hardware"
	"github.com/ThatMingo/basalt-companion/internal/releases"
)

type fakeAdapter struct {
	state string
}

func (f *fakeAdapter) Name() string                       { return "fake" }
func (f *fakeAdapter) Status(context.Context) engine.State { return engine.State{Adapter: "fake", Active: f.state} }
func (f *fakeAdapter) Start(context.Context) error        { f.state = "active"; return nil }
func (f *fakeAdapter) Stop(context.Context) error         { f.state = "inactive"; return nil }
func (f *fakeAdapter) Restart(context.Context) error      { f.state = "active"; return nil }
func (f *fakeAdapter) StreamLogs(ctx context.Context, _ int, emit func(string)) error {
	emit("test log line")
	<-ctx.Done()
	return nil
}

func TestSplitOverviewIsFastAndHardwareIsIndependent(t *testing.T) {
	dir := t.TempDir()
	modelsDir := filepath.Join(dir, "models")
	_ = os.MkdirAll(modelsDir, 0o755)
	cfgPath := filepath.Join(dir, "basalt_config.json")
	_ = os.WriteFile(cfgPath, []byte(`{"version":2,"server":{"host":"127.0.0.1","port":8080},"engine":{"answer-room":0},"models":[]}`), 0o644)

	hash, err := auth.HashPassword("test-password-12345")
	if err != nil {
		t.Fatal(err)
	}

	// Simulate slow hardware probe (400ms) while overview must remain fast (<100ms)
	srv := New(Options{
		Auth:        auth.NewStore(hash),
		InstallRoot: dir,
		ConfigPath:  cfgPath,
		ModelsDir:   modelsDir,
		StateDir:    filepath.Join(dir, "state"),
		BasaltURL:   "http://127.0.0.1:1", // unreachable fast fail
		Adapter:     &fakeAdapter{state: "inactive"},
		CacheRoot:   filepath.Join(dir, "cache"),
		HardwareProbe: func(ctx context.Context, _ string, _ []string) hardware.Snapshot {
			time.Sleep(350 * time.Millisecond)
			return hardware.Snapshot{CollectedAt: time.Now()}
		},
	})
	handler := srv.Handler()

	// Login
	form := url.Values{"password": {"test-password-12345"}}
	req := httptest.NewRequest(http.MethodPost, "/api/login", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("X-Companion", "1")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("login failed: %d %s", rec.Code, rec.Body.String())
	}
	cookie := rec.Result().Cookies()[0]

	// Overview must not invoke HardwareProbe and must be fast
	start := time.Now()
	ovReq := httptest.NewRequest(http.MethodGet, "/api/overview", nil)
	ovReq.Header.Set("X-Companion", "1")
	ovReq.AddCookie(cookie)
	ovRec := httptest.NewRecorder()
	handler.ServeHTTP(ovRec, ovReq)
	elapsed := time.Since(start)
	if ovRec.Code != http.StatusOK {
		t.Fatalf("overview failed: %d %s", ovRec.Code, ovRec.Body.String())
	}
	if elapsed > 200*time.Millisecond {
		t.Fatalf("overview took too long (%v); slow hardware probe leaked into overview", elapsed)
	}

	var ov map[string]any
	if err := json.Unmarshal(ovRec.Body.Bytes(), &ov); err != nil {
		t.Fatal(err)
	}
	cfgObj := ov["config"].(map[string]any)
	if cfgObj["lossy"] != nil {
		if arr, ok := cfgObj["lossy"].([]any); ok && len(arr) > 0 {
			t.Fatalf("expected 0 lossy flags for answer-room:0, got %v", arr)
		}
	}

	// Stop engine requires 2-step confirmation token
	stopReq := httptest.NewRequest(http.MethodPost, "/api/engine/action", bytes.NewBufferString(`{"action":"stop"}`))
	stopReq.Header.Set("Content-Type", "application/json")
	stopReq.Header.Set("X-Companion", "1")
	stopReq.AddCookie(cookie)
	stopRec := httptest.NewRecorder()
	handler.ServeHTTP(stopRec, stopReq)
	if stopRec.Code != http.StatusOK {
		t.Fatalf("stop preview failed: %d", stopRec.Code)
	}
	var preview struct {
		Token string `json:"token"`
	}
	_ = json.Unmarshal(stopRec.Body.Bytes(), &preview)
	if preview.Token == "" {
		t.Fatal("expected confirmation token for engine stop")
	}
}

func TestDeleteOldVersionPreviewAndConfirm(t *testing.T) {
	dir := t.TempDir()
	activeDir := filepath.Join(dir, "basalt-v0.12.0-ada.3-linux-x64")
	oldDir := filepath.Join(dir, "basalt-v0.12.0-ada.2-linux-x64")
	for _, d := range []string{activeDir, oldDir} {
		_ = os.MkdirAll(filepath.Join(d, "bin"), 0o755)
		_ = os.WriteFile(filepath.Join(d, "bin", "basalt"), []byte("#!/bin/sh\necho v0.12.0\n"), 0o755)
	}
	leftoverTar := filepath.Join(dir, "basalt-v0.12.0-ada.2-linux-x64.tar.gz")
	_ = os.WriteFile(leftoverTar, make([]byte, 256), 0o644)
	if err := releases.FlipCurrentSymlink(dir, activeDir); err != nil {
		t.Fatal(err)
	}

	hash, err := auth.HashPassword("test-password-12345")
	if err != nil {
		t.Fatal(err)
	}
	srv := New(Options{
		Auth:        auth.NewStore(hash),
		InstallRoot: dir,
		ConfigPath:  filepath.Join(dir, "basalt_config.json"),
		StateDir:    filepath.Join(dir, "state"),
		BasaltURL:   "http://127.0.0.1:1",
		Adapter:     &fakeAdapter{state: "inactive"},
	})
	handler := srv.Handler()

	// Login
	form := url.Values{"password": {"test-password-12345"}}
	req := httptest.NewRequest(http.MethodPost, "/api/login", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("X-Companion", "1")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	cookie := rec.Result().Cookies()[0]

	postJSON := func(path, payload string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, path, bytes.NewBufferString(payload))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-Companion", "1")
		r.AddCookie(cookie)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w
	}

	// Refuses active current version (409)
	if w := postJSON("/api/releases/delete/preview", `{"tag":"v0.12.0-ada.3"}`); w.Code != http.StatusConflict {
		t.Fatalf("expected 409 for active version, got %d %s", w.Code, w.Body.String())
	}

	// Refuses path traversal (400)
	if w := postJSON("/api/releases/delete/preview", `{"tag":"../escape"}`); w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for path traversal, got %d %s", w.Code, w.Body.String())
	}

	// Preview old version returns exact paths + token
	w := postJSON("/api/releases/delete/preview", `{"tag":"v0.12.0-ada.2"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 preview, got %d %s", w.Code, w.Body.String())
	}
	var prev struct {
		Token string   `json:"token"`
		Paths []string `json:"paths"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &prev)
	if prev.Token == "" || len(prev.Paths) != 2 {
		t.Fatalf("unexpected preview: %+v", prev)
	}

	// Confirm deletes both directory and leftover tarball
	cw := postJSON("/api/confirm", `{"token":"`+prev.Token+`"}`)
	if cw.Code != http.StatusOK {
		t.Fatalf("expected 200 confirm, got %d %s", cw.Code, cw.Body.String())
	}
	if _, err := os.Stat(oldDir); !os.IsNotExist(err) {
		t.Fatal("expected old version directory deleted")
	}
	if _, err := os.Stat(leftoverTar); !os.IsNotExist(err) {
		t.Fatal("expected leftover tarball deleted")
	}
	if _, err := os.Stat(activeDir); err != nil {
		t.Fatalf("active version must remain untouched: %v", err)
	}
}
