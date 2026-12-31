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
	MaxExtractFileBytes = 512 << 20
)

var (
	validTagRe             = regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+(?:-[0-9A-Za-z.]+)?$`)
	dirTagRe               = regexp.MustCompile(`^basalt-(v[0-9]+\.[0-9]+\.[0-9]+(?:-[0-9A-Za-z.]+)?)-linux-x64$`)
	sha256HexRe            = regexp.MustCompile(`^[0-9a-f]{64}$`)
	ErrDeleteActiveVersion = errors.New("cannot delete the active current Basalt-Ada version")
)

// DeletePlan describes the exact paths and size to reclaim when deleting an old installed version.
type DeletePlan struct {
	Tag         string   `json:"tag"`
	DirPath     string   `json:"dir_path"`
	ArchivePath string   `json:"archive_path,omitempty"`
	Paths       []string `json:"paths"`
	TotalBytes  uint64   `json:"total_bytes"`
}

// ReleaseInfo summarizes a Basalt-Ada GitHub release with a Linux x64 archive.
type ReleaseInfo struct {
	Tag         string    `json:"tag"`
	Name        string    `json:"name"`
	PublishedAt time.Time `json:"published_at"`
	HTMLURL     string    `json:"html_url"`
	AssetName   string    `json:"asset_name"`
	AssetURL    string    `json:"asset_url"`
	AssetSize   int64     `json:"asset_size"`
	AssetSHA256 string    `json:"asset_sha256,omitempty"`
	ManifestURL string    `json:"manifest_url,omitempty"`
}

// InstalledVersion represents one unpacked Basalt-Ada version on disk.
type InstalledVersion struct {
	Tag     string    `json:"tag"`
	Path    string    `json:"path"`
	Active  bool      `json:"active"`
	ModTime time.Time `json:"mod_time"`
}

// LocalState describes the local Basalt-Ada installation and cached GitHub releases.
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

// Manager handles release discovery, verification, installation, atomic symlink flipping, and rollback.
type Manager struct {
	InstallRoot  string
	ConfigPath   string
	APIBase      string
	DownloadBase string
	UVBin        string // optional override for tests

	mu        sync.Mutex
	cached    []ReleaseInfo
	checkedAt time.Time
}

// NewManager constructs a release Manager for installRoot.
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

// CurrentBinary returns `<install-root>/current/bin/basalt` if present.
func (m *Manager) CurrentBinary() string {
	if m.InstallRoot == "" {
		return ""
	}
	cand := filepath.Join(m.InstallRoot, "current", "bin", "basalt")
	if info, err := os.Stat(cand); err == nil && !info.IsDir() {
		return cand
	}
	return ""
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
	} else if raw, err := os.Readlink(st.CurrentLink); err == nil {
		if !filepath.IsAbs(raw) {
			raw = filepath.Clean(filepath.Join(m.InstallRoot, raw))
		}
		st.CurrentTarget = raw
		st.CurrentTag = extractTagFromDir(filepath.Base(raw))
	}

	if bin := m.CurrentBinary(); bin != "" {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		out, err := exec.CommandContext(ctx, bin, "--version").Output()
		cancel()
		if err == nil {
			st.EngineVersion = strings.TrimSpace(string(out))
		}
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
	seen := make(map[string]bool)
	var out []InstalledVersion

	scanDir := func(dir string, nested bool) {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return
		}
		for _, e := range entries {
			if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
				continue
			}
			full := filepath.Join(dir, e.Name())
			if _, err := os.Stat(filepath.Join(full, "bin", "basalt")); err != nil {
				continue
			}
			tag := extractTagFromDir(e.Name())
			if tag == "" && nested && validTagRe.MatchString(e.Name()) {
				tag = e.Name()
			}
			if tag == "" || seen[full] {
				continue
			}
			seen[full] = true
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
	}

	// Primary flat layout: <install-root>/basalt-v*-linux-x64/
	scanDir(m.InstallRoot, false)
	// Also support optional <install-root>/versions/<tag>/ layout
	scanDir(filepath.Join(m.InstallRoot, "versions"), true)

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

	client := &http.Client{Timeout: 15 * time.Second}
	resp, err := client.Do(req)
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
		wantAsset := fmt.Sprintf("basalt-%s-linux-x64.tar.gz", r.TagName)
		expectedPrefix := m.downloadBase() + "/" + RepoPath + "/releases/download/" + r.TagName + "/"

		var info ReleaseInfo
		found := false
		for _, a := range r.Assets {
			if a.Name == wantAsset && strings.HasPrefix(a.BrowserDownloadURL, expectedPrefix) {
				info = ReleaseInfo{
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
				found = true
			}
			if a.Name == "release.json" && strings.HasPrefix(a.BrowserDownloadURL, expectedPrefix) {
				info.ManifestURL = a.BrowserDownloadURL
			}
		}
		if found {
			out = append(out, info)
		}
	}

	m.mu.Lock()
	m.cached = slices.Clone(out)
	m.checkedAt = time.Now()
	m.mu.Unlock()
	return out, nil
}

// Install downloads, verifies, unpacks, runs `uv sync --locked` + `bin/basalt doctor`, and atomically flips `current`.
func (m *Manager) Install(ctx context.Context, tag string, logf func(string, ...any)) (string, error) {
	if !validTagRe.MatchString(tag) {
		return "", fmt.Errorf("invalid release tag: %q", tag)
	}
	if m.InstallRoot == "" {
		return "", errors.New("install root is not configured")
	}

	// Find release in cache or fetch fresh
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

	// Verify against release.json manifest if present, and against GitHub asset SHA-256 digest if present.
	if rel.ManifestURL != "" {
		if wantSHA, err := fetchManifestSHA(ctx, rel.ManifestURL, rel.AssetName); err == nil && wantSHA != "" {
			if gotSHA != wantSHA {
				return "", fmt.Errorf("archive SHA-256 mismatch vs release.json: got %s want %s", gotSHA, wantSHA)
			}
			logf("Verified SHA-256 against release.json")
		}
	}
	if rel.AssetSHA256 != "" {
		if gotSHA != rel.AssetSHA256 {
			return "", fmt.Errorf("archive SHA-256 mismatch vs GitHub digest: got %s want %s", gotSHA, rel.AssetSHA256)
		}
		logf("Verified SHA-256 against GitHub release digest")
	}

	extractDir := filepath.Join(stagingDir, "extract")
	logf("Unpacking archive safely…")
	unpackedRoot, err := safeUntarGz(archivePath, extractDir)
	if err != nil {
		return "", fmt.Errorf("failed to unpack archive: %w", err)
	}
	if _, err := os.Stat(filepath.Join(unpackedRoot, "bin", "basalt")); err != nil {
		return "", errors.New("unpacked archive is missing bin/basalt")
	}

	// Move into final directory <install-root>/basalt-<tag>-linux-x64
	finalDir := filepath.Join(m.InstallRoot, fmt.Sprintf("basalt-%s-linux-x64", tag))
	if _, err := os.Stat(finalDir); err == nil {
		// Preserve any previous copy of the same tag before replacing
		backupDir := finalDir + ".prev-" + strings.ToLower(rand.Text()[:6])
		if err := os.Rename(finalDir, backupDir); err != nil {
			return "", fmt.Errorf("cannot move existing %s aside: %w", finalDir, err)
		}
		logf("Moved previous %s to %s", filepath.Base(finalDir), filepath.Base(backupDir))
	}
	if err := os.Rename(unpackedRoot, finalDir); err != nil {
		return "", fmt.Errorf("failed to place unpacked release at %s: %w", finalDir, err)
	}

	// Run uv sync --locked inside finalDir
	logf("Running %s sync --locked in %s…", uvBin, finalDir)
	uvCmd := exec.Command(uvBin, "sync", "--locked")
	uvCmd.Dir = finalDir
	if err := jobs.StreamCommand(ctx, uvCmd, logf); err != nil {
		return "", fmt.Errorf("uv sync --locked failed: %w", err)
	}

	// Run bin/basalt doctor --json --config <config> as hard gate before flipping `current`
	candidateBin := filepath.Join(finalDir, "bin", "basalt")
	logf("Running %s doctor preflight gate…", candidateBin)
	if err := runDoctorGate(ctx, candidateBin, m.ConfigPath, logf); err != nil {
		return "", fmt.Errorf("new release failed basalt doctor gate (current symlink unchanged): %w", err)
	}

	// Atomically flip `current` symlink
	if err := FlipCurrentSymlink(m.InstallRoot, finalDir); err != nil {
		return "", fmt.Errorf("failed to update current symlink: %w", err)
	}
	logf("Atomically switched current -> %s", finalDir)
	return finalDir, nil
}

// Rollback verifies an already-installed version with basalt doctor and atomically flips `current`.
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
	candidateBin := filepath.Join(target, "bin", "basalt")
	if err := runDoctorGate(ctx, candidateBin, m.ConfigPath, func(string, ...any) {}); err != nil {
		return "", fmt.Errorf("rollback target %s failed basalt doctor: %w", tag, err)
	}
	if err := FlipCurrentSymlink(m.InstallRoot, target); err != nil {
		return "", err
	}
	return target, nil
}

// PlanDelete validates that tag refers to a non-active installed version strictly inside InstallRoot
// and returns the exact directory (plus any matching leftover .tar.gz archive) and total bytes to reclaim.
func (m *Manager) PlanDelete(tag string) (DeletePlan, error) {
	if !validTagRe.MatchString(tag) {
		return DeletePlan{}, fmt.Errorf("invalid release tag: %q", tag)
	}
	if m.InstallRoot == "" {
		return DeletePlan{}, errors.New("install root is not configured")
	}

	realRoot, err := filepath.EvalSymlinks(m.InstallRoot)
	if err != nil {
		return DeletePlan{}, fmt.Errorf("cannot resolve install root: %w", err)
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
		return DeletePlan{}, fmt.Errorf("installed version %s not found under %s", tag, m.InstallRoot)
	}
	if match.Active || (st.CurrentTag != "" && st.CurrentTag == tag) {
		return DeletePlan{}, ErrDeleteActiveVersion
	}

	dirPath := filepath.Clean(match.Path)
	linfo, err := os.Lstat(dirPath)
	if err != nil {
		return DeletePlan{}, err
	}
	if !linfo.IsDir() || linfo.Mode()&os.ModeSymlink != 0 {
		return DeletePlan{}, errors.New("refusing to delete non-directory or symlinked version entry")
	}
	realDir, err := filepath.EvalSymlinks(dirPath)
	if err != nil {
		return DeletePlan{}, err
	}
	if !isStrictSubpath(realRoot, realDir) {
		return DeletePlan{}, errors.New("version directory escapes install root")
	}
	if st.CurrentTarget != "" && realDir == st.CurrentTarget {
		return DeletePlan{}, ErrDeleteActiveVersion
	}

	plan := DeletePlan{
		Tag:        tag,
		DirPath:    dirPath,
		Paths:      []string{dirPath},
		TotalBytes: walkSize(dirPath),
	}

	// Include any matching leftover basalt-<tag>-linux-x64.tar.gz directly inside InstallRoot.
	archiveCand := filepath.Join(m.InstallRoot, fmt.Sprintf("basalt-%s-linux-x64.tar.gz", tag))
	if ainfo, err := os.Lstat(archiveCand); err == nil && ainfo.Mode().IsRegular() {
		if realArch, err := filepath.EvalSymlinks(archiveCand); err == nil && isStrictSubpath(realRoot, realArch) {
			plan.ArchivePath = archiveCand
			plan.Paths = append(plan.Paths, archiveCand)
			plan.TotalBytes += uint64(max(ainfo.Size(), 0))
		}
	}

	return plan, nil
}

// DeleteVersion re-verifies the delete plan (ensuring the version did not become active or change)
// and removes the exact previewed directory and optional archive.
func (m *Manager) DeleteVersion(tag string, expected DeletePlan) error {
	current, err := m.PlanDelete(tag)
	if err != nil {
		return err
	}
	if current.DirPath != expected.DirPath || current.ArchivePath != expected.ArchivePath {
		return errors.New("version files changed since preview; preview again before deleting")
	}
	if err := os.RemoveAll(current.DirPath); err != nil {
		return fmt.Errorf("failed to remove %s: %w", current.DirPath, err)
	}
	if current.ArchivePath != "" {
		if err := os.Remove(current.ArchivePath); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("removed version directory, but failed to remove archive %s: %w", current.ArchivePath, err)
		}
	}
	return nil
}

func isStrictSubpath(root, target string) bool {
	rel, err := filepath.Rel(root, target)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return false
	}
	return true
}

func walkSize(root string) uint64 {
	var total uint64
	_ = filepath.WalkDir(root, func(_ string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		if info, e := d.Info(); e == nil {
			total += uint64(max(info.Size(), 0))
		}
		return nil
	})
	return total
}

// FlipCurrentSymlink atomically replaces <installRoot>/current via a sibling temp symlink + os.Rename.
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
	client := &http.Client{Timeout: 15 * time.Minute}
	resp, err := client.Do(req)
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

func fetchManifestSHA(ctx context.Context, manifestURL, assetName string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, manifestURL, nil)
	if err != nil {
		return "", err
	}
	client := &http.Client{Timeout: 15 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	var man struct {
		Schema int `json:"schema"`
		Assets []struct {
			Name   string `json:"name"`
			SHA256 string `json:"sha256"`
		} `json:"assets"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&man); err != nil || man.Schema != 1 {
		return "", errors.New("unrecognized release.json")
	}
	for _, a := range man.Assets {
		if a.Name == assetName && sha256HexRe.MatchString(a.SHA256) {
			return a.SHA256, nil
		}
	}
	return "", errors.New("asset not listed in release.json")
}

func safeUntarGz(archivePath, extractDir string) (string, error) {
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
		if filepath.IsAbs(name) || strings.HasPrefix(name, "..") || strings.Contains(name, string(filepath.Separator)+".."+string(filepath.Separator)) {
			return "", fmt.Errorf("unsafe archive entry path: %q", hdr.Name)
		}
		parts := strings.Split(name, string(filepath.Separator))
		if len(parts) > 0 && parts[0] != "" {
			topDirs[parts[0]] = true
		}

		target := filepath.Join(cleanBase, name)
		rel, err := filepath.Rel(cleanBase, target)
		if err != nil || strings.HasPrefix(rel, "..") {
			return "", fmt.Errorf("archive entry escapes destination: %q", hdr.Name)
		}

		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o755); err != nil {
				return "", err
			}
		case tar.TypeReg, tar.TypeRegA:
			if hdr.Size < 0 || hdr.Size > MaxExtractFileBytes {
				return "", fmt.Errorf("oversized archive entry: %q", hdr.Name)
			}
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return "", err
			}
			mode := os.FileMode(0o644)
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
				return "", fmt.Errorf("absolute symlink refused in archive: %q", hdr.Name)
			}
			resolved := filepath.Clean(filepath.Join(filepath.Dir(target), hdr.Linkname))
			if r, err := filepath.Rel(cleanBase, resolved); err != nil || strings.HasPrefix(r, "..") {
				return "", fmt.Errorf("escaping symlink refused in archive: %q -> %q", hdr.Name, hdr.Linkname)
			}
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return "", err
			}
			if err := os.Symlink(hdr.Linkname, target); err != nil {
				return "", err
			}
		default:
			// Skip PAX headers and unsupported special file types safely.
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
	cmd := exec.CommandContext(dctx, basaltBin, args...)
	out, err := cmd.CombinedOutput()
	var report struct {
		OK     bool                 `json:"ok"`
		Checks []config.DoctorCheck `json:"checks"`
	}
	idx := strings.IndexByte(string(out), '{')
	if idx >= 0 && json.Unmarshal(out[idx:], &report) == nil && len(report.Checks) > 0 {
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
