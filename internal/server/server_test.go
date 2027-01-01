package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ThatMingo/basalt-companion/internal/engine"
	"github.com/ThatMingo/basalt-companion/internal/hardware"
	"github.com/ThatMingo/basalt-companion/internal/releases"
)

type fakeEngine struct {
	state string
}

func (f *fakeEngine) Status(context.Context) engine.State {
	return engine.State{Scope: "systemd-system", Unit: "basalt.service", Active: f.state}
}
func (f *fakeEngine) Start(context.Context) error   { f.state = "active"; return nil }
func (f *fakeEngine) Stop(context.Context) error    { f.state = "inactive"; return nil }
func (f *fakeEngine) Restart(context.Context) error { f.state = "active"; return nil }
func (f *fakeEngine) StreamLogs(ctx context.Context, _ int, emit func(string)) error {
	emit("test log line")
	<-ctx.Done()
	return nil
}

func TestDirectOverviewEngineAndVersionDelete(t *testing.T) {
	dir := t.TempDir()
	modelsDir := filepath.Join(dir, "models")
	_ = os.MkdirAll(modelsDir, 0o755)
	cfgPath := filepath.Join(dir, "basalt_config.json")
	_ = os.WriteFile(cfgPath, []byte(`{"version":2,"server":{"host":"127.0.0.1","port":8080},"engine":{"answer-room":0},"models":[]}`), 0o644)

	activeDir := filepath.Join(dir, "basalt-v0.12.0-ada.3-linux-x64")
	oldDir := filepath.Join(dir, "basalt-v0.12.0-ada.2-linux-x64")
	for _, d := range []string{activeDir, oldDir} {
		_ = os.MkdirAll(filepath.Join(d, "bin"), 0o755)
		_ = os.WriteFile(filepath.Join(d, "bin", "basalt"), []byte("#!/bin/sh\necho v0.12.0\n"), 0o755)
	}
	_ = releases.FlipCurrentSymlink(dir, activeDir)

	hwCalled := false
	srv := New(Options{
		Version:     "v0.1.0",
		InstallRoot: dir,
		ConfigPath:  cfgPath,
		ModelsDir:   modelsDir,
		StateDir:    filepath.Join(dir, "state"),
		BasaltURL:   "http://127.0.0.1:1",
		Engine:      &fakeEngine{state: "active"},
		CacheRoot:   filepath.Join(dir, "cache"),
		HardwareProbe: func(ctx context.Context, _ string, _ []string) hardware.Snapshot {
			hwCalled = true
			time.Sleep(350 * time.Millisecond)
			return hardware.Snapshot{CollectedAt: time.Now()}
		},
	})
	h := srv.Handler()

	// Overview works directly with no auth and never invokes slow HardwareProbe
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/overview", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("overview failed: %d %s", rec.Code, rec.Body.String())
	}
	if hwCalled {
		t.Fatal("overview should not invoke slow HardwareProbe")
	}

	// Direct engine stop works without 2-step preview token
	stopReq := httptest.NewRequest(http.MethodPost, "/api/engine/action", bytes.NewBufferString(`{"action":"stop"}`))
	stopReq.Header.Set("Content-Type", "application/json")
	stopRec := httptest.NewRecorder()
	h.ServeHTTP(stopRec, stopReq)
	if stopRec.Code != http.StatusOK {
		t.Fatalf("engine stop failed: %d %s", stopRec.Code, stopRec.Body.String())
	}

	// Delete active version refused (409)
	delActive := httptest.NewRequest(http.MethodPost, "/api/releases/delete", bytes.NewBufferString(`{"tag":"v0.12.0-ada.3"}`))
	delActive.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, delActive)
	if rec.Code != http.StatusConflict {
		t.Fatalf("expected 409 for active version, got %d %s", rec.Code, rec.Body.String())
	}

	// Delete old version succeeds directly
	delOld := httptest.NewRequest(http.MethodPost, "/api/releases/delete", bytes.NewBufferString(`{"tag":"v0.12.0-ada.2"}`))
	delOld.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, delOld)
	if rec.Code != http.StatusOK {
		t.Fatalf("delete old version failed: %d %s", rec.Code, rec.Body.String())
	}
	var res map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &res)
	if res["ok"] != true {
		t.Fatalf("unexpected response: %+v", res)
	}
	if _, err := os.Stat(oldDir); !os.IsNotExist(err) {
		t.Fatal("expected old version directory removed")
	}
}
