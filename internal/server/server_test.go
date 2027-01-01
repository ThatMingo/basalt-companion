package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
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

func writeTestPack(t *testing.T, path, metaJSON string) string {
	t.Helper()
	const headerBytes = 64 << 10
	buf := make([]byte, headerBytes)
	copy(buf[:8], "BASALTMF")
	binary.LittleEndian.PutUint32(buf[8:12], 2)
	binary.LittleEndian.PutUint32(buf[12:16], 1)

	metaBytes := []byte(metaJSON)
	sum := sha256.Sum256(metaBytes)
	copy(buf[64:128], "meta")
	binary.LittleEndian.PutUint64(buf[64+64:64+72], headerBytes)
	binary.LittleEndian.PutUint64(buf[64+72:64+80], uint64(len(metaBytes)))
	copy(buf[64+80:64+112], sum[:])
	buf = append(buf, metaBytes...)
	if err := os.WriteFile(path, buf, 0o644); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(sum[:])[:16]
}

func TestPerModelCacheClearSafetyAndOrphanDelete(t *testing.T) {
	dir := t.TempDir()
	modelsDir := filepath.Join(dir, "models")
	cacheRoot := filepath.Join(dir, "cache")
	_ = os.MkdirAll(modelsDir, 0o755)
	_ = os.MkdirAll(cacheRoot, 0o755)

	packPath := filepath.Join(modelsDir, "DemoModel.basalt")
	hash := writeTestPack(t, packPath, `{"name":"DemoModel"}`)
	cfgPath := filepath.Join(dir, "basalt_config.json")
	_ = os.WriteFile(cfgPath, []byte(`{"version":2,"server":{"host":"127.0.0.1","port":8080},"models":[{"model":"`+packPath+`"}]}`), 0o644)

	// Populate active pack cache (conversations/ + engine.log) and one orphan cache
	packCache := filepath.Join(cacheRoot, hash)
	packConv := filepath.Join(packCache, "conversations")
	packLog := filepath.Join(packCache, "engine.log")
	_ = os.MkdirAll(packConv, 0o755)
	_ = os.WriteFile(filepath.Join(packConv, "conv1.bin"), make([]byte, 8192), 0o644)
	_ = os.WriteFile(packLog, []byte("keep me\n"), 0o644)

	orphanHash := "0123456789abcdef"
	orphanDir := filepath.Join(cacheRoot, orphanHash)
	_ = os.MkdirAll(filepath.Join(orphanDir, "conversations"), 0o755)
	_ = os.WriteFile(filepath.Join(orphanDir, "engine.log"), []byte("orphan log\n"), 0o644)

	var (
		mu          sync.Mutex
		modelStatus = "loaded"
		modelAsleep = false
	)
	fakeBasalt := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		st, asleep := modelStatus, modelAsleep
		mu.Unlock()
		switch r.URL.Path {
		case "/v1/models":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]any{{
					"id":     "DemoModel",
					"asleep": asleep,
					"status": map[string]any{"value": st},
				}},
			})
		case "/v1/cache/clear":
			if st != "loaded" || asleep {
				w.WriteHeader(http.StatusConflict)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"message": "model is not loaded and awake"}})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status":             "ok",
				"conversations":      2,
				"ram_mib":            128,
				"disk_conversations": 3,
				"disk_mib":           1024,
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer fakeBasalt.Close()

	eng := &fakeEngine{state: "active"}
	srv := New(Options{
		Version:     "v0.1.1",
		InstallRoot: dir,
		ConfigPath:  cfgPath,
		ModelsDir:   modelsDir,
		BasaltURL:   fakeBasalt.URL,
		Engine:      eng,
		CacheRoot:   cacheRoot,
		HardwareProbe: func(ctx context.Context, mDir string, extra []string) hardware.Snapshot {
			entries, total := hardware.ScanCacheDirs(ctx, cacheRoot, extra)
			return hardware.Snapshot{
				CollectedAt:     time.Now(),
				CacheEntries:    entries,
				CacheTotalBytes: total,
			}
		},
	})
	h := srv.Handler()

	postDelete := func(key string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/storage/cache/delete", bytes.NewBufferString(`{"hash":"`+key+`"}`))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// 1. Loaded model -> direct disk delete returns 409 Conflict
	if rec := postDelete(hash); rec.Code != http.StatusConflict {
		t.Fatalf("expected 409 for loaded model, got %d %s", rec.Code, rec.Body.String())
	}

	// 1b. Loaded & awake model -> native POST /v1/cache/clear via /api/models/action succeeds
	liveClearReq := httptest.NewRequest(http.MethodPost, "/api/models/action", bytes.NewBufferString(`{"action":"clear_cache"}`))
	liveClearReq.Header.Set("Content-Type", "application/json")
	liveClearRec := httptest.NewRecorder()
	h.ServeHTTP(liveClearRec, liveClearReq)
	if liveClearRec.Code != http.StatusOK {
		t.Fatalf("expected 200 for live clear_cache on loaded model, got %d %s", liveClearRec.Code, liveClearRec.Body.String())
	}
	var liveRes map[string]any
	_ = json.Unmarshal(liveClearRec.Body.Bytes(), &liveRes)
	resultMap, _ := liveRes["result"].(map[string]any)
	if resultMap["disk_mib"] != float64(1024) || resultMap["ram_mib"] != float64(128) {
		t.Fatalf("unexpected live clear_cache result: %+v", liveRes)
	}

	// 2. Loading model -> 409 Conflict
	mu.Lock()
	modelStatus = "loading"
	mu.Unlock()
	if rec := postDelete(hash); rec.Code != http.StatusConflict {
		t.Fatalf("expected 409 for loading model, got %d %s", rec.Code, rec.Body.String())
	}

	// 3. Asleep model -> 409 Conflict (both disk delete and native live clear)
	mu.Lock()
	modelStatus = "loaded"
	modelAsleep = true
	mu.Unlock()
	if rec := postDelete(hash); rec.Code != http.StatusConflict {
		t.Fatalf("expected 409 for asleep model, got %d %s", rec.Code, rec.Body.String())
	}
	asleepClearReq := httptest.NewRequest(http.MethodPost, "/api/models/action", bytes.NewBufferString(`{"action":"clear_cache"}`))
	asleepClearReq.Header.Set("Content-Type", "application/json")
	asleepClearRec := httptest.NewRecorder()
	h.ServeHTTP(asleepClearRec, asleepClearReq)
	if asleepClearRec.Code != http.StatusConflict {
		t.Fatalf("expected 409 for live clear_cache on asleep model, got %d %s", asleepClearRec.Code, asleepClearRec.Body.String())
	}

	// 4. Hardware breakdown reflects active_model=true while loaded/asleep
	hwRec := httptest.NewRecorder()
	h.ServeHTTP(hwRec, httptest.NewRequest(http.MethodGet, "/api/hardware", nil))
	if hwRec.Code != http.StatusOK {
		t.Fatalf("hardware failed: %d", hwRec.Code)
	}
	var hwResp struct {
		CacheBreakdown []struct {
			Key                string `json:"key"`
			ConversationsBytes uint64 `json:"conversations_bytes"`
			ActiveModel        bool   `json:"active_model"`
			Clearable          bool   `json:"clearable"`
		} `json:"cache_breakdown"`
	}
	_ = json.Unmarshal(hwRec.Body.Bytes(), &hwResp)
	for _, cb := range hwResp.CacheBreakdown {
		if cb.Key == hash {
			if !cb.ActiveModel || cb.Clearable || cb.ConversationsBytes != 8192 {
				t.Fatalf("unexpected active breakdown entry: %+v", cb)
			}
		}
	}

	// 5. Unloaded model -> 200 OK, removes conversations/ only and keeps engine.log
	mu.Lock()
	modelStatus = "unloaded"
	modelAsleep = false
	mu.Unlock()
	rec := postDelete(hash)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for unloaded model, got %d %s", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(packConv); !os.IsNotExist(err) {
		t.Fatal("expected conversations/ removed for unloaded model")
	}
	if _, err := os.Stat(packLog); err != nil {
		t.Fatalf("expected engine.log preserved for active pack, got: %v", err)
	}

	// 6. Orphan cache -> 200 OK, removes full directory
	rec = postDelete(orphanHash)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for orphan cache, got %d %s", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(orphanDir); !os.IsNotExist(err) {
		t.Fatal("expected orphan dir fully removed")
	}

	// 7. Active engine but Basalt-Ada unreachable -> fail closed with 409
	_ = os.MkdirAll(packConv, 0o755)
	fakeBasalt.Close()
	if rec := postDelete(hash); rec.Code != http.StatusConflict {
		t.Fatalf("expected 409 fail-closed when engine active & unreachable, got %d %s", rec.Code, rec.Body.String())
	}

	// 8. Stopped engine and Basalt-Ada unreachable -> 200 OK
	eng.state = "inactive"
	if rec := postDelete(hash); rec.Code != http.StatusOK {
		t.Fatalf("expected 200 when engine inactive, got %d %s", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(packConv); !os.IsNotExist(err) {
		t.Fatal("expected conversations/ removed when engine inactive")
	}
}
