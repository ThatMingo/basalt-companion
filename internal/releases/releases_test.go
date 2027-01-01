package releases

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func buildTestTarGz(t *testing.T, top string, files map[string]struct {
	body string
	mode int64
}) ([]byte, string) {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for rel, spec := range files {
		name := rel
		if top != "" {
			name = top + "/" + rel
		}
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: spec.mode, Size: int64(len(spec.body))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(spec.body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(buf.Bytes())
	return buf.Bytes(), hex.EncodeToString(sum[:])
}

func TestUntarRejectsZipSlip(t *testing.T) {
	archiveBytes, _ := buildTestTarGz(t, "", map[string]struct {
		body string
		mode int64
	}{"../escape.txt": {body: "nope", mode: 0o644}})
	dir := t.TempDir()
	tarPath := filepath.Join(dir, "bad.tar.gz")
	_ = os.WriteFile(tarPath, archiveBytes, 0o600)
	if _, err := untarGz(tarPath, filepath.Join(dir, "out")); err == nil {
		t.Fatal("expected zip-slip archive to be rejected")
	}
}

func TestFlatInstallDetection(t *testing.T) {
	root := t.TempDir()
	_ = os.MkdirAll(filepath.Join(root, "bin"), 0o755)
	_ = os.WriteFile(filepath.Join(root, "bin", "basalt"), []byte("#!/bin/sh\necho 'v0.12.0'\n"), 0o755)
	mgr := NewManager(root, "")
	if got := mgr.CurrentBinary(); got == "" {
		t.Fatal("expected flat binary to be detected")
	}
	st := mgr.InspectLocal()
	if st.CurrentTag != "local" || st.EngineVersion != "v0.12.0" {
		t.Fatalf("unexpected flat state: %+v", st)
	}
}

func TestInstallAtomicFlipRollbackAndDelete(t *testing.T) {
	installRoot := t.TempDir()

	oldDir := filepath.Join(installRoot, "basalt-v0.12.0-ada.2-linux-x64")
	_ = os.MkdirAll(filepath.Join(oldDir, "bin"), 0o755)
	fakeBasalt := "#!/bin/sh\nif [ \"$1\" = \"--version\" ]; then echo 'v0.12.0 (old)'; exit 0; fi\nif [ \"$1\" = \"doctor\" ]; then echo '{\"schema\":1,\"ok\":true,\"checks\":[{\"id\":\"driver\",\"status\":\"ok\",\"message\":\"ok\"}]}'; exit 0; fi\n"
	_ = os.WriteFile(filepath.Join(oldDir, "bin", "basalt"), []byte(fakeBasalt), 0o755)
	if err := FlipCurrentSymlink(installRoot, oldDir); err != nil {
		t.Fatal(err)
	}

	newBasalt := "#!/bin/sh\nif [ \"$1\" = \"--version\" ]; then echo 'v0.12.0 (new)'; exit 0; fi\nif [ \"$1\" = \"doctor\" ]; then echo '{\"schema\":1,\"ok\":true,\"checks\":[{\"id\":\"driver\",\"status\":\"ok\",\"message\":\"ok\"}]}'; exit 0; fi\n"
	archiveBytes, archiveSHA := buildTestTarGz(t, "basalt-v0.12.0-ada.3-linux-x64", map[string]struct {
		body string
		mode int64
	}{
		"bin/basalt":     {body: newBasalt, mode: 0o755},
		"pyproject.toml": {body: "[project]\nname='basalt'\n", mode: 0o644},
		"uv.lock":        {body: "version = 1\n", mode: 0o644},
	})
	fakeUV := filepath.Join(t.TempDir(), "uv")
	_ = os.WriteFile(fakeUV, []byte("#!/bin/sh\nexit 0\n"), 0o755)

	var srvURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/" + RepoPath + "/releases":
			_ = json.NewEncoder(w).Encode([]map[string]any{{
				"tag_name": "v0.12.0-ada.3",
				"name":     "Basalt-Ada v0.12.0-ada.3",
				"assets": []map[string]any{{
					"name":                 "basalt-v0.12.0-ada.3-linux-x64.tar.gz",
					"size":                 len(archiveBytes),
					"digest":               "sha256:" + archiveSHA,
					"browser_download_url": srvURL + "/dl/basalt-v0.12.0-ada.3-linux-x64.tar.gz",
				}},
			}})
		case "/dl/basalt-v0.12.0-ada.3-linux-x64.tar.gz":
			_, _ = w.Write(archiveBytes)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	srvURL = srv.URL

	mgr := NewManager(installRoot, "")
	mgr.APIBase = srv.URL
	mgr.DownloadBase = srv.URL
	mgr.UVBin = fakeUV

	rels, err := mgr.CheckReleases(context.Background())
	if err != nil || len(rels) != 1 {
		t.Fatalf("CheckReleases: rels=%+v err=%v", rels, err)
	}
	if _, err := mgr.Install(context.Background(), "v0.12.0-ada.3", func(string, ...any) {}); err != nil {
		t.Fatalf("Install: %v", err)
	}
	if st := mgr.InspectLocal(); st.CurrentTag != "v0.12.0-ada.3" || len(st.Installed) != 2 {
		t.Fatalf("unexpected state after install: %+v", st)
	}

	// Refuse deleting active version
	if _, err := mgr.DeleteVersion("v0.12.0-ada.3"); !errors.Is(err, ErrDeleteActiveVersion) {
		t.Fatalf("expected ErrDeleteActiveVersion, got %v", err)
	}
	// Delete old version + leftover tarball
	leftoverTar := filepath.Join(installRoot, "basalt-v0.12.0-ada.2-linux-x64.tar.gz")
	_ = os.WriteFile(leftoverTar, []byte("x"), 0o644)
	deleted, err := mgr.DeleteVersion("v0.12.0-ada.2")
	if err != nil || len(deleted) != 2 {
		t.Fatalf("DeleteVersion: deleted=%v err=%v", deleted, err)
	}
}
