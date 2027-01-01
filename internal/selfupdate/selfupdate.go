package selfupdate

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

const (
	DefaultAPIBase = "https://api.github.com"
	RepoPath       = "ThatMingo/basalt-companion"
	CacheTTL       = 15 * time.Minute
	MaxBinaryBytes = 64 << 20
)

type Release struct {
	Tag         string    `json:"tag"`
	Name        string    `json:"name"`
	PublishedAt time.Time `json:"published_at"`
	HTMLURL     string    `json:"html_url"`
	AssetName   string    `json:"asset_name"`
	AssetURL    string    `json:"asset_url"`
	AssetSize   int64     `json:"asset_size"`
	SHA256      string    `json:"sha256,omitempty"`
	SumsURL     string    `json:"sums_url,omitempty"`
}

type Status struct {
	CurrentVersion string     `json:"current_version"`
	Latest         *Release   `json:"latest,omitempty"`
	UpdateReady    bool       `json:"update_ready"`
	CheckedAt      *time.Time `json:"checked_at,omitempty"`
}

type Updater struct {
	Version string
	APIBase string
	GOOS    string
	GOARCH  string

	mu        sync.Mutex
	latest    *Release
	checkedAt time.Time
}

func New(version string) *Updater {
	if version == "" {
		version = "dev"
	}
	return &Updater{
		Version: version,
		APIBase: DefaultAPIBase,
		GOOS:    runtime.GOOS,
		GOARCH:  runtime.GOARCH,
	}
}

func (u *Updater) apiBase() string {
	if u.APIBase != "" {
		return strings.TrimRight(u.APIBase, "/")
	}
	return DefaultAPIBase
}

func (u *Updater) wantAsset() string {
	return fmt.Sprintf("basalt-companion-%s-%s", u.GOOS, u.GOARCH)
}

func (u *Updater) CachedStatus() Status {
	u.mu.Lock()
	defer u.mu.Unlock()
	st := Status{CurrentVersion: u.Version}
	if u.latest != nil && time.Since(u.checkedAt) < CacheTTL {
		cp := *u.latest
		st.Latest = &cp
		st.UpdateReady = cp.Tag != "" && cp.Tag != u.Version
		t := u.checkedAt
		st.CheckedAt = &t
	}
	return st
}

// Check queries GitHub for the latest basalt-companion release.
func (u *Updater) Check(ctx context.Context) (Status, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	endpoint := u.apiBase() + "/repos/" + RepoPath + "/releases/latest"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return Status{}, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "basalt-companion/"+u.Version)

	resp, err := (&http.Client{Timeout: 15 * time.Second}).Do(req)
	if err != nil {
		return Status{}, fmt.Errorf("cannot reach GitHub: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return Status{CurrentVersion: u.Version}, errors.New("no GitHub releases published yet for " + RepoPath)
	}
	if resp.StatusCode != http.StatusOK {
		return Status{}, fmt.Errorf("GitHub API returned HTTP %d", resp.StatusCode)
	}

	var raw struct {
		TagName     string    `json:"tag_name"`
		Name        string    `json:"name"`
		PublishedAt time.Time `json:"published_at"`
		HTMLURL     string    `json:"html_url"`
		Assets      []struct {
			Name               string `json:"name"`
			Size               int64  `json:"size"`
			Digest             string `json:"digest"`
			BrowserDownloadURL string `json:"browser_download_url"`
		} `json:"assets"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 2<<20)).Decode(&raw); err != nil {
		return Status{}, errors.New("unexpected GitHub release response")
	}

	want := u.wantAsset()
	var rel Release
	found := false
	for _, a := range raw.Assets {
		if a.Name == want {
			rel = Release{
				Tag:         raw.TagName,
				Name:        raw.Name,
				PublishedAt: raw.PublishedAt,
				HTMLURL:     raw.HTMLURL,
				AssetName:   a.Name,
				AssetURL:    a.BrowserDownloadURL,
				AssetSize:   a.Size,
			}
			if strings.HasPrefix(a.Digest, "sha256:") {
				rel.SHA256 = strings.TrimPrefix(a.Digest, "sha256:")
			}
			found = true
		}
		if a.Name == "SHA256SUMS" {
			rel.SumsURL = a.BrowserDownloadURL
		}
	}
	if !found {
		return Status{CurrentVersion: u.Version}, fmt.Errorf("release %s does not include %s", raw.TagName, want)
	}

	now := time.Now()
	u.mu.Lock()
	u.latest = &rel
	u.checkedAt = now
	u.mu.Unlock()

	return Status{
		CurrentVersion: u.Version,
		Latest:         &rel,
		UpdateReady:    rel.Tag != "" && rel.Tag != u.Version,
		CheckedAt:      &now,
	}, nil
}

// Apply downloads the latest binary, verifies SHA-256, and atomically replaces exePath.
func (u *Updater) Apply(ctx context.Context, exePath string) (Release, error) {
	st, err := u.Check(ctx)
	if err != nil {
		return Release{}, err
	}
	if st.Latest == nil {
		return Release{}, errors.New("no release found")
	}
	rel := *st.Latest

	wantSHA := rel.SHA256
	if wantSHA == "" && rel.SumsURL != "" {
		if s, err := fetchChecksum(ctx, rel.SumsURL, rel.AssetName); err == nil {
			wantSHA = s
		}
	}

	if exePath == "" {
		exePath, err = os.Executable()
		if err != nil {
			return Release{}, err
		}
	}
	exePath, err = filepath.EvalSymlinks(exePath)
	if err != nil {
		return Release{}, err
	}

	tmp, err := os.CreateTemp(filepath.Dir(exePath), ".basalt-companion.update-*")
	if err != nil {
		return Release{}, fmt.Errorf("cannot write next to %s: %w", exePath, err)
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rel.AssetURL, nil)
	if err != nil {
		tmp.Close()
		return Release{}, err
	}
	req.Header.Set("User-Agent", "basalt-companion/"+u.Version)
	resp, err := (&http.Client{Timeout: 5 * time.Minute}).Do(req)
	if err != nil {
		tmp.Close()
		return Release{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		tmp.Close()
		return Release{}, fmt.Errorf("download returned HTTP %d", resp.StatusCode)
	}

	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(tmp, h), io.LimitReader(resp.Body, MaxBinaryBytes+1))
	if err != nil {
		tmp.Close()
		return Release{}, err
	}
	if n > MaxBinaryBytes || n == 0 {
		tmp.Close()
		return Release{}, errors.New("downloaded binary has invalid size")
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return Release{}, err
	}
	if err := tmp.Close(); err != nil {
		return Release{}, err
	}

	gotSHA := hex.EncodeToString(h.Sum(nil))
	if wantSHA != "" && !strings.EqualFold(gotSHA, wantSHA) {
		return Release{}, fmt.Errorf("SHA-256 mismatch: got %s want %s", gotSHA, wantSHA)
	}
	if err := os.Chmod(tmpPath, 0o755); err != nil {
		return Release{}, err
	}
	if err := os.Rename(tmpPath, exePath); err != nil {
		return Release{}, err
	}
	return rel, nil
}

// TriggerSelfRestart schedules a non-blocking `systemctl --user restart basalt-companion.service`.
func TriggerSelfRestart() {
	go func() {
		time.Sleep(400 * time.Millisecond)
		_ = exec.Command("systemctl", "--user", "restart", "basalt-companion.service").Run()
	}()
}

func fetchChecksum(ctx context.Context, sumsURL, assetName string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, sumsURL, nil)
	if err != nil {
		return "", err
	}
	resp, err := (&http.Client{Timeout: 15 * time.Second}).Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 256<<10))
	if err != nil {
		return "", err
	}
	for line := range strings.SplitSeq(string(b), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 && strings.TrimPrefix(fields[1], "*") == assetName {
			return fields[0], nil
		}
	}
	return "", errors.New("asset checksum not found in SHA256SUMS")
}
