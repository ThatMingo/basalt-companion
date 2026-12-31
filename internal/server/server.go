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

	"github.com/ThatMingo/basalt-companion/internal/auth"
	"github.com/ThatMingo/basalt-companion/internal/basalt"
	"github.com/ThatMingo/basalt-companion/internal/config"
	"github.com/ThatMingo/basalt-companion/internal/confirm"
	"github.com/ThatMingo/basalt-companion/internal/engine"
	"github.com/ThatMingo/basalt-companion/internal/hardware"
	"github.com/ThatMingo/basalt-companion/internal/jobs"
	"github.com/ThatMingo/basalt-companion/internal/pack"
	"github.com/ThatMingo/basalt-companion/internal/releases"
	"github.com/ThatMingo/basalt-companion/internal/studio"
	"github.com/ThatMingo/basalt-companion/internal/web"
)

// Options configures the Companion HTTP server.
type Options struct {
	Auth          *auth.Store
	InstallRoot   string
	ConfigPath    string
	ModelsDir     string
	StateDir      string
	BasaltURL     string // optional explicit override; auto-derived from config if empty
	APIKeyFile    string
	Adapter       engine.Adapter
	Releases      *releases.Manager
	Jobs          *jobs.Manager
	Confirm       *confirm.Store
	CacheRoot     string // defaults to hardware.DefaultCacheRoot()
	HFApiBase     string // optional override for tests
	StartupWarn   string
	HardwareProbe func(ctx context.Context, modelsDir string, extraCacheDirs []string) hardware.Snapshot
}

// Server serves the embedded UI and all Companion API endpoints.
type Server struct {
	opts   Options
	basalt *basalt.Client
}

// New constructs a Server with sensible defaults.
func New(opts Options) *Server {
	if opts.Jobs == nil {
		opts.Jobs = jobs.NewManager()
	}
	if opts.Confirm == nil {
		opts.Confirm = confirm.NewStore()
	}
	if opts.Releases == nil {
		opts.Releases = releases.NewManager(opts.InstallRoot, opts.ConfigPath)
	}
	if opts.CacheRoot == "" {
		opts.CacheRoot = hardware.DefaultCacheRoot()
	}
	if opts.HardwareProbe == nil {
		opts.HardwareProbe = hardware.Probe
	}
	s := &Server{opts: opts}
	s.basalt = &basalt.Client{
		BaseURLFunc: s.resolvedBasaltURL,
		APIKeyFile:  opts.APIKeyFile,
	}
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

func (s *Server) currentBasaltBin() string {
	return s.opts.Releases.CurrentBinary()
}

// Handler builds the full HTTP handler chain including security headers and CSRF protection.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.Handle("GET /", web.Handler())

	// Public auth endpoints (still require X-Companion: 1 + CSRF checks via SecurityMiddleware)
	mux.HandleFunc("POST /api/login", s.opts.Auth.HandleLogin)
	mux.HandleFunc("POST /api/logout", s.opts.Auth.HandleLogout)

	// Authenticated API endpoints
	mux.HandleFunc("GET /api/overview", s.authed(s.handleOverview))
	mux.HandleFunc("GET /api/hardware", s.authed(s.handleHardware))
	mux.HandleFunc("POST /api/confirm", s.authed(s.handleConfirm))

	// Engine lifecycle & live logs
	mux.HandleFunc("POST /api/engine/action", s.authed(s.handleEngineAction))
	mux.HandleFunc("GET /api/logs/stream", s.authed(s.handleLogsStream))

	// Models & storage library
	mux.HandleFunc("POST /api/models/action", s.authed(s.handleModelAction))
	mux.HandleFunc("POST /api/models/delete/preview", s.authed(s.handleDeleteModelPreview))
	mux.HandleFunc("POST /api/storage/cache/delete/preview", s.authed(s.handleDeleteCachePreview))

	// Config v2 editor & preflight
	mux.HandleFunc("GET /api/config", s.authed(s.handleGetConfig))
	mux.HandleFunc("POST /api/config/validate", s.authed(s.handleValidateConfig))
	mux.HandleFunc("POST /api/config/save", s.authed(s.handleSaveConfig))
	mux.HandleFunc("POST /api/config/restore/preview", s.authed(s.handleRestoreConfigPreview))

	// Download & Pack Studio
	mux.HandleFunc("GET /api/studio/hf/files", s.authed(s.handleStudioHFFiles))
	mux.HandleFunc("POST /api/studio/hf/download", s.authed(s.handleStudioHFDownload))
	mux.HandleFunc("POST /api/studio/repo/sync", s.authed(s.handleStudioRepoSync))
	mux.HandleFunc("GET /api/studio/ggufs", s.authed(s.handleStudioGGUFs))
	mux.HandleFunc("POST /api/studio/convert/dry-run", s.authed(s.handleStudioConvertDryRun))
	mux.HandleFunc("POST /api/studio/convert/start", s.authed(s.handleStudioConvertStart))

	// Version Manager (cached / explicit check only)
	mux.HandleFunc("GET /api/releases", s.authed(s.handleGetReleases))
	mux.HandleFunc("POST /api/releases/check", s.authed(s.handleCheckReleases))
	mux.HandleFunc("POST /api/releases/install/preview", s.authed(s.handleInstallReleasePreview))
	mux.HandleFunc("POST /api/releases/rollback/preview", s.authed(s.handleRollbackReleasePreview))
	mux.HandleFunc("POST /api/releases/delete/preview", s.authed(s.handleDeleteReleasePreview))

	// Detached background jobs
	mux.HandleFunc("GET /api/jobs", s.authed(s.handleListJobs))
	mux.HandleFunc("GET /api/jobs/{id}", s.authed(s.handleGetJob))
	mux.HandleFunc("GET /api/jobs/{id}/events", s.authed(s.handleJobEvents))
	mux.HandleFunc("POST /api/jobs/{id}/cancel", s.authed(s.handleCancelJob))

	return auth.SecurityMiddleware(mux)
}

type authedHandler func(w http.ResponseWriter, r *http.Request, session string)

func (s *Server) authed(fn authedHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		session, ok := s.opts.Auth.Authenticate(r)
		if !ok {
			http.Error(w, "Sign in", http.StatusUnauthorized)
			return
		}
		fn(w, r, session)
	}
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
	dec := json.NewDecoder(r.Body)
	if err := dec.Decode(dst); err != nil {
		return errors.New("invalid JSON request body")
	}
	return nil
}

// PackView merges local .basalt pack metadata with config references and live Basalt-Ada model state.
type PackView struct {
	pack.Pack
	Configured    bool               `json:"configured"`
	ConfigAliases []string           `json:"config_aliases,omitempty"`
	Live          *basalt.ModelEntry `json:"live,omitempty"`
}

func (s *Server) handleOverview(w http.ResponseWriter, r *http.Request, _ string) {
	ctx := r.Context()
	var warnings []string
	if s.opts.StartupWarn != "" {
		warnings = append(warnings, s.opts.StartupWarn)
	}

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

	engState := engine.State{Adapter: "none", Active: "unknown"}
	if s.opts.Adapter != nil {
		engState = s.opts.Adapter.Status(ctx)
	}
	installState := s.opts.Releases.InspectLocal()

	// Fast Basalt-Ada HTTP probes (never trigger a model load)
	health, healthErr := s.basalt.Health(ctx)
	var liveModels []basalt.ModelEntry
	var v1Status *basalt.V1Status
	var authWarning string

	if health != nil {
		if health.APIKey && !s.basalt.HasAPIKeyConfigured() {
			authWarning = "Basalt-Ada requires an API key; pass -basalt-api-key-file to enable live model state and controls."
			warnings = append(warnings, authWarning)
		} else {
			ms, mErr := s.basalt.Models(ctx)
			if mErr != nil {
				if errors.Is(mErr, basalt.ErrUnauthorized) {
					authWarning = mErr.Error()
					warnings = append(warnings, authWarning)
				} else {
					warnings = append(warnings, "Live /v1/models unavailable: "+mErr.Error())
				}
			} else {
				liveModels = ms
			}
			if st, err := s.basalt.Status(ctx); err == nil {
				v1Status = st
			}
		}
	} else if engState.Active == "active" && healthErr != nil {
		warnings = append(warnings, "Engine service is active, but Basalt-Ada HTTP endpoint ("+s.resolvedBasaltURL()+") is not responding yet.")
	}

	// Merge packs with config refs and live /v1/models entries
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
		// Match live entry by configured alias, pack meta.name, or filename stem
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

func (s *Server) handleHardware(w http.ResponseWriter, r *http.Request, _ string) {
	ctx := r.Context()
	doc, _, _ := config.Load(s.opts.ConfigPath)
	modelsDir := s.resolvedModelsDir(doc)
	extraCacheDirs := config.CustomCacheDirs(doc)

	snap := s.opts.HardwareProbe(ctx, modelsDir, extraCacheDirs)

	// Map pack hashes so UI can attribute NVMe conversation cache per pack and flag orphans
	var refPaths []string
	if doc != nil {
		for p := range config.ReferencedModels(doc, s.opts.ConfigPath) {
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

	type CacheBreakdown struct {
		Key       string `json:"key"`
		Path      string `json:"path"`
		Bytes     uint64 `json:"bytes"`
		PackName  string `json:"pack_name,omitempty"`
		Orphaned  bool   `json:"orphaned"`
		Deletable bool   `json:"deletable"`
	}
	var breakdown []CacheBreakdown
	for _, ce := range snap.CacheEntries {
		cb := CacheBreakdown{
			Key:   ce.Key,
			Path:  ce.Path,
			Bytes: ce.Bytes,
		}
		if pk, ok := packByHash[ce.Key]; ok {
			cb.PackName = pk.Name
		} else if !strings.HasPrefix(ce.Key, "custom:") && len(ce.Key) == 16 {
			cb.Orphaned = true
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

func (s *Server) handleConfirm(w http.ResponseWriter, r *http.Request, session string) {
	var body struct {
		Token string `json:"token"`
	}
	if err := decodeJSON(r, &body); err != nil || body.Token == "" {
		writeErr(w, http.StatusBadRequest, "missing confirmation token")
		return
	}
	title, res, err := s.opts.Confirm.Execute(session, body.Token)
	if err != nil {
		code := http.StatusBadRequest
		if errors.Is(err, confirm.ErrExpiredOrChanged) {
			code = http.StatusConflict
		}
		writeErr(w, code, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"done": title, "result": res})
}

func (s *Server) handleEngineAction(w http.ResponseWriter, r *http.Request, session string) {
	if s.opts.Adapter == nil {
		writeErr(w, http.StatusBadRequest, "no engine adapter configured")
		return
	}
	var body struct {
		Action string `json:"action"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	switch body.Action {
	case "start":
		if err := s.opts.Adapter.Start(r.Context()); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"status": "started"})
	case "stop", "restart":
		title := "Stop Basalt-Ada?"
		details := "Interrupts active inference requests and unloads all models."
		if body.Action == "restart" {
			title = "Restart Basalt-Ada?"
			details = "Restarts the engine process; active requests will be interrupted and loaded models will reload."
		}
		op := body.Action
		preview := s.opts.Confirm.Plan(session, confirm.Preview{
			Title:   title,
			Details: details,
		}, func() (any, error) {
			ctx := context.Background()
			if op == "stop" {
				return map[string]string{"action": "stop"}, s.opts.Adapter.Stop(ctx)
			}
			return map[string]string{"action": "restart"}, s.opts.Adapter.Restart(ctx)
		})
		writeJSON(w, http.StatusOK, preview)
	default:
		writeErr(w, http.StatusBadRequest, "unknown engine action")
	}
}

func (s *Server) handleLogsStream(w http.ResponseWriter, r *http.Request, _ string) {
	if s.opts.Adapter == nil {
		writeErr(w, http.StatusBadRequest, "no engine adapter configured")
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeErr(w, http.StatusInternalServerError, "streaming unsupported")
		return
	}
	tail := 120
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

	err := s.opts.Adapter.StreamLogs(r.Context(), tail, func(line string) {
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

func (s *Server) handleModelAction(w http.ResponseWriter, r *http.Request, _ string) {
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

func (s *Server) handleDeleteModelPreview(w http.ResponseWriter, r *http.Request, session string) {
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

	stamps, err := pack.CaptureStamps(pk.Parts)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}

	var warnings []string
	var refs []string
	if doc != nil {
		refs = config.ReferencedModels(doc, s.opts.ConfigPath)[filepath.Clean(pk.Path)]
	}
	if len(refs) > 0 {
		warnings = append(warnings, fmt.Sprintf("Referenced in basalt_config.json (%s). Remove it from config after deleting so Basalt-Ada can start cleanly.", strings.Join(refs, ", ")))
	}

	// Refuse deleting an actively loaded model to avoid corrupting a running engine.
	if liveModels, err := s.basalt.Models(r.Context()); err == nil {
		cands := append(append([]string{}, refs...), pk.Name, pk.ID)
		for _, lm := range liveModels {
			if slices.Contains(cands, lm.ID) && (lm.Status.Value == "loaded" || lm.Status.Value == "loading" || lm.Asleep) {
				writeErr(w, http.StatusConflict, fmt.Sprintf("Model %q is currently %s. Unload it before deleting.", lm.ID, lm.Status.Value))
				return
			}
		}
	}

	paths := slices.Clone(pk.Parts)
	cacheHash := ""
	if body.IncludeCache && pk.CacheHash != "" && s.opts.CacheRoot != "" {
		cachePath := filepath.Join(s.opts.CacheRoot, pk.CacheHash)
		if info, err := os.Lstat(cachePath); err == nil && info.IsDir() {
			paths = append(paths, cachePath+" (conversation cache)")
			cacheHash = pk.CacheHash
		}
	}

	details := fmt.Sprintf("Reclaims ~%.2f GiB across %d file(s). Deleted .basalt packs cannot be restored.", float64(pk.TotalBytes)/(1<<30), len(pk.Parts))
	preview := s.opts.Confirm.Plan(session, confirm.Preview{
		Title:    "Delete " + pk.Name,
		Details:  details,
		Paths:    paths,
		Warnings: warnings,
	}, func() (any, error) {
		if err := pack.SafeDeleteFiles(stamps, allowedRoots); err != nil {
			return nil, err
		}
		if cacheHash != "" {
			if err := pack.SafeDeleteCacheDir(s.opts.CacheRoot, cacheHash); err != nil {
				return nil, fmt.Errorf("pack deleted, but failed to delete cache dir: %w", err)
			}
		}
		return map[string]any{"deleted": pk.Parts}, nil
	})
	writeJSON(w, http.StatusOK, preview)
}

func (s *Server) handleDeleteCachePreview(w http.ResponseWriter, r *http.Request, session string) {
	var body struct {
		Hash string `json:"hash"`
	}
	if err := decodeJSON(r, &body); err != nil || len(body.Hash) != 16 {
		writeErr(w, http.StatusBadRequest, "valid 16-hex cache directory key is required")
		return
	}
	doc, _, _ := config.Load(s.opts.ConfigPath)
	modelsDir := s.resolvedModelsDir(doc)
	var refPaths []string
	if doc != nil {
		for p := range config.ReferencedModels(doc, s.opts.ConfigPath) {
			refPaths = append(refPaths, p)
		}
	}
	for _, pk := range pack.Scan([]string{modelsDir}, refPaths) {
		if pk.CacheHash == body.Hash {
			writeErr(w, http.StatusConflict, fmt.Sprintf("cache %s belongs to local pack %q and is not orphaned", body.Hash, pk.Name))
			return
		}
	}

	target := filepath.Join(s.opts.CacheRoot, body.Hash)
	if info, err := os.Lstat(target); err != nil || !info.IsDir() {
		writeErr(w, http.StatusNotFound, "orphaned cache directory not found")
		return
	}

	hashKey := body.Hash
	preview := s.opts.Confirm.Plan(session, confirm.Preview{
		Title:   "Remove orphaned conversation cache " + hashKey,
		Details: "No local .basalt pack matches this cache hash. Deleting removes saved conversations in this folder permanently.",
		Paths:   []string{target},
	}, func() (any, error) {
		if err := pack.SafeDeleteCacheDir(s.opts.CacheRoot, hashKey); err != nil {
			return nil, err
		}
		return map[string]string{"deleted": target}, nil
	})
	writeJSON(w, http.StatusOK, preview)
}

func (s *Server) handleGetConfig(w http.ResponseWriter, _ *http.Request, _ string) {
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

func (s *Server) handleValidateConfig(w http.ResponseWriter, r *http.Request, _ string) {
	candidate, err := s.candidateConfigBytes(r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	res, err := config.ValidateCandidate(r.Context(), s.currentBasaltBin(), s.opts.ConfigPath, candidate)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleSaveConfig(w http.ResponseWriter, r *http.Request, _ string) {
	candidate, err := s.candidateConfigBytes(r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	res, err := config.ValidateCandidate(r.Context(), s.currentBasaltBin(), s.opts.ConfigPath, candidate)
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
	active := s.opts.Adapter != nil && s.opts.Adapter.Status(r.Context()).Active == "active"
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":             true,
		"preflight":      res,
		"has_backup":     config.HasBackup(s.opts.ConfigPath),
		"service_active": active,
	})
}

func (s *Server) handleRestoreConfigPreview(w http.ResponseWriter, r *http.Request, session string) {
	bakPath := config.BackupPath(s.opts.ConfigPath)
	bakBytes, err := os.ReadFile(bakPath)
	if err != nil {
		writeErr(w, http.StatusNotFound, "no backup file (.bak) found")
		return
	}
	res, err := config.ValidateCandidate(r.Context(), s.currentBasaltBin(), s.opts.ConfigPath, bakBytes)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	var warnings []string
	if !res.OK {
		warnings = append(warnings, "Warning: backup file reported preflight warnings/errors; review before restarting Basalt-Ada.")
	}
	preview := s.opts.Confirm.Plan(session, confirm.Preview{
		Title:    "Restore basalt_config.json from .bak",
		Details:  "Replaces the active config with the last saved backup. Current config will be swapped to .bak.",
		Paths:    []string{bakPath + " -> " + s.opts.ConfigPath},
		Warnings: warnings,
		Meta:     res,
	}, func() (any, error) {
		if err := config.SaveWithBackup(s.opts.ConfigPath, bakBytes); err != nil {
			return nil, err
		}
		return map[string]bool{"restored": true}, nil
	})
	writeJSON(w, http.StatusOK, preview)
}

func (s *Server) handleStudioHFFiles(w http.ResponseWriter, r *http.Request, _ string) {
	repo := strings.TrimSpace(r.URL.Query().Get("repo"))
	files, err := studio.ListHFBasaltFiles(r.Context(), s.opts.HFApiBase, repo)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"repo": repo, "files": files})
}

func (s *Server) handleStudioHFDownload(w http.ResponseWriter, r *http.Request, _ string) {
	var body struct {
		Repo          string   `json:"repo"`
		Files         []string `json:"files"`
		ExpectedBytes uint64   `json:"expected_bytes"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	doc, _, _ := config.Load(s.opts.ConfigPath)
	modelsDir := s.resolvedModelsDir(doc)
	if err := os.MkdirAll(modelsDir, 0o755); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	uvBin, err := studio.ResolveUV()
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	args, err := studio.BuildHFDownloadArgs(body.Repo, body.Files, modelsDir)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if body.ExpectedBytes > 0 {
		if free, ok := studio.CheckDiskHeadroom(modelsDir, body.ExpectedBytes); !ok {
			writeErr(w, http.StatusInsufficientStorage, fmt.Sprintf("insufficient free disk space: need %.2f GiB (+0.5 GiB headroom), only %.2f GiB free",
				float64(body.ExpectedBytes)/(1<<30), float64(free)/(1<<30)))
			return
		}
	}

	title := fmt.Sprintf("Download %s (%d file(s))", body.Repo, len(body.Files))
	snap, err := s.opts.Jobs.Start("hf-download", title, false, func(ctx context.Context, logf func(string, ...any)) (any, error) {
		defer func() {
			if err := studio.CleanLocalHFCache(modelsDir); err == nil {
				logf("Cleaned Hugging Face metadata cache inside %s", modelsDir)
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
		if err := jobs.StreamCommand(ctx, cmd, logf); err != nil {
			return nil, err
		}
		logf("Download finished into %s", modelsDir)
		return map[string]any{"repo": body.Repo, "files": body.Files, "dir": modelsDir}, nil
	})
	if err != nil {
		writeErr(w, http.StatusConflict, err.Error())
		return
	}
	writeJSON(w, http.StatusAccepted, snap)
}

func (s *Server) handleStudioRepoSync(w http.ResponseWriter, _ *http.Request, _ string) {
	snap, err := s.opts.Jobs.Start("repo-sync", "Sync Basalt-Ada converter tools", true, func(ctx context.Context, logf func(string, ...any)) (any, error) {
		commit, err := studio.SyncConverterRepo(ctx, s.opts.StateDir, logf)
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

func (s *Server) handleStudioGGUFs(w http.ResponseWriter, r *http.Request, _ string) {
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

func (s *Server) handleStudioConvertDryRun(w http.ResponseWriter, r *http.Request, _ string) {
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

func (s *Server) handleStudioConvertStart(w http.ResponseWriter, r *http.Request, _ string) {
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

	// Always run dry-run disk check before launching the write job.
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
			// Clean up any partial files left behind on abrupt cancellation
			if matches, _ := filepath.Glob(outPath + "*.partial*"); len(matches) > 0 {
				for _, m := range matches {
					_ = os.Remove(m)
					logf("Cleaned partial file: %s", m)
				}
			}
			return nil, err
		}
		logf("Pack created successfully: %s", outPath)
		return map[string]string{"out_path": outPath}, nil
	})
	if err != nil {
		writeErr(w, http.StatusConflict, err.Error())
		return
	}
	writeJSON(w, http.StatusAccepted, snap)
}

func (s *Server) handleGetReleases(w http.ResponseWriter, _ *http.Request, _ string) {
	writeJSON(w, http.StatusOK, s.opts.Releases.InspectLocal())
}

func (s *Server) handleCheckReleases(w http.ResponseWriter, r *http.Request, _ string) {
	rels, err := s.opts.Releases.CheckReleases(r.Context())
	if err != nil {
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	st := s.opts.Releases.InspectLocal()
	st.Releases = rels
	writeJSON(w, http.StatusOK, st)
}

func (s *Server) handleInstallReleasePreview(w http.ResponseWriter, r *http.Request, session string) {
	var body struct {
		Tag     string `json:"tag"`
		Restart bool   `json:"restart"`
	}
	if err := decodeJSON(r, &body); err != nil || body.Tag == "" {
		writeErr(w, http.StatusBadRequest, "tag is required")
		return
	}
	tag := body.Tag
	restart := body.Restart
	details := fmt.Sprintf("Downloads basalt-%s-linux-x64.tar.gz from GitHub, runs uv sync --locked + bin/basalt doctor, then atomically switches the current symlink (previous versions stay on disk for 1-click rollback).", tag)
	if restart {
		details += " Active Basalt-Ada service will be restarted after the symlink switch."
	}

	preview := s.opts.Confirm.Plan(session, confirm.Preview{
		Title:   "Install & switch to " + tag,
		Details: details,
		Paths:   []string{filepath.Join(s.opts.InstallRoot, fmt.Sprintf("basalt-%s-linux-x64", tag))},
	}, func() (any, error) {
		return s.opts.Jobs.Start("release-install", "Install Basalt-Ada "+tag, true, func(ctx context.Context, logf func(string, ...any)) (any, error) {
			newDir, err := s.opts.Releases.Install(ctx, tag, logf)
			if err != nil {
				return nil, err
			}
			if restart && s.opts.Adapter != nil && s.opts.Adapter.Status(ctx).Active == "active" {
				logf("Restarting Basalt-Ada service…")
				if err := s.opts.Adapter.Restart(ctx); err != nil {
					return map[string]string{"installed_dir": newDir}, fmt.Errorf("switched to %s, but restart failed: %w", tag, err)
				}
				logf("Restart triggered.")
			}
			return map[string]string{"installed_dir": newDir, "tag": tag}, nil
		})
	})
	writeJSON(w, http.StatusOK, preview)
}

func (s *Server) handleRollbackReleasePreview(w http.ResponseWriter, r *http.Request, session string) {
	var body struct {
		Tag     string `json:"tag"`
		Restart bool   `json:"restart"`
	}
	if err := decodeJSON(r, &body); err != nil || body.Tag == "" {
		writeErr(w, http.StatusBadRequest, "tag is required")
		return
	}
	tag := body.Tag
	restart := body.Restart
	details := fmt.Sprintf("Runs bin/basalt doctor on %s and atomically flips the current symlink back to it.", tag)
	if restart {
		details += " Active Basalt-Ada service will be restarted."
	}
	preview := s.opts.Confirm.Plan(session, confirm.Preview{
		Title:   "Rollback to " + tag,
		Details: details,
	}, func() (any, error) {
		target, err := s.opts.Releases.Rollback(context.Background(), tag)
		if err != nil {
			return nil, err
		}
		if restart && s.opts.Adapter != nil && s.opts.Adapter.Status(context.Background()).Active == "active" {
			if err := s.opts.Adapter.Restart(context.Background()); err != nil {
				return map[string]string{"target": target}, fmt.Errorf("rolled back symlink to %s, but restart failed: %w", tag, err)
			}
		}
		return map[string]string{"target": target, "tag": tag}, nil
	})
	writeJSON(w, http.StatusOK, preview)
}

func (s *Server) handleDeleteReleasePreview(w http.ResponseWriter, r *http.Request, session string) {
	var body struct {
		Tag string `json:"tag"`
	}
	if err := decodeJSON(r, &body); err != nil || body.Tag == "" {
		writeErr(w, http.StatusBadRequest, "tag is required")
		return
	}
	plan, err := s.opts.Releases.PlanDelete(body.Tag)
	if err != nil {
		code := http.StatusBadRequest
		if errors.Is(err, releases.ErrDeleteActiveVersion) {
			code = http.StatusConflict
		}
		writeErr(w, code, err.Error())
		return
	}

	reclaimMiB := float64(plan.TotalBytes) / (1 << 20)
	reclaimStr := fmt.Sprintf("%.1f MiB", reclaimMiB)
	if reclaimMiB >= 1024 {
		reclaimStr = fmt.Sprintf("%.2f GiB", reclaimMiB/1024)
	}
	details := fmt.Sprintf("Permanently removes Basalt-Ada %s (%s across %d path(s)). Active current version is unaffected.", plan.Tag, reclaimStr, len(plan.Paths))
	preview := s.opts.Confirm.Plan(session, confirm.Preview{
		Title:   "Delete Basalt-Ada " + plan.Tag,
		Details: details,
		Paths:   plan.Paths,
		Meta:    plan,
	}, func() (any, error) {
		if err := s.opts.Releases.DeleteVersion(plan.Tag, plan); err != nil {
			return nil, err
		}
		return map[string]any{"deleted": plan.Paths, "tag": plan.Tag}, nil
	})
	writeJSON(w, http.StatusOK, preview)
}

func (s *Server) handleListJobs(w http.ResponseWriter, _ *http.Request, _ string) {
	writeJSON(w, http.StatusOK, map[string]any{"jobs": s.opts.Jobs.List()})
}

func (s *Server) handleGetJob(w http.ResponseWriter, r *http.Request, _ string) {
	id := r.PathValue("id")
	snap, logs, ok := s.opts.Jobs.Get(id)
	if !ok {
		writeErr(w, http.StatusNotFound, "job not found")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"job": snap, "logs": logs})
}

func (s *Server) handleJobEvents(w http.ResponseWriter, r *http.Request, _ string) {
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

func (s *Server) handleCancelJob(w http.ResponseWriter, r *http.Request, _ string) {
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
