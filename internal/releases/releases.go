package releases

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ThatMingo/basalt-companion/internal/config"
	"github.com/ThatMingo/basalt-companion/internal/jobs"
	"github.com/ThatMingo/basalt-companion/internal/studio"
)

const (
	DefaultAPIBase      = "https://api.github.com"
	DefaultDownloadBase = "https://github.com"
	RepoPath            = "KurrynDev13/Basalt-Ada"
	CacheTTL            = 15 * time.Minute
	MaxArchiveBytes     = 512 << 20
)

var (
	validTagRe             = regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+(?:-[0-9A-Za-z.]+)?$`)
	dirTagRe               = regexp.MustCompile(`^basalt-(?:ada-)?(v[0-9]+\.[0-9]+\.[0-9]+(?:-[0-9A-Za-z.]+)?)-linux-x64$`)
	sha256HexRe            = regexp.MustCompile(`^[0-9a-f]{64}$`)
	ErrDeleteActiveVersion = errors.New("cannot delete the active current Basalt-Ada version")
)

type ReleaseInfo struct {
	Tag         string    `json:"tag"`
	Name        string    `json:"name"`
	PublishedAt time.Time `json:"published_at"`
	HTMLURL     string    `json:"html_url"`
	AssetName   string    `json:"asset_name"`
	AssetURL    string    `json:"asset_url"`
	AssetSize   int64     `json:"asset_size"`
	AssetSHA256 string    `json:"asset_sha256,omitempty"`
}

type InstalledVersion struct {
	Tag     string    `json:"tag"`
	Path    string    `json:"path"`
	Active  bool      `json:"active"`
	Bytes   uint64    `json:"bytes,omitempty"`
	ModTime time.Time `json:"mod_time"`
}

type LocalState struct {
	InstallRoot   string             `json:"install_root"`
	CurrentLink   string             `json:"current_link"`
	CurrentTarget string             `json:"current_target,omitempty"`
	CurrentTag    string             `json:"current_tag,omitempty"`
	EngineVersion string             `json:"engine_version,omitempty"`
	Installed     []InstalledVersion `json:"installed"`
	Releases      []ReleaseInfo      `json:"releases,omitempty"`
	CheckedAt     *time.Time         `json:"checked_at,omitempty"`
}

type Manager struct {
	InstallRoot  string
	ConfigPath   string
	APIBase      string
	DownloadBase string
	UVBin        string // optional override for tests

	mu           sync.Mutex
	cached       []ReleaseInfo
	checkedAt    time.Time
	verCachePath string
	verCacheTime time.Time
	verCacheVal  string
}

func NewManager(installRoot, configPath string) *Manager {
	return &Manager{
		InstallRoot:  filepath.Clean(installRoot),
		ConfigPath:   configPath,
		APIBase:      DefaultAPIBase,
		DownloadBase: DefaultDownloadBase,
	}
}

func (m *Manager) apiBase() string {
	if m.APIBase != "" {
		return strings.TrimRight(m.APIBase, "/")
	}
	return DefaultAPIBase
}

func (m *Manager) downloadBase() string {
	if m.DownloadBase != "" {
		return strings.TrimRight(m.DownloadBase, "/")
	}
	return DefaultDownloadBase
}

// CurrentBinary returns `<install-root>/current/bin/basalt`, falling back to flat `<install-root>/bin/basalt`.
func (m *Manager) CurrentBinary() string {
	if m.InstallRoot == "" {
		return ""
	}
	for _, cand := range []string{
		filepath.Join(m.InstallRoot, "current", "bin", "basalt"),
		filepath.Join(m.InstallRoot, "bin", "basalt"),
	} {
		if info, err := os.Stat(cand); err == nil && !info.IsDir() {
			return cand
		}
	}
	return ""
}

// cachedEngineVersion avoids shelling out `bin/basalt --version` on every refresh.
func (m *Manager) cachedEngineVersion(bin string) string {
	realBin, err := filepath.EvalSymlinks(bin)
	if err != nil {
		realBin = bin
	}
	info, err := os.Stat(realBin)
	if err != nil {
		return ""
	}

	m.mu.Lock()
	if m.verCachePath == realBin && m.verCacheTime.Equal(info.ModTime()) && m.verCacheVal != "" {
		val := m.verCacheVal
		m.mu.Unlock()
		return val
	}
	m.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	out, err := exec.CommandContext(ctx, bin, "--version").Output()
	cancel()
	if err != nil {
		return ""
	}
	val := strings.TrimSpace(string(out))
	m.mu.Lock()
	m.verCachePath = realBin
	m.verCacheTime = info.ModTime()
	m.verCacheVal = val
	m.mu.Unlock()
	return val
}

// InspectLocal reads the local installation state without hitting GitHub.
func (m *Manager) InspectLocal() LocalState {
	st := LocalState{
		InstallRoot: m.InstallRoot,
		CurrentLink: filepath.Join(m.InstallRoot, "current"),
	}
	if target, err := filepath.EvalSymlinks(st.CurrentLink); err == nil {
		st.CurrentTarget = target
		st.CurrentTag = extractTagFromDir(filepath.Base(target))
	} else if _, err := os.Stat(filepath.Join(m.InstallRoot, "bin", "basalt")); err == nil {
		// Flat install directly in InstallRoot
		st.CurrentTarget = m.InstallRoot
		st.CurrentTag = "local"
	}

	if bin := m.CurrentBinary(); bin != "" {
		st.EngineVersion = m.cachedEngineVersion(bin)
	}
	st.Installed = m.listInstalled(st.CurrentTarget)

	m.mu.Lock()
	if !m.checkedAt.IsZero() && time.Since(m.checkedAt) < CacheTTL {
		st.Releases = slices.Clone(m.cached)
		t := m.checkedAt
		st.CheckedAt = &t
	}
	m.mu.Unlock()
	return st
}

func (m *Manager) listInstalled(currentTarget string) []InstalledVersion {
	if m.InstallRoot == "" {
		return nil
	}
	entries, err := os.ReadDir(m.InstallRoot)
	if err != nil {
		return nil
	}
	var out []InstalledVersion
	for _, e := range entries {
		if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		tag := extractTagFromDir(e.Name())
		if tag == "" {
			continue
		}
		full := filepath.Join(m.InstallRoot, e.Name())
		if _, err := os.Stat(filepath.Join(full, "bin", "basalt")); err != nil {
			continue
		}
		var mod time.Time
		if info, err := e.Info(); err == nil {
			mod = info.ModTime()
		}
		realFull, err := filepath.EvalSymlinks(full)
		if err != nil {
			realFull = full
		}
		out = append(out, InstalledVersion{
			Tag:     tag,
			Path:    full,
			Active:  currentTarget != "" && realFull == currentTarget,
			ModTime: mod,
		})
	}
	slices.SortFunc(out, func(a, b InstalledVersion) int {
		if a.ModTime.Equal(b.ModTime) {
			return strings.Compare(b.Tag, a.Tag)
		}
		if b.ModTime.After(a.ModTime) {
			return 1
		}
		return -1
	})
	return out
}

func extractTagFromDir(base string) string {
	if m := dirTagRe.FindStringSubmatch(base); m != nil {
		return m[1]
	}
	if validTagRe.MatchString(base) {
		return base
	}
	return ""
}

// CheckReleases fetches recent Linux x64 releases from GitHub and updates the cache.
func (m *Manager) CheckReleases(ctx context.Context) ([]ReleaseInfo, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	endpoint := m.apiBase() + "/repos/" + RepoPath + "/releases?per_page=10"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "basalt-companion")

	resp, err := (&http.Client{Timeout: 15 * time.Second}).Do(req)
	if err != nil {
		return nil, fmt.Errorf("cannot reach GitHub releases: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GitHub API returned HTTP %d", resp.StatusCode)
	}

	var raw []struct {
		TagName     string    `json:"tag_name"`
		Name        string    `json:"name"`
		Draft       bool      `json:"draft"`
		PublishedAt time.Time `json:"published_at"`
		HTMLURL     string    `json:"html_url"`
		Assets      []struct {
			Name               string `json:"name"`
			Size               int64  `json:"size"`
			Digest             string `json:"digest"`
			BrowserDownloadURL string `json:"browser_download_url"`
		} `json:"assets"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&raw); err != nil {
		return nil, errors.New("unexpected response from GitHub releases")
	}

	var out []ReleaseInfo
	for _, r := range raw {
		if r.Draft || !validTagRe.MatchString(r.TagName) {
			continue
		}
		for _, a := range r.Assets {
			if !strings.HasSuffix(a.Name, "-linux-x64.tar.gz") || !strings.HasPrefix(a.Name, "basalt-") {
				continue
			}
			info := ReleaseInfo{
				Tag:         r.TagName,
				Name:        r.Name,
				PublishedAt: r.PublishedAt,
				HTMLURL:     r.HTMLURL,
				AssetName:   a.Name,
				AssetURL:    a.BrowserDownloadURL,
				AssetSize:   a.Size,
			}
			if strings.HasPrefix(a.Digest, "sha256:") {
				d := strings.TrimPrefix(a.Digest, "sha256:")
				if sha256HexRe.MatchString(d) {
					info.AssetSHA256 = d
				}
			}
			out = append(out, info)
			break
		}
	}

	m.mu.Lock()
	m.cached = slices.Clone(out)
	m.checkedAt = time.Now()
	m.mu.Unlock()
	return out, nil
}

// Install downloads, verifies, unpacks, runs `uv sync --locked` + `bin/basalt doctor`,
// and atomically flips `current`. Cleans up completely on any failure.
func (m *Manager) Install(ctx context.Context, tag string, logf func(string, ...any)) (string, error) {
	if !validTagRe.MatchString(tag) {
		return "", fmt.Errorf("invalid release tag: %q", tag)
	}
	if m.InstallRoot == "" {
		return "", errors.New("install root is not configured")
	}
	rel, err := m.findRelease(ctx, tag)
	if err != nil {
		return "", err
	}
	uvBin := m.UVBin
	if uvBin == "" {
		uvBin, err = studio.ResolveUV()
		if err != nil {
			return "", err
		}
	}

	if err := os.MkdirAll(m.InstallRoot, 0o755); err != nil {
		return "", err
	}
	stagingDir, err := os.MkdirTemp(m.InstallRoot, ".staging-"+tag+"-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(stagingDir)

	archivePath := filepath.Join(stagingDir, rel.AssetName)
	logf("Downloading %s (%d MiB)…", rel.AssetName, rel.AssetSize/(1<<20))
	gotSHA, err := downloadAndHash(ctx, rel.AssetURL, archivePath, MaxArchiveBytes)
	if err != nil {
		return "", err
	}
	logf("Downloaded archive SHA-256: %s", gotSHA)
	if rel.AssetSHA256 != "" {
		if gotSHA != rel.AssetSHA256 {
			return "", fmt.Errorf("SHA-256 mismatch: got %s want %s", gotSHA, rel.AssetSHA256)
		}
		logf("Verified SHA-256 against GitHub digest")
	}

	logf("Unpacking archive…")
	unpackedRoot, err := untarGz(archivePath, filepath.Join(stagingDir, "extract"))
	if err != nil {
		return "", fmt.Errorf("failed to unpack archive: %w", err)
	}
	if _, err := os.Stat(filepath.Join(unpackedRoot, "bin", "basalt")); err != nil {
		return "", errors.New("unpacked archive is missing bin/basalt")
	}

	// Stage into finalDir (keeping any existing same-tag copy inside stagingDir so we can restore on failure and never leak .prev-* dirs).
	finalDir := filepath.Join(m.InstallRoot, fmt.Sprintf("basalt-%s-linux-x64", tag))
	savedPrev := ""
	if _, err := os.Stat(finalDir); err == nil {
		savedPrev = filepath.Join(stagingDir, "previous-copy")
		if err := os.Rename(finalDir, savedPrev); err != nil {
			return "", fmt.Errorf("cannot move existing %s aside: %w", finalDir, err)
		}
	}
	restoreOnErr := func() {
		_ = os.RemoveAll(finalDir)
		if savedPrev != "" {
			_ = os.Rename(savedPrev, finalDir)
		}
	}

	if err := os.Rename(unpackedRoot, finalDir); err != nil {
		restoreOnErr()
		return "", fmt.Errorf("failed to place unpacked release at %s: %w", finalDir, err)
	}

	logf("Running %s sync --locked in %s…", uvBin, finalDir)
	uvCmd := exec.Command(uvBin, "sync", "--locked")
	uvCmd.Dir = finalDir
	if err := jobs.StreamCommand(ctx, uvCmd, logf); err != nil {
		restoreOnErr()
		return "", fmt.Errorf("uv sync --locked failed (cleaned up): %w", err)
	}

	candidateBin := filepath.Join(finalDir, "bin", "basalt")
	logf("Running %s doctor preflight gate…", candidateBin)
	if err := runDoctorGate(ctx, candidateBin, m.ConfigPath, logf); err != nil {
		restoreOnErr()
		return "", fmt.Errorf("new release failed basalt doctor gate (cleaned up, current unchanged): %w", err)
	}

	if err := FlipCurrentSymlink(m.InstallRoot, finalDir); err != nil {
		restoreOnErr()
		return "", fmt.Errorf("failed to update current symlink: %w", err)
	}
	logf("Switched current -> %s", finalDir)
	return finalDir, nil
}

// Rollback verifies an already-installed version with basalt doctor and flips `current`.
func (m *Manager) Rollback(ctx context.Context, tag string) (string, error) {
	if !validTagRe.MatchString(tag) {
		return "", fmt.Errorf("invalid release tag: %q", tag)
	}
	st := m.InspectLocal()
	var target string
	for _, iv := range st.Installed {
		if iv.Tag == tag {
			target = iv.Path
			break
		}
	}
	if target == "" {
		return "", fmt.Errorf("installed version %s not found under %s", tag, m.InstallRoot)
	}
	if err := runDoctorGate(ctx, filepath.Join(target, "bin", "basalt"), m.ConfigPath, func(string, ...any) {}); err != nil {
		return "", fmt.Errorf("rollback target %s failed basalt doctor: %w", tag, err)
	}
	if err := FlipCurrentSymlink(m.InstallRoot, target); err != nil {
		return "", err
	}
	return target, nil
}

// DeleteVersion removes a non-active installed version (and any matching leftover .tar.gz).
func (m *Manager) DeleteVersion(tag string) ([]string, error) {
	if !validTagRe.MatchString(tag) {
		return nil, fmt.Errorf("invalid release tag: %q", tag)
	}
	realRoot, err := filepath.EvalSymlinks(m.InstallRoot)
	if err != nil {
		return nil, err
	}
	st := m.InspectLocal()
	var match *InstalledVersion
	for i := range st.Installed {
		if st.Installed[i].Tag == tag {
			match = &st.Installed[i]
			break
		}
	}
	if match == nil {
		return nil, fmt.Errorf("installed version %s not found", tag)
	}
	if match.Active || st.CurrentTag == tag {
		return nil, ErrDeleteActiveVersion
	}
	realDir, err := filepath.EvalSymlinks(match.Path)
	if err != nil {
		return nil, err
	}
	rel, err := filepath.Rel(realRoot, realDir)
	if err != nil || rel == "." || strings.HasPrefix(rel, "..") {
		return nil, errors.New("version directory escapes install root")
	}
	if st.CurrentTarget != "" && realDir == st.CurrentTarget {
		return nil, ErrDeleteActiveVersion
	}

	if err := os.RemoveAll(match.Path); err != nil {
		return nil, err
	}
	deleted := []string{match.Path}

	// Clean any matching leftover tarball directly inside InstallRoot.
	tarCand := filepath.Join(m.InstallRoot, fmt.Sprintf("basalt-%s-linux-x64.tar.gz", tag))
	if info, err := os.Lstat(tarCand); err == nil && info.Mode().IsRegular() {
		if err := os.Remove(tarCand); err == nil {
			deleted = append(deleted, tarCand)
		}
	}
	return deleted, nil
}

// FlipCurrentSymlink atomically replaces <installRoot>/current via sibling temp symlink + rename.
func FlipCurrentSymlink(installRoot, targetDir string) error {
	cleanTarget, err := filepath.Abs(targetDir)
	if err != nil {
		return err
	}
	tmpLink := filepath.Join(installRoot, ".current.new-"+strings.ToLower(rand.Text()[:8]))
	if err := os.Symlink(cleanTarget, tmpLink); err != nil {
		return err
	}
	if err := os.Rename(tmpLink, filepath.Join(installRoot, "current")); err != nil {
		_ = os.Remove(tmpLink)
		return err
	}
	return nil
}

func (m *Manager) findRelease(ctx context.Context, tag string) (ReleaseInfo, error) {
	m.mu.Lock()
	cached := slices.Clone(m.cached)
	m.mu.Unlock()
	for _, r := range cached {
		if r.Tag == tag {
			return r, nil
		}
	}
	fresh, err := m.CheckReleases(ctx)
	if err != nil {
		return ReleaseInfo{}, err
	}
	for _, r := range fresh {
		if r.Tag == tag {
			return r, nil
		}
	}
	return ReleaseInfo{}, fmt.Errorf("release %s with Linux x64 archive not found", tag)
}

func downloadAndHash(ctx context.Context, urlStr, dstPath string, limit int64) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, urlStr, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "basalt-companion")
	resp, err := (&http.Client{Timeout: 15 * time.Minute}).Do(req)
	if err != nil {
		return "", fmt.Errorf("download failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("download returned HTTP %d", resp.StatusCode)
	}
	f, err := os.OpenFile(dstPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return "", err
	}
	defer f.Close()

	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, h), io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return "", err
	}
	if n > limit {
		return "", errors.New("release archive exceeds size limit")
	}
	if err := f.Sync(); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func untarGz(archivePath, extractDir string) (string, error) {
	f, err := os.Open(archivePath)
	if err != nil {
		return "", err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return "", err
	}
	defer gz.Close()

	if err := os.MkdirAll(extractDir, 0o755); err != nil {
		return "", err
	}
	cleanBase := filepath.Clean(extractDir)
	tr := tar.NewReader(gz)
	topDirs := make(map[string]bool)

	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return "", err
		}
		name := filepath.Clean(hdr.Name)
		if name == "." || name == "" {
			continue
		}
		target := filepath.Join(cleanBase, name)
		rel, err := filepath.Rel(cleanBase, target)
		if err != nil || strings.HasPrefix(rel, "..") || filepath.IsAbs(name) {
			return "", fmt.Errorf("unsafe archive entry: %q", hdr.Name)
		}
		if parts := strings.Split(name, string(filepath.Separator)); len(parts) > 0 && parts[0] != "" {
			topDirs[parts[0]] = true
		}

		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o755); err != nil {
				return "", err
			}
		case tar.TypeReg, tar.TypeRegA:
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return "", err
			}
			mode := fs.FileMode(0o644)
			if hdr.Mode&0o111 != 0 {
				mode = 0o755
			}
			out, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
			if err != nil {
				return "", err
			}
			if _, err := io.CopyN(out, tr, hdr.Size); err != nil {
				out.Close()
				return "", err
			}
			if err := out.Close(); err != nil {
				return "", err
			}
		case tar.TypeSymlink:
			if filepath.IsAbs(hdr.Linkname) {
				return "", fmt.Errorf("absolute symlink refused: %q", hdr.Name)
			}
			resolved := filepath.Clean(filepath.Join(filepath.Dir(target), hdr.Linkname))
			if r, err := filepath.Rel(cleanBase, resolved); err != nil || strings.HasPrefix(r, "..") {
				return "", fmt.Errorf("escaping symlink refused: %q -> %q", hdr.Name, hdr.Linkname)
			}
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return "", err
			}
			if err := os.Symlink(hdr.Linkname, target); err != nil {
				return "", err
			}
		}
	}

	if len(topDirs) == 1 {
		for d := range topDirs {
			cand := filepath.Join(cleanBase, d)
			if info, err := os.Stat(cand); err == nil && info.IsDir() {
				return cand, nil
			}
		}
	}
	return cleanBase, nil
}

func runDoctorGate(ctx context.Context, basaltBin, configPath string, logf func(string, ...any)) error {
	args := []string{"doctor", "--json"}
	if configPath != "" {
		if _, err := os.Stat(configPath); err == nil {
			args = append(args, "--config", configPath)
		}
	}
	dctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	out, err := exec.CommandContext(dctx, basaltBin, args...).CombinedOutput()
	var report struct {
		OK     bool                 `json:"ok"`
		Checks []config.DoctorCheck `json:"checks"`
	}
	if idx := strings.IndexByte(string(out), '{'); idx >= 0 && json.Unmarshal(out[idx:], &report) == nil && len(report.Checks) > 0 {
		var fails []string
		for _, c := range report.Checks {
			logf("doctor [%s] %s: %s", c.Status, c.ID, c.Message)
			if c.Status == "fail" {
				fails = append(fails, c.ID+": "+c.Message)
			}
		}
		if !report.OK || len(fails) > 0 {
			return errors.New(strings.Join(fails, "; "))
		}
		return nil
	}
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if msg == "" {
			msg = err.Error()
		}
		return errors.New(msg)
	}
	return nil
}
