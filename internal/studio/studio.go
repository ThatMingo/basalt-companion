package studio

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ThatMingo/basalt-companion/internal/hardware"
	"github.com/ThatMingo/basalt-companion/internal/jobs"
)

const BasaltAdaRepoURL = "https://github.com/KurrynDev13/Basalt-Ada.git"

var (
	hfRepoRe    = regexp.MustCompile(`^[A-Za-z0-9._-]+/[A-Za-z0-9._-]+$`)
	ggufShardRe = regexp.MustCompile(`^(.*)-(\d{5})-of-(\d{5})\.gguf$`)
	dryRunSumRe = regexp.MustCompile(`dry run:\s+(\d+)\s+sections,\s+(\d+)\s+bytes\s+\(([0-9.]+)\s+GiB\)\s+->\s+(.+)`)
	safeOutRe   = regexp.MustCompile(`^[A-Za-z0-9._-]+\.basalt$`)
)

// HFFile represents a .basalt file listed in a Hugging Face repo.
type HFFile struct {
	Path string `json:"path"`
	Size int64  `json:"size"`
}

// GGUFEntry describes a local GGUF file (or grouped multi-part shard set).
type GGUFEntry struct {
	Path       string `json:"path"`
	Name       string `json:"name"`
	Kind       string `json:"kind"` // "model", "mmproj", "ngram"
	ShardCount int    `json:"shard_count"`
	TotalBytes int64  `json:"total_bytes"`
}

// RepoStatus reports availability of convert.py sources.
type RepoStatus struct {
	CloneDir       string `json:"clone_dir"`
	CloneAvailable bool   `json:"clone_available"`
	CloneCommit    string `json:"clone_commit,omitempty"`
	CloneDate      string `json:"clone_date,omitempty"`
	BundledPath    string `json:"bundled_path,omitempty"`
	BundledReady   bool   `json:"bundled_ready"`
	UVPath         string `json:"uv_path,omitempty"`
	PythonPath     string `json:"python_path,omitempty"`
}

// ConvertRequest describes parameters for tools/convert/convert.py.
type ConvertRequest struct {
	Source       string   `json:"source"` // "clone" or "bundled"
	PrimaryGGUF  string   `json:"primary_gguf"`
	ExtraGGUFs   []string `json:"extra_ggufs,omitempty"` // repeatable --gguf (e.g., companion ngram or extra shards)
	SectionsFrom string   `json:"sections_from,omitempty"`
	MMProj       string   `json:"mmproj,omitempty"`
	NoVision     bool     `json:"no_vision"`
	CompatBF16   bool     `json:"compat_bf16"`
	PleQ         string   `json:"ple_q,omitempty"` // "", "q8_0", "iq4_nl", "bf16"
	Name         string   `json:"name,omitempty"`
	Workers      int      `json:"workers,omitempty"`
	OutName      string   `json:"out_name"` // filename inside modelsDir (must end in .basalt)
	Force        bool     `json:"force"`
}

// DryRunReport holds parsed results from convert.py --dry-run plus disk-space verification.
type DryRunReport struct {
	OK             bool     `json:"ok"`
	Command        []string `json:"command"`
	Sections       int      `json:"sections"`
	EstimatedBytes uint64   `json:"estimated_bytes"`
	EstimatedGiB   float64  `json:"estimated_gib"`
	OutPath        string   `json:"out_path"`
	FreeBytes      uint64   `json:"free_bytes"`
	EnoughDisk     bool     `json:"enough_disk"`
	WillOverwrite  bool     `json:"will_overwrite"`
	RawOutput      string   `json:"raw_output"`
	Error          string   `json:"error,omitempty"`
}

// ResolveUV finds `uv` on PATH or in $HOME/.local/bin/uv.
func ResolveUV() (string, error) {
	if p, err := exec.LookPath("uv"); err == nil {
		return p, nil
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		cand := filepath.Join(home, ".local", "bin", "uv")
		if info, err := os.Stat(cand); err == nil && !info.IsDir() {
			return cand, nil
		}
	}
	return "", errors.New("uv not found on PATH or in ~/.local/bin/uv")
}

// ResolvePython prefers the active Basalt-Ada venv interpreter, falling back to python3.
func ResolvePython(installRoot string) string {
	if installRoot != "" {
		venvPy := filepath.Join(installRoot, "current", ".venv", "bin", "python")
		if info, err := os.Stat(venvPy); err == nil && !info.IsDir() {
			return venvPy
		}
	}
	if p, err := exec.LookPath("python3"); err == nil {
		return p
	}
	return "python3"
}

// ValidateHFRepo checks that repo has owner/name format without traversal.
func ValidateHFRepo(repo string) error {
	repo = strings.TrimSpace(repo)
	if !hfRepoRe.MatchString(repo) || strings.Contains(repo, "..") {
		return errors.New("Hugging Face repo must be in owner/name format")
	}
	return nil
}

// ValidateHFFile checks that a requested Hugging Face file is a safe relative .basalt path.
func ValidateHFFile(file string) error {
	file = strings.TrimSpace(file)
	if file == "" || strings.HasPrefix(file, "/") || strings.Contains(file, "\\") || strings.Contains(file, "..") {
		return fmt.Errorf("invalid filename: %q", file)
	}
	if !strings.HasSuffix(strings.ToLower(file), ".basalt") {
		return fmt.Errorf("only .basalt files are supported: %q", file)
	}
	return nil
}

// ListHFBasaltFiles queries the Hugging Face Hub API for .basalt files in a repository.
func ListHFBasaltFiles(ctx context.Context, apiBase, repo string) ([]HFFile, error) {
	if err := ValidateHFRepo(repo); err != nil {
		return nil, err
	}
	if apiBase == "" {
		apiBase = "https://huggingface.co"
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	endpoint := strings.TrimRight(apiBase, "/") + "/api/models/" + url.PathEscape(strings.Split(repo, "/")[0]) + "/" + url.PathEscape(strings.Split(repo, "/")[1]) + "/tree/main?recursive=true"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	if tok := os.Getenv("HF_TOKEN"); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	client := &http.Client{Timeout: 15 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("cannot reach Hugging Face Hub: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("Hugging Face Hub returned HTTP %d", resp.StatusCode)
	}
	var items []struct {
		Type string `json:"type"`
		Path string `json:"path"`
		Size int64  `json:"size"`
		LFS  *struct {
			Size int64 `json:"size"`
		} `json:"lfs"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&items); err != nil {
		return nil, errors.New("unexpected response from Hugging Face Hub")
	}
	var out []HFFile
	for _, it := range items {
		if it.Type != "file" || !strings.HasSuffix(strings.ToLower(it.Path), ".basalt") {
			continue
		}
		sz := it.Size
		if it.LFS != nil && it.LFS.Size > 0 {
			sz = it.LFS.Size
		}
		out = append(out, HFFile{Path: it.Path, Size: sz})
	}
	slices.SortFunc(out, func(a, b HFFile) int { return strings.Compare(a.Path, b.Path) })
	return out, nil
}

// BuildHFDownloadArgs builds arguments for `uv tool run --from huggingface-hub hf download ...`.
func BuildHFDownloadArgs(repo string, files []string, destDir string) ([]string, error) {
	if err := ValidateHFRepo(repo); err != nil {
		return nil, err
	}
	if len(files) == 0 {
		return nil, errors.New("select at least one .basalt file to download")
	}
	if destDir == "" {
		return nil, errors.New("models directory is not configured")
	}
	args := []string{"tool", "run", "--from", "huggingface-hub", "hf", "download", strings.TrimSpace(repo)}
	for _, f := range files {
		if err := ValidateHFFile(f); err != nil {
			return nil, err
		}
		args = append(args, strings.TrimSpace(f))
	}
	args = append(args, "--local-dir", filepath.Clean(destDir))
	return args, nil
}

// CheckDiskHeadroom verifies that destDir has at least needed + 512 MiB available.
func CheckDiskHeadroom(destDir string, needed uint64) (free uint64, ok bool) {
	disk := hardware.StatDisk(destDir)
	if disk == nil {
		return 0, true // cannot determine; allow caller to proceed with warning
	}
	const margin = 512 << 20
	return disk.AvailableBytes, disk.AvailableBytes >= needed+margin
}

// CleanLocalHFCache removes the `.cache/huggingface` metadata folder created by
// `hf download --local-dir <modelsDir>` and removes `.cache` if empty.
func CleanLocalHFCache(modelsDir string) error {
	if strings.TrimSpace(modelsDir) == "" {
		return nil
	}
	cacheDir := filepath.Join(filepath.Clean(modelsDir), ".cache")
	hfDir := filepath.Join(cacheDir, "huggingface")
	info, err := os.Lstat(hfDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return nil
	}
	if err := os.RemoveAll(hfDir); err != nil {
		return err
	}
	// Remove parent .cache only if now empty (os.Remove fails safely if non-empty).
	_ = os.Remove(cacheDir)
	return nil
}

// GetRepoStatus reports converter repo and toolchain availability.
func GetRepoStatus(stateDir, installRoot string) RepoStatus {
	cloneDir := filepath.Join(stateDir, "basalt-ada-repo")
	st := RepoStatus{
		CloneDir:   cloneDir,
		PythonPath: ResolvePython(installRoot),
	}
	if uv, err := ResolveUV(); err == nil {
		st.UVPath = uv
	}
	if _, err := os.Stat(filepath.Join(cloneDir, "tools", "convert", "convert.py")); err == nil {
		st.CloneAvailable = true
		if out, err := exec.Command("git", "-C", cloneDir, "rev-parse", "--short", "HEAD").Output(); err == nil {
			st.CloneCommit = strings.TrimSpace(string(out))
		}
		if out, err := exec.Command("git", "-C", cloneDir, "show", "-s", "--format=%cs", "HEAD").Output(); err == nil {
			st.CloneDate = strings.TrimSpace(string(out))
		}
	}
	if installRoot != "" {
		bundled := filepath.Join(installRoot, "current", "tools", "convert", "convert.py")
		if _, err := os.Stat(bundled); err == nil {
			st.BundledPath = bundled
			st.BundledReady = true
		}
	}
	return st
}

// SyncConverterRepo performs an on-demand shallow clone (or fast update) of KurrynDev13/Basalt-Ada.
func SyncConverterRepo(ctx context.Context, stateDir string, logf func(string, ...any)) (string, error) {
	cloneDir := filepath.Join(stateDir, "basalt-ada-repo")
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		return "", err
	}
	if _, err := os.Stat(filepath.Join(cloneDir, ".git")); err == nil {
		logf("Updating shallow clone at %s", cloneDir)
		if err := jobs.StreamCommand(ctx, exec.Command("git", "-C", cloneDir, "fetch", "--depth", "1", "origin"), logf); err != nil {
			return "", fmt.Errorf("git fetch failed: %w", err)
		}
		if err := jobs.StreamCommand(ctx, exec.Command("git", "-C", cloneDir, "reset", "--hard", "FETCH_HEAD"), logf); err != nil {
			return "", fmt.Errorf("git reset failed: %w", err)
		}
	} else {
		logf("Cloning %s (depth 1) into %s", BasaltAdaRepoURL, cloneDir)
		if err := jobs.StreamCommand(ctx, exec.Command("git", "clone", "--depth", "1", BasaltAdaRepoURL, cloneDir), logf); err != nil {
			return "", fmt.Errorf("git clone failed: %w", err)
		}
	}
	out, err := exec.Command("git", "-C", cloneDir, "rev-parse", "--short", "HEAD").Output()
	if err != nil {
		return "", nil
	}
	commit := strings.TrimSpace(string(out))
	logf("Converter tools ready at commit %s", commit)
	return commit, nil
}

// ScanGGUFs scans root (up to depth 2) for GGUF files, grouping multi-part shards and tagging mmproj/ngram companions.
func ScanGGUFs(root string) ([]GGUFEntry, error) {
	if root == "" {
		return nil, nil
	}
	cleanRoot := filepath.Clean(root)
	if info, err := os.Stat(cleanRoot); err != nil || !info.IsDir() {
		return nil, fmt.Errorf("directory not found: %s", cleanRoot)
	}

	type shardGroup struct {
		firstPath string
		name      string
		expected  int
		total     int64
	}
	groups := make(map[string]*shardGroup)
	var singles []GGUFEntry

	rootDepth := strings.Count(cleanRoot, string(filepath.Separator))
	_ = filepath.WalkDir(cleanRoot, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if strings.Count(path, string(filepath.Separator))-rootDepth > 2 {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(strings.ToLower(d.Name()), ".gguf") {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		if m := ggufShardRe.FindStringSubmatch(d.Name()); m != nil {
			prefix := filepath.Join(filepath.Dir(path), m[1])
			shardIdx, _ := strconv.Atoi(m[2])
			shardTotal, _ := strconv.Atoi(m[3])
			g, ok := groups[prefix]
			if !ok {
				g = &shardGroup{name: m[1] + ".gguf", expected: shardTotal}
				groups[prefix] = g
			}
			if shardIdx == 1 || g.firstPath == "" {
				g.firstPath = path
			}
			g.total += info.Size()
			return nil
		}
		singles = append(singles, GGUFEntry{
			Path:       path,
			Name:       d.Name(),
			Kind:       classifyGGUF(d.Name()),
			ShardCount: 1,
			TotalBytes: info.Size(),
		})
		return nil
	})

	out := singles
	for _, g := range groups {
		out = append(out, GGUFEntry{
			Path:       g.firstPath,
			Name:       g.name,
			Kind:       classifyGGUF(g.name),
			ShardCount: max(g.expected, 1),
			TotalBytes: g.total,
		})
	}
	slices.SortFunc(out, func(a, b GGUFEntry) int { return strings.Compare(a.Path, b.Path) })
	return out, nil
}

func classifyGGUF(name string) string {
	low := strings.ToLower(name)
	switch {
	case strings.Contains(low, "mmproj"):
		return "mmproj"
	case strings.Contains(low, "ngram") || strings.Contains(low, "engram"):
		return "ngram"
	default:
		return "model"
	}
}

// ResolveConvertScript returns the convert.py path based on requested source ("clone" or "bundled").
func ResolveConvertScript(source, stateDir, installRoot string) (string, error) {
	cloneScript := filepath.Join(stateDir, "basalt-ada-repo", "tools", "convert", "convert.py")
	bundledScript := ""
	if installRoot != "" {
		bundledScript = filepath.Join(installRoot, "current", "tools", "convert", "convert.py")
	}
	switch source {
	case "bundled":
		if bundledScript != "" {
			if _, err := os.Stat(bundledScript); err == nil {
				return bundledScript, nil
			}
		}
		return "", errors.New("bundled tools/convert/convert.py not found in current Basalt-Ada install")
	case "clone":
		if _, err := os.Stat(cloneScript); err == nil {
			return cloneScript, nil
		}
		return "", errors.New("Basalt-Ada converter repo not cloned yet; click Sync Converter Tools first")
	default:
		if _, err := os.Stat(cloneScript); err == nil {
			return cloneScript, nil
		}
		if bundledScript != "" {
			if _, err := os.Stat(bundledScript); err == nil {
				return bundledScript, nil
			}
		}
		return "", errors.New("convert.py not found; click Sync Converter Tools to shallow-clone KurrynDev13/Basalt-Ada")
	}
}

// BuildConvertArgs validates ConvertRequest and builds exact CLI flags for tools/convert/convert.py.
// Companion n-gram and additional GGUFs are passed by repeating --gguf.
func BuildConvertArgs(scriptPath, modelsDir string, req ConvertRequest, dryRun bool) ([]string, string, error) {
	if scriptPath == "" {
		return nil, "", errors.New("convert.py path is empty")
	}
	if strings.TrimSpace(req.PrimaryGGUF) == "" || !filepath.IsAbs(req.PrimaryGGUF) {
		return nil, "", errors.New("primary GGUF must be an absolute file path")
	}
	if _, err := os.Stat(req.PrimaryGGUF); err != nil {
		return nil, "", fmt.Errorf("primary GGUF not found: %s", req.PrimaryGGUF)
	}
	outName := strings.TrimSpace(req.OutName)
	if !safeOutRe.MatchString(outName) {
		return nil, "", errors.New("output filename must be a simple name ending in .basalt (letters, digits, ., _, -)")
	}
	if modelsDir == "" {
		return nil, "", errors.New("models directory is not configured")
	}
	outPath := filepath.Join(filepath.Clean(modelsDir), outName)

	// Enforce convert.py mutual exclusions up front.
	if req.SectionsFrom != "" {
		if req.MMProj != "" || req.NoVision {
			return nil, "", errors.New("--sections-from already supplies vision/drafter sections and cannot be combined with --mmproj or --no-vision")
		}
		if _, err := os.Stat(req.SectionsFrom); err != nil {
			return nil, "", fmt.Errorf("--sections-from pack not found: %s", req.SectionsFrom)
		}
	} else if req.MMProj != "" && req.NoVision {
		return nil, "", errors.New("choose either --mmproj or --no-vision, not both")
	} else if req.MMProj != "" {
		if _, err := os.Stat(req.MMProj); err != nil {
			return nil, "", fmt.Errorf("--mmproj file not found: %s", req.MMProj)
		}
	}

	args := []string{scriptPath, "--gguf", filepath.Clean(req.PrimaryGGUF)}
	for _, extra := range req.ExtraGGUFs {
		extra = strings.TrimSpace(extra)
		if extra == "" || filepath.Clean(extra) == filepath.Clean(req.PrimaryGGUF) {
			continue
		}
		if !filepath.IsAbs(extra) {
			return nil, "", fmt.Errorf("extra GGUF path must be absolute: %s", extra)
		}
		if _, err := os.Stat(extra); err != nil {
			return nil, "", fmt.Errorf("extra GGUF not found: %s", extra)
		}
		args = append(args, "--gguf", filepath.Clean(extra))
	}

	if req.SectionsFrom != "" {
		args = append(args, "--sections-from", filepath.Clean(req.SectionsFrom))
	} else if req.NoVision {
		args = append(args, "--no-vision")
	} else if req.MMProj != "" {
		args = append(args, "--mmproj", filepath.Clean(req.MMProj))
	}

	if req.CompatBF16 {
		args = append(args, "--compat-bf16")
	}
	if req.PleQ != "" {
		switch req.PleQ {
		case "q8_0", "iq4_nl", "bf16":
			args = append(args, "--ple-q", req.PleQ)
		default:
			return nil, "", fmt.Errorf("invalid --ple-q value: %q (must be q8_0, iq4_nl, or bf16)", req.PleQ)
		}
	}
	if name := strings.TrimSpace(req.Name); name != "" {
		if strings.ContainsAny(name, "\r\n") {
			return nil, "", errors.New("invalid model name")
		}
		args = append(args, "--name", name)
	}
	if req.Workers > 0 {
		args = append(args, "--workers", strconv.Itoa(min(req.Workers, 64)))
	}
	args = append(args, "--out", outPath)
	if req.Force {
		args = append(args, "--force")
	}
	if dryRun {
		args = append(args, "--dry-run")
	}
	return args, outPath, nil
}

// ParseDryRunOutput parses stdout/stderr from `convert.py --dry-run`.
func ParseDryRunOutput(out string) (sections int, bytes uint64, gib float64, outPath string, ok bool) {
	m := dryRunSumRe.FindStringSubmatch(out)
	if m == nil {
		return 0, 0, 0, "", false
	}
	sections, _ = strconv.Atoi(m[1])
	bytes, _ = strconv.ParseUint(m[2], 10, 64)
	gib, _ = strconv.ParseFloat(m[3], 64)
	outPath = strings.TrimSpace(m[4])
	return sections, bytes, gib, outPath, true
}

// RunDryRun runs convert.py --dry-run and verifies disk headroom on modelsDir.
func RunDryRun(ctx context.Context, pythonBin, scriptPath, modelsDir string, req ConvertRequest) (DryRunReport, error) {
	args, outPath, err := BuildConvertArgs(scriptPath, modelsDir, req, true)
	if err != nil {
		return DryRunReport{}, err
	}
	_, statErr := os.Stat(outPath)
	willOverwrite := statErr == nil

	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, pythonBin, args...)
	cmd.Env = append(os.Environ(), "PYTHONDONTWRITEBYTECODE=1", "PYTHONUNBUFFERED=1")
	outBytes, runErr := cmd.CombinedOutput()
	rawOut := strings.TrimSpace(string(outBytes))

	report := DryRunReport{
		Command:       append([]string{pythonBin}, args...),
		OutPath:       outPath,
		WillOverwrite: willOverwrite,
		RawOutput:     rawOut,
	}
	if runErr != nil {
		report.OK = false
		report.Error = fmt.Sprintf("dry-run failed: %v", runErr)
		return report, nil
	}

	secs, estBytes, estGiB, parsedOut, parsed := ParseDryRunOutput(rawOut)
	if parsed {
		report.Sections = secs
		report.EstimatedBytes = estBytes
		report.EstimatedGiB = estGiB
		if parsedOut != "" {
			report.OutPath = parsedOut
		}
	}
	free, enough := CheckDiskHeadroom(modelsDir, report.EstimatedBytes)
	report.FreeBytes = free
	report.EnoughDisk = enough
	report.OK = parsed && enough
	if !parsed {
		report.Error = "could not parse dry-run size estimate from convert.py output"
	} else if !enough {
		report.Error = fmt.Sprintf("insufficient free disk space: need %.2f GiB (+0.5 GiB headroom), only %.2f GiB free",
			float64(report.EstimatedBytes)/(1<<30), float64(free)/(1<<30))
	}
	return report, nil
}
