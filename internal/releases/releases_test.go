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
		hdr := &tar.Header{
			Name: name,
			Mode: spec.mode,
			Size: int64(len(spec.body)),
		}
		if err := tw.WriteHeader(hdr); err != nil {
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

func TestSafeUntarRejectsZipSlip(t *testing.T) {
	archiveBytes, _ := buildTestTarGz(t, "", map[string]struct {
		body string
		mode int64
	}{
		"../escape.txt": {body: "nope", mode: 0o644},
	})
	dir := t.TempDir()
	tarPath := filepath.Join(dir, "bad.tar.gz")
	_ = os.WriteFile(tarPath, archiveBytes, 0o600)
	if _, err := safeUntarGz(tarPath, filepath.Join(dir, "out")); err == nil {
		t.Fatal("expected zip-slip archive to be rejected")
	}
}

func TestInstallAtomicFlipAndRollback(t *testing.T) {
	installRoot := t.TempDir()

	// Seed an existing installed v0.12.0-ada.2 version + current symlink
	oldDir := filepath.Join(installRoot, "basalt-v0.12.0-ada.2-linux-x64")
	_ = os.MkdirAll(filepath.Join(oldDir, "bin"), 0o755)
	fakeBasalt := "#!/bin/sh\nif [ \"$1\" = \"--version\" ]; then echo 'v0.12.0 (oldhash)'; exit 0; fi\nif [ \"$1\" = \"doctor\" ]; then echo '{\"schema\":1,\"ok\":true,\"checks\":[{\"id\":\"driver\",\"status\":\"ok\",\"message\":\"ok\"}]}'; exit 0; fi\n"
	_ = os.WriteFile(filepath.Join(oldDir, "bin", "basalt"), []byte(fakeBasalt), 0o755)
	if err := FlipCurrentSymlink(installRoot, oldDir); err != nil {
		t.Fatal(err)
	}

	// Build a real tar.gz for v0.12.0-ada.3
	newBasalt := "#!/bin/sh\nif [ \"$1\" = \"--version\" ]; then echo 'v0.12.0 (newhash)'; exit 0; fi\nif [ \"$1\" = \"doctor\" ]; then echo '{\"schema\":1,\"ok\":true,\"checks\":[{\"id\":\"driver\",\"status\":\"ok\",\"message\":\"ok\"}]}'; exit 0; fi\n"
	archiveBytes, archiveSHA := buildTestTarGz(t, "basalt-v0.12.0-ada.3-linux-x64", map[string]struct {
		body string
		mode int64
	}{
		"bin/basalt":     {body: newBasalt, mode: 0o755},
		"pyproject.toml": {body: "[project]\nname='basalt'\n", mode: 0o644},
		"uv.lock":        {body: "version = 1\n", mode: 0o644},
	})

	fakeUV := filepath.Join(t.TempDir(), "uv")
	_ = os.WriteFile(fakeUV, []byte("#!/bin/sh\necho 'synced locked'\nexit 0\n"), 0o755)

	var srvURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/" + RepoPath + "/releases":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{
					"tag_name": "v0.12.0-ada.3",
					"name":     "Basalt-Ada v0.12.0-ada.3",
					"assets": []map[string]any{
						{
							"name":                 "basalt-v0.12.0-ada.3-linux-x64.tar.gz",
							"size":                 len(archiveBytes),
							"digest":               "sha256:" + archiveSHA,
							"browser_download_url": srvURL + "/" + RepoPath + "/releases/download/v0.12.0-ada.3/basalt-v0.12.0-ada.3-linux-x64.tar.gz",
						},
					},
				},
			})
		case "/" + RepoPath + "/releases/download/v0.12.0-ada.3/basalt-v0.12.0-ada.3-linux-x64.tar.gz":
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
	if err != nil || len(rels) != 1 || rels[0].Tag != "v0.12.0-ada.3" {
		t.Fatalf("CheckReleases: rels=%+v err=%v", rels, err)
	}

	newDir, err := mgr.Install(context.Background(), "v0.12.0-ada.3", func(string, ...any) {})
	if err != nil {
		t.Fatalf("Install: %v", err)
	}
	st := mgr.InspectLocal()
	realNewDir, _ := filepath.EvalSymlinks(newDir)
	if st.CurrentTag != "v0.12.0-ada.3" || st.CurrentTarget != realNewDir || len(st.Installed) != 2 {
		t.Fatalf("unexpected state after install: %+v (want target %s)", st, realNewDir)
	}

	// 1-click Rollback back to v0.12.0-ada.2
	rolled, err := mgr.Rollback(context.Background(), "v0.12.0-ada.2")
	if err != nil {
		t.Fatalf("Rollback: %v", err)
	}
	st = mgr.InspectLocal()
	realRolled, _ := filepath.EvalSymlinks(rolled)
	if st.CurrentTag != "v0.12.0-ada.2" || st.CurrentTarget != realRolled {
		t.Fatalf("unexpected state after rollback: %+v (want target %s)", st, realRolled)
	}
}

func TestPlanAndDeleteOldVersionGuards(t *testing.T) {
	installRoot := t.TempDir()

	mkVer := func(tag string, payloadSize int) string {
		d := filepath.Join(installRoot, "basalt-"+tag+"-linux-x64")
		_ = os.MkdirAll(filepath.Join(d, "bin"), 0o755)
		_ = os.WriteFile(filepath.Join(d, "bin", "basalt"), make([]byte, payloadSize), 0o755)
		return d
	}

	activeDir := mkVer("v0.12.0-ada.3", 1024)
	oldDir := mkVer("v0.12.0-ada.2", 2048)
	leftoverTar := filepath.Join(installRoot, "basalt-v0.12.0-ada.2-linux-x64.tar.gz")
	_ = os.WriteFile(leftoverTar, make([]byte, 512), 0o644)

	if err := FlipCurrentSymlink(installRoot, activeDir); err != nil {
		t.Fatal(err)
	}

	mgr := NewManager(installRoot, "")

	// 1. Refuse path-traversal / invalid tags
	for _, bad := range []string{"", "../etc", "v0.12.0/../../tmp", "basalt-v0.12.0-ada.2-linux-x64"} {
		if _, err := mgr.PlanDelete(bad); err == nil {
			t.Fatalf("expected invalid tag %q to fail", bad)
		}
	}

	// 2. Refuse deleting the active current version
	if _, err := mgr.PlanDelete("v0.12.0-ada.3"); !errors.Is(err, ErrDeleteActiveVersion) {
		t.Fatalf("expected ErrDeleteActiveVersion for active tag, got: %v", err)
	}

	// 3. Plan delete on old non-active version includes both dir and leftover tarball
	plan, err := mgr.PlanDelete("v0.12.0-ada.2")
	if err != nil {
		t.Fatalf("PlanDelete old version: %v", err)
	}
	if plan.DirPath != oldDir || plan.ArchivePath != leftoverTar || len(plan.Paths) != 2 || plan.TotalBytes != 2048+512 {
		t.Fatalf("unexpected delete plan: %+v", plan)
	}

	// 4. TOCTOU guard: if current flips to oldDir before confirm, DeleteVersion must refuse
	if err := FlipCurrentSymlink(installRoot, oldDir); err != nil {
		t.Fatal(err)
	}
	if err := mgr.DeleteVersion("v0.12.0-ada.2", plan); !errors.Is(err, ErrDeleteActiveVersion) {
		t.Fatalf("expected ErrDeleteActiveVersion after symlink flipped, got: %v", err)
	}
	// Flip back to activeDir and confirm deletion succeeds
	if err := FlipCurrentSymlink(installRoot, activeDir); err != nil {
		t.Fatal(err)
	}
	if err := mgr.DeleteVersion("v0.12.0-ada.2", plan); err != nil {
		t.Fatalf("DeleteVersion: %v", err)
	}
	if _, err := os.Stat(oldDir); !os.IsNotExist(err) {
		t.Fatalf("expected oldDir to be deleted")
	}
	if _, err := os.Stat(leftoverTar); !os.IsNotExist(err) {
		t.Fatalf("expected leftover tarball to be deleted")
	}
	if _, err := os.Stat(activeDir); err != nil {
		t.Fatalf("activeDir must remain intact: %v", err)
	}
}
