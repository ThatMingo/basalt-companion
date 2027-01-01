package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ThatMingo/basalt-companion/internal/basalt"
	"github.com/ThatMingo/basalt-companion/internal/config"
	"github.com/ThatMingo/basalt-companion/internal/engine"
	"github.com/ThatMingo/basalt-companion/internal/hardware"
	"github.com/ThatMingo/basalt-companion/internal/jobs"
	"github.com/ThatMingo/basalt-companion/internal/pack"
	"github.com/ThatMingo/basalt-companion/internal/releases"
	"github.com/ThatMingo/basalt-companion/internal/selfupdate"
	"github.com/ThatMingo/basalt-companion/internal/studio"
	"github.com/ThatMingo/basalt-companion/internal/web"
)

// Options configures the Companion HTTP server.
type Options struct {
	Version       string
	InstallRoot   string
	ConfigPath    string
	ModelsDir     string
	StateDir      string
	BasaltURL     string
	APIKeyFile    string
	Engine        engine.Controller
	Releases      *releases.Manager
	SelfUpdate    *selfupdate.Updater
	Jobs          *jobs.Manager
	CacheRoot     string
	HFApiBase     string
	HardwareProbe func(ctx context.Context, modelsDir string, extraCacheDirs []string) hardware.Snapshot
}

// Server serves the embedded UI and direct LAN REST API.
type Server struct {
	opts   Options
	basalt *basalt.Client
}

func New(opts Options) *Server {
	if opts.Version == "" {
		opts.Version = "dev"
	}
	if opts.Jobs == nil {
		opts.Jobs = jobs.NewManager()
	}
	if opts.Releases == nil {
		opts.Releases = releases.NewManager(opts.InstallRoot, opts.ConfigPath)
	}
	if opts.SelfUpdate == nil {
		opts.SelfUpdate = selfupdate.New(opts.Version)
	}
	if opts.CacheRoot == "" {
		opts.CacheRoot = hardware.DefaultCacheRoot()
	}
	if opts.HardwareProbe == nil {
		opts.HardwareProbe = hardware.Probe
	}
	s := &Server{opts: opts}
	s.basalt = basalt.NewClient(s.resolvedBasaltURL, opts.APIKeyFile)
	return s
}

func (s *Server) resolvedBasaltURL() string {
	if strings.TrimSpace(s.opts.BasaltURL) != "" {
		return strings.TrimSpace(s.opts.BasaltURL)
	}
	if doc, _, err := config.Load(s.opts.ConfigPath); err == nil {
		host, port := config.ServerEndpoint(doc)
		return basalt.DeriveURL(host, port)
	}
	return "http://127.0.0.1:8080"
}

func (s *Server) resolvedModelsDir(doc map[string]any) string {
	if strings.TrimSpace(s.opts.ModelsDir) != "" {
		return filepath.Clean(s.opts.ModelsDir)
	}
	return config.InferModelsDir(doc, s.opts.ConfigPath, s.opts.InstallRoot)
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.Handle("GET /", web.Handler())

	// Overview & Hardware
	mux.HandleFunc("GET /api/overview", s.handleOverview)
	mux.HandleFunc("GET /api/hardware", s.handleHardware)

	// Engine lifecycle & live logs (native EventSource SSE)
	mux.HandleFunc("POST /api/engine/action", s.handleEngineAction)
	mux.HandleFunc("GET /api/logs/stream", s.handleLogsStream)

	// Models & storage
	mux.HandleFunc("POST /api/models/action", s.handleModelAction)
	mux.HandleFunc("POST /api/models/delete", s.handleDeleteModel)
	mux.HandleFunc("POST /api/storage/cache/delete", s.handleDeleteCache)

	// Config v2 editor & preflight
	mux.HandleFunc("GET /api/config", s.handleGetConfig)
	mux.HandleFunc("POST /api/config/validate", s.handleValidateConfig)
	mux.HandleFunc("POST /api/config/save", s.handleSaveConfig)
	mux.HandleFunc("POST /api/config/restore", s.handleRestoreConfig)
	mux.HandleFunc("POST /api/config/add-model", s.handleAddModelToConfig)

	// Download & Pack Studio
	mux.HandleFunc("GET /api/studio/hf/files", s.handleStudioHFFiles)
	mux.HandleFunc("POST /api/studio/hf/download", s.handleStudioHFDownload)
	mux.HandleFunc("POST /api/studio/repo/sync", s.handleStudioRepoSync)
	mux.HandleFunc("GET /api/studio/ggufs", s.handleStudioGGUFs)
	mux.HandleFunc("POST /api/studio/convert/dry-run", s.handleStudioConvertDryRun)
	mux.HandleFunc("POST /api/studio/convert/start", s.handleStudioConvertStart)

	// Basalt-Ada Version Manager
	mux.HandleFunc("GET /api/releases", s.handleGetReleases)
	mux.HandleFunc("POST /api/releases/check", s.handleCheckReleases)
	mux.HandleFunc("POST /api/releases/install", s.handleInstallRelease)
	mux.HandleFunc("POST /api/releases/rollback", s.handleRollbackRelease)
	mux.HandleFunc("POST /api/releases/delete", s.handleDeleteRelease)

	// Companion Self-Update
	mux.HandleFunc("GET /api/companion/update", s.handleGetCompanionUpdate)
	mux.HandleFunc("POST /api/companion/update/check", s.handleCheckCompanionUpdate)
	mux.HandleFunc("POST /api/companion/update/apply", s.handleApplyCompanionUpdate)

	// Detached Background Jobs
	mux.HandleFunc("GET /api/jobs", s.handleListJobs)
	mux.HandleFunc("GET /api/jobs/{id}", s.handleGetJob)
	mux.HandleFunc("GET /api/jobs/{id}/events", s.handleJobEvents)
	mux.HandleFunc("POST /api/jobs/{id}/cancel", s.handleCancelJob)

	// 1-line stdlib CSRF guard (invisible to same-origin browser requests; stops cross-origin POSTs from random tabs).
	safe := http.NewCrossOriginProtection().Handler(mux)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/") {
			w.Header().Set("Cache-Control", "no-store")
		}
		r.Body = http.MaxBytesReader(w, r.Body, 2<<20)
		safe.ServeHTTP(w, r)
	})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}

func decodeJSON(r *http.Request, dst any) error {
	if err := json.NewDecoder(r.Body).Decode(dst); err != nil {
		return errors.New("invalid JSON request body")
	}
	return nil
}

// PackView merges local .basalt pack metadata with config references and live Basalt-Ada state.
type PackView struct {
	pack.Pack
	Configured    bool               `json:"configured"`
	ConfigAliases []string           `json:"config_aliases,omitempty"`
	Live          *basalt.ModelEntry `json:"live,omitempty"`
}

func (s *Server) handleOverview(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	var warnings []string

	doc, _, cfgErr := config.Load(s.opts.ConfigPath)
	cfgExists := cfgErr == nil
	var lossy []config.LossyFlag
	var consoleInfo config.WebConsoleInfo
	refs := map[string][]string{}
	var refPaths []string
	if doc != nil {
		lossy = config.DetectLossyFlags(doc)
		consoleInfo = config.ConsoleInfo(doc)
		refs = config.ReferencedModels(doc, s.opts.ConfigPath)
		for p := range refs {
			refPaths = append(refPaths, p)
		}
	} else {
		consoleInfo = config.WebConsoleInfo{Host: "127.0.0.1", Port: 8080}
		if cfgErr != nil && !os.IsNotExist(cfgErr) {
			warnings = append(warnings, "Config parse error: "+cfgErr.Error())
		}
	}

	modelsDir := s.resolvedModelsDir(doc)
	packs := pack.Scan([]string{modelsDir}, refPaths)

	engState := engine.State{Scope: "systemd", Unit: "basalt.service", Active: "unknown"}
	if s.opts.Engine != nil {
		engState = s.opts.Engine.Status(ctx)
	}
	installState := s.opts.Releases.InspectLocal()

	// Single fast probe: GET /v1/status returns models, load progress, timings, and machine telemetry.
	// Fall back to GET /health when unauthorized or loading with 503.
	var (
		health      *basalt.Health
		v1Status    *basalt.V1Status
		liveModels  []basalt.ModelEntry
		authWarning string
	)

	st, stErr := s.basalt.Status(ctx)
	if stErr == nil && st != nil {
		v1Status = st
		liveModels = st.Models
		if len(liveModels) == 0 {
			if ms, err := s.basalt.Models(ctx); err == nil {
				liveModels = ms
			}
		}
		health = &basalt.Health{
			Service: st.Service,
			Status:  "ok",
			Model:   st.Model,
			Loaded:  st.Loaded,
			Loading: st.Loading,
			APIKey:  s.basalt.HasAPIKeyConfigured(),
		}
		if st.Load != nil {
			health.Percent = st.Load.Percent
			if st.Load.Message != "" {
				msg := st.Load.Message
				health.Message = &msg
			}
		}
	} else {
		h, hErr := s.basalt.Health(ctx)
		if hErr == nil && h != nil {
			health = h
			if errors.Is(stErr, basalt.ErrUnauthorized) || (h.APIKey && !s.basalt.HasAPIKeyConfigured()) {
				authWarning = "Basalt-Ada requires an API key; set -api-key-file (or keep ~/basalt/api-key readable)."
				warnings = append(warnings, authWarning)
			} else if ms, mErr := s.basalt.Models(ctx); mErr == nil {
				liveModels = ms
			}
		} else if engState.Active == "active" {
			warnings = append(warnings, "Engine service is active, but Basalt-Ada HTTP endpoint ("+s.resolvedBasaltURL()+") is not responding yet.")
		}
	}

	liveByID := make(map[string]basalt.ModelEntry, len(liveModels))
	matchedLive := make(map[string]bool)
	for _, lm := range liveModels {
		liveByID[lm.ID] = lm
	}

	views := make([]PackView, 0, len(packs))
	for _, pk := range packs {
		aliases := refs[filepath.Clean(pk.Path)]
		pv := PackView{
			Pack:          pk,
			Configured:    len(aliases) > 0,
			ConfigAliases: aliases,
		}
		candidates := append([]string{}, aliases...)
		candidates = append(candidates, pk.Name, pk.ID)
		for _, cand := range candidates {
			if lm, ok := liveByID[cand]; ok {
				cp := lm
				pv.Live = &cp
				matchedLive[lm.ID] = true
				break
			}
		}
		views = append(views, pv)
	}

	var unmatchedLive []basalt.ModelEntry
	for _, lm := range liveModels {
		if !matchedLive[lm.ID] {
			unmatchedLive = append(unmatchedLive, lm)
		}
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"timestamp": time.Now(),
		"companion": s.opts.SelfUpdate.CachedStatus(),
		"engine":    engState,
		"install":   installState,
		"basalt": map[string]any{
			"url":                s.resolvedBasaltURL(),
			"health":             health,
			"status":             v1Status,
			"api_key_configured": s.basalt.HasAPIKeyConfigured(),
			"auth_warning":       authWarning,
		},
		"console":        consoleInfo,
		"packs":          views,
		"unmatched_live": unmatchedLive,
		"models_dir":     modelsDir,
		"config": map[string]any{
			"path":       s.opts.ConfigPath,
			"exists":     cfgExists,
			"has_backup": config.HasBackup(s.opts.ConfigPath),
			"lossy":      lossy,
			"error":      errString(cfgErr),
		},
		"studio":   studio.GetRepoStatus(s.opts.StateDir, s.opts.InstallRoot),
		"jobs":     s.opts.Jobs.List(),
		"warnings": warnings,
	})
}

func (s *Server) liveModelsForCheck(ctx context.Context) ([]basalt.ModelEntry, error) {
	ms, err := s.basalt.Models(ctx)
	if err == nil {
		return ms, nil
	}
	if st, stErr := s.basalt.Status(ctx); stErr == nil && st != nil {
		return st.Models, nil
	}
	return nil, err
}

func matchLiveModel(pk pack.Pack, refs []string, liveModels []basalt.ModelEntry) *basalt.ModelEntry {
	cands := make([]string, 0, len(refs)+2)
	cands = append(cands, refs...)
	cands = append(cands, pk.Name, pk.ID)
	for i := range liveModels {
		if slices.Contains(cands, liveModels[i].ID) {
			return &liveModels[i]
		}
	}
	return nil
}

func activeModelState(lm *basalt.ModelEntry) (string, bool) {
	if lm == nil {
		return "", false
	}
	if lm.Asleep {
		return "asleep", true
	}
	switch lm.Status.Value {
	case "loaded", "loading", "starting":
		return lm.Status.Value, true
	default:
		return lm.Status.Value, false
	}
}

func (s *Server) handleHardware(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	doc, _, _ := config.Load(s.opts.ConfigPath)
	modelsDir := s.resolvedModelsDir(doc)
	extraCacheDirs := config.CustomCacheDirs(doc)

	snap := s.opts.HardwareProbe(ctx, modelsDir, extraCacheDirs)

	refs := map[string][]string{}
	var refPaths []string
	if doc != nil {
		refs = config.ReferencedModels(doc, s.opts.ConfigPath)
		for p := range refs {
			refPaths = append(refPaths, p)
		}
	}
	packs := pack.Scan([]string{modelsDir}, refPaths)
	packByHash := make(map[string]pack.Pack)
	var modelsTotal uint64
	for _, pk := range packs {
		modelsTotal += uint64(max(pk.TotalBytes, 0))
		if pk.CacheHash != "" {
			packByHash[pk.CacheHash] = pk
		}
	}
	liveModels, _ := s.liveModelsForCheck(ctx)
	defaultDiskBudget, perModelDiskBudget := config.ConversationCacheDiskBudgets(doc, s.opts.ConfigPath)

	type CacheBreakdown struct {
		Key                string `json:"key"`
		Path               string `json:"path"`
		Bytes              uint64 `json:"bytes"`
		ConversationsPath  string `json:"conversations_path,omitempty"`
		ConversationsBytes uint64 `json:"conversations_bytes"`
		BudgetBytes        uint64 `json:"budget_bytes,omitempty"`
		PackName           string `json:"pack_name,omitempty"`
		PackPath           string `json:"pack_path,omitempty"`
		Orphaned           bool   `json:"orphaned"`
		ActiveModel        bool   `json:"active_model,omitempty"`
		ActiveState        string `json:"active_state,omitempty"`
		LiveClearable      bool   `json:"live_clearable,omitempty"`
		Clearable          bool   `json:"clearable"`
		Deletable          bool   `json:"deletable"`
	}
	var breakdown []CacheBreakdown
	for _, ce := range snap.CacheEntries {
		cb := CacheBreakdown{
			Key:                ce.Key,
			Path:               ce.Path,
			Bytes:              ce.Bytes,
			ConversationsBytes: ce.ConversationsBytes,
		}
		if pk, ok := packByHash[ce.Key]; ok {
			cb.PackName = pk.Name
			cb.PackPath = pk.Path
			cb.ConversationsPath = filepath.Join(ce.Path, "conversations")
			budget := defaultDiskBudget
			if override, hasOverride := perModelDiskBudget[filepath.Clean(pk.Path)]; hasOverride {
				budget = override
			}
			cb.BudgetBytes = budget
			if lm := matchLiveModel(pk, refs[filepath.Clean(pk.Path)], liveModels); lm != nil {
				if st, active := activeModelState(lm); active {
					cb.ActiveModel = true
					cb.ActiveState = st
					if st == "loaded" {
						cb.LiveClearable = true
					}
				}
			}
			if !cb.ActiveModel && cb.ConversationsBytes > 0 {
				cb.Clearable = true
				cb.Deletable = true
			}
		} else if !strings.HasPrefix(ce.Key, "custom:") && len(ce.Key) == 16 {
			cb.Orphaned = true
			cb.Clearable = true
			cb.Deletable = true
		}
		breakdown = append(breakdown, cb)
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"collected_at":       snap.CollectedAt,
		"gpus":               snap.GPUs,
		"gpu_error":          snap.GPUError,
		"ram":                snap.RAM,
		"disk":               snap.Disk,
		"models_total_bytes": modelsTotal,
		"cache_total_bytes":  snap.CacheTotalBytes,
		"cache_breakdown":    breakdown,
	})
}

func (s *Server) handleEngineAction(w http.ResponseWriter, r *http.Request) {
	if s.opts.Engine == nil {
		writeErr(w, http.StatusBadRequest, "no engine controller configured")
		return
	}
	var body struct {
		Action string `json:"action"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	var err error
	switch body.Action {
	case "start":
		err = s.opts.Engine.Start(r.Context())
	case "stop":
		err = s.opts.Engine.Stop(r.Context())
	case "restart":
		err = s.opts.Engine.Restart(r.Context())
	default:
		writeErr(w, http.StatusBadRequest, "unknown engine action")
		return
	}
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "action": body.Action})
}

func (s *Server) handleLogsStream(w http.ResponseWriter, r *http.Request) {
	if s.opts.Engine == nil {
		writeErr(w, http.StatusBadRequest, "no engine controller configured")
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeErr(w, http.StatusInternalServerError, "streaming unsupported")
		return
	}
	tail := 150
	if q := r.URL.Query().Get("tail"); q != "" {
		if n, err := strconv.Atoi(q); err == nil && n > 0 && n <= 1000 {
			tail = n
		}
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	err := s.opts.Engine.StreamLogs(r.Context(), tail, func(line string) {
		b, _ := json.Marshal(map[string]string{"line": line})
		fmt.Fprintf(w, "data: %s\n\n", b)
		flusher.Flush()
	})
	if err != nil && r.Context().Err() == nil {
		b, _ := json.Marshal(map[string]string{"error": err.Error()})
		fmt.Fprintf(w, "data: %s\n\n", b)
		flusher.Flush()
	}
}

func (s *Server) handleModelAction(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Action string `json:"action"`
		Model  string `json:"model"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	ctx := r.Context()
	var (
		res map[string]any
		err error
	)
	switch body.Action {
	case "load":
		res, err = s.basalt.Load(ctx, body.Model)
	case "unload":
		res, err = s.basalt.Unload(ctx, body.Model)
	case "sleep":
		res, err = s.basalt.Sleep(ctx, body.Model)
	case "wake":
		res, err = s.basalt.Wake(ctx, body.Model)
	case "trim":
		res, err = s.basalt.Trim(ctx)
	case "clear_cache":
		res, err = s.basalt.ClearCache(ctx)
	default:
		writeErr(w, http.StatusBadRequest, "unknown model action")
		return
	}
	if err != nil {
		code := http.StatusBadRequest
		switch {
		case errors.Is(err, basalt.ErrUnauthorized):
			code = http.StatusUnauthorized
		case errors.Is(err, basalt.ErrBusy):
			code = http.StatusConflict
		case errors.Is(err, basalt.ErrUnsupported):
			code = http.StatusNotImplemented
		case errors.Is(err, basalt.ErrUnavailable):
			code = http.StatusBadGateway
		}
		writeErr(w, code, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "result": res})
}

func (s *Server) handleDeleteModel(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Path         string `json:"path"`
		IncludeCache bool   `json:"include_cache"`
	}
	if err := decodeJSON(r, &body); err != nil || body.Path == "" {
		writeErr(w, http.StatusBadRequest, "path is required")
		return
	}
	doc, _, _ := config.Load(s.opts.ConfigPath)
	modelsDir := s.resolvedModelsDir(doc)
	allowedRoots := []string{modelsDir}
	if doc != nil {
		for p := range config.ReferencedModels(doc, s.opts.ConfigPath) {
			d := filepath.Dir(p)
			if !slices.Contains(allowedRoots, d) {
				allowedRoots = append(allowedRoots, d)
			}
		}
	}

	pk, err := pack.Inspect(body.Path)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if !pack.IsUnderRoots(pk.Path, allowedRoots) {
		writeErr(w, http.StatusForbidden, "model path is outside allowed model directories")
		return
	}

	// Refuse deleting a currently loaded or asleep model.
	var refs []string
	if doc != nil {
		refs = config.ReferencedModels(doc, s.opts.ConfigPath)[filepath.Clean(pk.Path)]
	}
	if liveModels, err := s.basalt.Models(r.Context()); err == nil {
		cands := append(append([]string{}, refs...), pk.Name, pk.ID)
		for _, lm := range liveModels {
			if slices.Contains(cands, lm.ID) && (lm.Status.Value == "loaded" || lm.Status.Value == "loading" || lm.Asleep) {
				writeErr(w, http.StatusConflict, fmt.Sprintf("model %q is currently %s; unload it before deleting", lm.ID, lm.Status.Value))
				return
			}
		}
	}

	if err := pack.DeleteFiles(pk.Parts, allowedRoots); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	cacheDeleted := false
	if body.IncludeCache && pk.CacheHash != "" && s.opts.CacheRoot != "" {
		if err := pack.DeleteCacheDir(s.opts.CacheRoot, pk.CacheHash); err == nil {
			cacheDeleted = true
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":            true,
		"deleted":       pk.Parts,
		"cache_deleted": cacheDeleted,
		"referenced_in": refs,
	})
}

func (s *Server) handleDeleteCache(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Hash string `json:"hash"`
	}
	if err := decodeJSON(r, &body); err != nil || len(body.Hash) != 16 {
		writeErr(w, http.StatusBadRequest, "valid 16-hex cache directory key is required")
		return
	}
	doc, _, _ := config.Load(s.opts.ConfigPath)
	modelsDir := s.resolvedModelsDir(doc)
	refsMap := map[string][]string{}
	var refPaths []string
	if doc != nil {
		refsMap = config.ReferencedModels(doc, s.opts.ConfigPath)
		for p := range refsMap {
			refPaths = append(refPaths, p)
		}
	}

	var matchedPack *pack.Pack
	for _, pk := range pack.Scan([]string{modelsDir}, refPaths) {
		if pk.CacheHash == body.Hash {
			cp := pk
			matchedPack = &cp
			break
		}
	}

	// Active pack: clear only conversations/ (preserving engine.log), refusing if model is loaded/loading/asleep.
	if matchedPack != nil {
		liveModels, liveErr := s.liveModelsForCheck(r.Context())
		if liveErr != nil {
			if s.opts.Engine != nil && s.opts.Engine.Status(r.Context()).Active == "active" {
				writeErr(w, http.StatusConflict, fmt.Sprintf("cannot verify whether model %q is loaded while Basalt-Ada is running; verify Basalt-Ada connection or stop it first", matchedPack.Name))
				return
			}
		} else {
			refs := refsMap[filepath.Clean(matchedPack.Path)]
			if lm := matchLiveModel(*matchedPack, refs, liveModels); lm != nil {
				if st, active := activeModelState(lm); active {
					writeErr(w, http.StatusConflict, fmt.Sprintf("model %q is currently %s; unload it before clearing its conversation cache", lm.ID, st))
					return
				}
			}
		}
		convPath, err := pack.ClearConversationCache(s.opts.CacheRoot, body.Hash)
		if err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":      true,
			"deleted": body.Hash,
			"mode":    "conversations",
			"pack":    matchedPack.Name,
			"path":    convPath,
		})
		return
	}

	// Orphaned cache directory: remove the entire <hash> directory.
	if err := pack.DeleteCacheDir(s.opts.CacheRoot, body.Hash); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"deleted": body.Hash,
		"mode":    "orphan",
		"path":    filepath.Join(filepath.Clean(s.opts.CacheRoot), body.Hash),
	})
}

func (s *Server) handleGetConfig(w http.ResponseWriter, _ *http.Request) {
	doc, raw, err := config.Load(s.opts.ConfigPath)
	modelsDir := s.resolvedModelsDir(doc)
	packs := pack.Scan([]string{modelsDir}, nil)
	packPaths := make([]string, 0, len(packs))
	for _, pk := range packs {
		packPaths = append(packPaths, pk.Path)
	}
	var lossy []config.LossyFlag
	if doc != nil {
		lossy = config.DetectLossyFlags(doc)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"path":        s.opts.ConfigPath,
		"raw":         string(raw),
		"doc":         doc,
		"has_backup":  config.HasBackup(s.opts.ConfigPath),
		"backup_path": config.BackupPath(s.opts.ConfigPath),
		"lossy":       lossy,
		"local_packs": packPaths,
		"error":       errString(err),
	})
}

func (s *Server) candidateConfigBytes(r *http.Request) ([]byte, error) {
	var body struct {
		Raw string         `json:"raw"`
		Doc map[string]any `json:"doc"`
	}
	if err := decodeJSON(r, &body); err != nil {
		return nil, err
	}
	if strings.TrimSpace(body.Raw) != "" {
		return []byte(body.Raw), nil
	}
	if body.Doc != nil {
		return config.Format(body.Doc)
	}
	return nil, errors.New("provide either raw JSON or doc object")
}

func (s *Server) handleValidateConfig(w http.ResponseWriter, r *http.Request) {
	candidate, err := s.candidateConfigBytes(r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	res, err := config.ValidateCandidate(r.Context(), s.opts.Releases.CurrentBinary(), s.opts.ConfigPath, candidate)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleSaveConfig(w http.ResponseWriter, r *http.Request) {
	candidate, err := s.candidateConfigBytes(r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	res, err := config.ValidateCandidate(r.Context(), s.opts.Releases.CurrentBinary(), s.opts.ConfigPath, candidate)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if !res.OK {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]any{
			"error":     "config preflight failed; fix errors before saving",
			"preflight": res,
		})
		return
	}
	if err := config.SaveWithBackup(s.opts.ConfigPath, candidate); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	active := s.opts.Engine != nil && s.opts.Engine.Status(r.Context()).Active == "active"
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":             true,
		"preflight":      res,
		"has_backup":     config.HasBackup(s.opts.ConfigPath),
		"service_active": active,
	})
}

func (s *Server) handleRestoreConfig(w http.ResponseWriter, _ *http.Request) {
	bakPath := config.BackupPath(s.opts.ConfigPath)
	bakBytes, err := os.ReadFile(bakPath)
	if err != nil {
		writeErr(w, http.StatusNotFound, "no backup file (.bak) found")
		return
	}
	if err := config.SaveWithBackup(s.opts.ConfigPath, bakBytes); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "restored": true})
}

func (s *Server) handleAddModelToConfig(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Path  string `json:"path"`
		Alias string `json:"alias"`
	}
	if err := decodeJSON(r, &body); err != nil || strings.TrimSpace(body.Path) == "" {
		writeErr(w, http.StatusBadRequest, "path is required")
		return
	}
	absPath, err := filepath.Abs(body.Path)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if _, err := os.Stat(absPath); err != nil {
		writeErr(w, http.StatusNotFound, "pack file not found: "+absPath)
		return
	}
	doc, _, err := config.Load(s.opts.ConfigPath)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "cannot load config: "+err.Error())
		return
	}
	if !config.AddModelEntry(doc, s.opts.ConfigPath, absPath, body.Alias) {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "already_configured": true})
		return
	}
	candidate, err := config.Format(doc)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	res, err := config.ValidateCandidate(r.Context(), s.opts.Releases.CurrentBinary(), s.opts.ConfigPath, candidate)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if !res.OK {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]any{
			"error":     "config preflight failed after adding model",
			"preflight": res,
		})
		return
	}
	if err := config.SaveWithBackup(s.opts.ConfigPath, candidate); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	active := s.opts.Engine != nil && s.opts.Engine.Status(r.Context()).Active == "active"
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "added": absPath, "service_active": active})
}

func (s *Server) handleStudioHFFiles(w http.ResponseWriter, r *http.Request) {
	repo := strings.TrimSpace(r.URL.Query().Get("repo"))
	ext := strings.TrimSpace(r.URL.Query().Get("ext"))
	if ext != ".gguf" {
		ext = ".basalt"
	}
	files, err := studio.ListHFFiles(r.Context(), s.opts.HFApiBase, repo, ext)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"repo": repo, "ext": ext, "files": files})
}

func (s *Server) handleStudioHFDownload(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Repo          string   `json:"repo"`
		Files         []string `json:"files"`
		TargetDir     string   `json:"target_dir"` // optional; defaults to modelsDir (or modelsDir/ggufs for .gguf files)
		ExpectedBytes uint64   `json:"expected_bytes"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	doc, _, _ := config.Load(s.opts.ConfigPath)
	modelsDir := s.resolvedModelsDir(doc)
	destDir := strings.TrimSpace(body.TargetDir)
	if destDir == "" {
		allGGUF := len(body.Files) > 0
		for _, f := range body.Files {
			if !strings.HasSuffix(strings.ToLower(f), ".gguf") {
				allGGUF = false
				break
			}
		}
		if allGGUF {
			destDir = filepath.Join(modelsDir, "ggufs")
		} else {
			destDir = modelsDir
		}
	}
	if err := os.MkdirAll(destDir, 0o755); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	uvBin, err := studio.ResolveUV()
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	args, err := studio.BuildHFDownloadArgs(body.Repo, body.Files, destDir)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if body.ExpectedBytes > 0 {
		if free, ok := studio.CheckDiskHeadroom(destDir, body.ExpectedBytes); !ok {
			writeErr(w, http.StatusInsufficientStorage, fmt.Sprintf("insufficient free disk space: need %.2f GiB (+0.5 GiB headroom), only %.2f GiB free",
				float64(body.ExpectedBytes)/(1<<30), float64(free)/(1<<30)))
			return
		}
	}

	title := fmt.Sprintf("Download %s (%d file(s))", body.Repo, len(body.Files))
	snap, err := s.opts.Jobs.Start("hf-download", title, false, func(ctx context.Context, logf func(string, ...any)) (any, error) {
		defer func() {
			if err := studio.CleanLocalHFCache(destDir); err == nil {
				logf("Cleaned Hugging Face metadata cache in %s", destDir)
			}
		}()
		logf("Running: %s %s", uvBin, strings.Join(args, " "))
		cmd := exec.Command(uvBin, args...)
		env := append(os.Environ(), "HF_HUB_DISABLE_PROGRESS_BARS=0")
		if s.opts.StateDir != "" {
			hfCache := filepath.Join(s.opts.StateDir, "hf-cache")
			_ = os.MkdirAll(hfCache, 0o755)
			env = append(env, "HF_HOME="+hfCache)
		}
		cmd.Env = env
		// Stream clean disk-based progress every 3s since `hf download` suppresses tqdm on non-TTY pipes.
		progDone := make(chan struct{})
		go func() {
			ticker := time.NewTicker(3 * time.Second)
			defer ticker.Stop()
			var prevBytes uint64
			prevAt := time.Now()
			for {
				select {
				case <-progDone:
					return
				case <-ctx.Done():
					return
				case now := <-ticker.C:
					cur := measureDownloadBytes(destDir, body.Files)
					dt := now.Sub(prevAt).Seconds()
					if cur > 0 && cur != prevBytes && dt > 0 {
						speedMiB := float64(cur-prevBytes) / (1 << 20) / dt
						if body.ExpectedBytes > 0 {
							pct := min(100.0, float64(cur)*100.0/float64(body.ExpectedBytes))
							logf("Progress: %.2f / %.2f GiB (%.1f%%) · %.1f MiB/s",
								float64(cur)/(1<<30), float64(body.ExpectedBytes)/(1<<30), pct, speedMiB)
						} else {
							logf("Progress: %.2f GiB downloaded · %.1f MiB/s", float64(cur)/(1<<30), speedMiB)
						}
						prevBytes = cur
						prevAt = now
					}
				}
			}
		}()
		err := jobs.StreamCommand(ctx, cmd, logf)
		close(progDone)
		if err != nil {
			return nil, err
		}
		var paths []string
		for _, f := range body.Files {
			paths = append(paths, filepath.Join(destDir, f))
		}
		logf("Download finished into %s", destDir)
		return map[string]any{"repo": body.Repo, "files": body.Files, "dir": destDir, "paths": paths}, nil
	})
	if err != nil {
		writeErr(w, http.StatusConflict, err.Error())
		return
	}
	writeJSON(w, http.StatusAccepted, snap)
}

func (s *Server) handleStudioRepoSync(w http.ResponseWriter, _ *http.Request) {
	snap, err := s.opts.Jobs.Start("repo-sync", "Sync Basalt-Ada converter tools", true, func(ctx context.Context, logf func(string, ...any)) (any, error) {
		commit, err := studio.SyncConverterRepo(ctx, s.opts.StateDir, s.opts.InstallRoot, logf)
		if err != nil {
			return nil, err
		}
		return map[string]string{"commit": commit}, nil
	})
	if err != nil {
		writeErr(w, http.StatusConflict, err.Error())
		return
	}
	writeJSON(w, http.StatusAccepted, snap)
}

func (s *Server) handleStudioGGUFs(w http.ResponseWriter, r *http.Request) {
	dir := strings.TrimSpace(r.URL.Query().Get("dir"))
	if dir == "" {
		doc, _, _ := config.Load(s.opts.ConfigPath)
		dir = s.resolvedModelsDir(doc)
	}
	if !filepath.IsAbs(dir) {
		writeErr(w, http.StatusBadRequest, "dir must be an absolute path")
		return
	}
	entries, err := studio.ScanGGUFs(dir)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"dir": filepath.Clean(dir), "files": entries})
}

func (s *Server) handleStudioConvertDryRun(w http.ResponseWriter, r *http.Request) {
	var req studio.ConvertRequest
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	doc, _, _ := config.Load(s.opts.ConfigPath)
	modelsDir := s.resolvedModelsDir(doc)
	scriptPath, err := studio.ResolveConvertScript(req.Source, s.opts.StateDir, s.opts.InstallRoot)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	pyBin := studio.ResolvePython(s.opts.InstallRoot)
	report, err := studio.RunDryRun(r.Context(), pyBin, scriptPath, modelsDir, req)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, report)
}

func (s *Server) handleStudioConvertStart(w http.ResponseWriter, r *http.Request) {
	var req studio.ConvertRequest
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	doc, _, _ := config.Load(s.opts.ConfigPath)
	modelsDir := s.resolvedModelsDir(doc)
	if err := os.MkdirAll(modelsDir, 0o755); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	scriptPath, err := studio.ResolveConvertScript(req.Source, s.opts.StateDir, s.opts.InstallRoot)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	pyBin := studio.ResolvePython(s.opts.InstallRoot)

	dryReport, err := studio.RunDryRun(r.Context(), pyBin, scriptPath, modelsDir, req)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if !dryReport.OK {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]any{
			"error":   dryReport.Error,
			"dry_run": dryReport,
		})
		return
	}
	args, outPath, err := studio.BuildConvertArgs(scriptPath, modelsDir, req, false)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}

	snap, err := s.opts.Jobs.Start("convert", "Convert -> "+req.OutName, true, func(ctx context.Context, logf func(string, ...any)) (any, error) {
		tmpDir, err := os.MkdirTemp(s.opts.StateDir, "convert-tmp-*")
		if err != nil {
			tmpDir, err = os.MkdirTemp("", "basalt-convert-*")
		}
		if err == nil {
			defer os.RemoveAll(tmpDir)
		}
		logf("Dry-run estimate: %.2f GiB (%d sections) -> %s", dryReport.EstimatedGiB, dryReport.Sections, outPath)
		logf("Running: %s %s", pyBin, strings.Join(args, " "))
		cmd := exec.Command(pyBin, args...)
		env := append(os.Environ(), "PYTHONDONTWRITEBYTECODE=1", "PYTHONUNBUFFERED=1")
		if tmpDir != "" {
			env = append(env, "TMPDIR="+tmpDir)
		}
		cmd.Env = env
		if err := jobs.StreamCommand(ctx, cmd, logf); err != nil {
			if matches, _ := filepath.Glob(outPath + "*.partial*"); len(matches) > 0 {
				for _, m := range matches {
					_ = os.Remove(m)
					logf("Cleaned partial file: %s", m)
				}
			}
			return nil, err
		}
		logf("Pack created: %s", outPath)
		return map[string]string{"out_path": outPath}, nil
	})
	if err != nil {
		writeErr(w, http.StatusConflict, err.Error())
		return
	}
	writeJSON(w, http.StatusAccepted, snap)
}

func (s *Server) handleGetReleases(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, s.opts.Releases.InspectLocal())
}

func (s *Server) handleCheckReleases(w http.ResponseWriter, r *http.Request) {
	rels, err := s.opts.Releases.CheckReleases(r.Context())
	if err != nil {
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	st := s.opts.Releases.InspectLocal()
	st.Releases = rels
	writeJSON(w, http.StatusOK, st)
}

func (s *Server) handleInstallRelease(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Tag     string `json:"tag"`
		Restart bool   `json:"restart"`
	}
	if err := decodeJSON(r, &body); err != nil || body.Tag == "" {
		writeErr(w, http.StatusBadRequest, "tag is required")
		return
	}
	tag, restart := body.Tag, body.Restart
	snap, err := s.opts.Jobs.Start("release-install", "Install Basalt-Ada "+tag, true, func(ctx context.Context, logf func(string, ...any)) (any, error) {
		newDir, err := s.opts.Releases.Install(ctx, tag, logf)
		if err != nil {
			return nil, err
		}
		if restart && s.opts.Engine != nil && s.opts.Engine.Status(ctx).Active == "active" {
			logf("Restarting Basalt-Ada service…")
			if err := s.opts.Engine.Restart(ctx); err != nil {
				return map[string]string{"installed_dir": newDir}, fmt.Errorf("switched to %s, but restart failed: %w", tag, err)
			}
			logf("Restart complete.")
		}
		return map[string]string{"installed_dir": newDir, "tag": tag}, nil
	})
	if err != nil {
		writeErr(w, http.StatusConflict, err.Error())
		return
	}
	writeJSON(w, http.StatusAccepted, snap)
}

func (s *Server) handleRollbackRelease(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Tag     string `json:"tag"`
		Restart bool   `json:"restart"`
	}
	if err := decodeJSON(r, &body); err != nil || body.Tag == "" {
		writeErr(w, http.StatusBadRequest, "tag is required")
		return
	}
	target, err := s.opts.Releases.Rollback(r.Context(), body.Tag)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if body.Restart && s.opts.Engine != nil && s.opts.Engine.Status(r.Context()).Active == "active" {
		if err := s.opts.Engine.Restart(r.Context()); err != nil {
			writeErr(w, http.StatusBadRequest, fmt.Sprintf("rolled back to %s, but restart failed: %v", body.Tag, err))
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "tag": body.Tag, "target": target})
}

func (s *Server) handleDeleteRelease(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Tag string `json:"tag"`
	}
	if err := decodeJSON(r, &body); err != nil || body.Tag == "" {
		writeErr(w, http.StatusBadRequest, "tag is required")
		return
	}
	deleted, err := s.opts.Releases.DeleteVersion(body.Tag)
	if err != nil {
		code := http.StatusBadRequest
		if errors.Is(err, releases.ErrDeleteActiveVersion) {
			code = http.StatusConflict
		}
		writeErr(w, code, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "tag": body.Tag, "deleted": deleted})
}

func (s *Server) handleGetCompanionUpdate(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, s.opts.SelfUpdate.CachedStatus())
}

func (s *Server) handleCheckCompanionUpdate(w http.ResponseWriter, r *http.Request) {
	st, err := s.opts.SelfUpdate.Check(r.Context())
	if err != nil {
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, st)
}

func (s *Server) handleApplyCompanionUpdate(w http.ResponseWriter, r *http.Request) {
	rel, err := s.opts.SelfUpdate.Apply(r.Context(), "")
	if err != nil {
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	selfupdate.TriggerSelfRestart()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "tag": rel.Tag, "restarting": true})
}

func (s *Server) handleListJobs(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"jobs": s.opts.Jobs.List()})
}

func (s *Server) handleGetJob(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	snap, logs, ok := s.opts.Jobs.Get(id)
	if !ok {
		writeErr(w, http.StatusNotFound, "job not found")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"job": snap, "logs": logs})
}

func (s *Server) handleJobEvents(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	snap, backlog, ch, unsub, ok := s.opts.Jobs.Subscribe(id)
	if !ok {
		writeErr(w, http.StatusNotFound, "job not found")
		return
	}
	defer unsub()

	flusher, ok := w.(http.Flusher)
	if !ok {
		writeErr(w, http.StatusInternalServerError, "streaming unsupported")
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)

	send := func(ev jobs.Event) {
		b, _ := json.Marshal(ev)
		fmt.Fprintf(w, "data: %s\n\n", b)
		flusher.Flush()
	}

	send(jobs.Event{Type: "state", Snapshot: &snap})
	for _, line := range backlog {
		send(jobs.Event{Type: "line", Line: line})
	}
	for {
		select {
		case <-r.Context().Done():
			return
		case ev, open := <-ch:
			if !open {
				return
			}
			send(ev)
		}
	}
}

func (s *Server) handleCancelJob(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := s.opts.Jobs.Cancel(id); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"cancelled": true})
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func measureDownloadBytes(destDir string, files []string) uint64 {
	var total uint64
	// Sum any completed target files
	for _, f := range files {
		if info, err := os.Stat(filepath.Join(destDir, f)); err == nil && info.Mode().IsRegular() {
			total += uint64(max(info.Size(), 0))
		}
	}
	// Sum any active *.incomplete blobs inside <destDir>/.cache/huggingface/download
	dlCache := filepath.Join(destDir, ".cache", "huggingface", "download")
	_ = filepath.WalkDir(dlCache, func(_ string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(d.Name(), ".incomplete") {
			return nil
		}
		if info, e := d.Info(); e == nil {
			total += uint64(max(info.Size(), 0))
		}
		return nil
	})
	return total
}
