package studio

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestHFValidationAndArgs(t *testing.T) {
	if err := ValidateHFRepo("jesdga/Qwen4-35B-A3B-Basalt"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if err := ValidateHFRepo("../evil"); err == nil {
		t.Fatal("expected traversal repo to fail")
	}
	if err := ValidateHFFile("model.txt"); err == nil {
		t.Fatal("expected unsupported extension to fail")
	}
	if err := ValidateHFFile("model.gguf"); err != nil {
		t.Fatalf("expected .gguf to be allowed: %v", err)
	}
	args, err := BuildHFDownloadArgs("jesdga/Qwen4-35B-A3B-Basalt", []string{"Qwen4.basalt"}, "/tmp/models")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"tool", "run", "--from", "huggingface-hub", "hf", "download", "jesdga/Qwen4-35B-A3B-Basalt", "Qwen4.basalt", "--local-dir", "/tmp/models"}
	if !slices.Equal(args, want) {
		t.Fatalf("args=%v want=%v", args, want)
	}
}

func TestScanGGUFsAndBundledResolution(t *testing.T) {
	dir := t.TempDir()
	// Verify bundled convert.py is preferred automatically
	bundled := filepath.Join(dir, "current", "tools", "convert", "convert.py")
	_ = os.MkdirAll(filepath.Dir(bundled), 0o755)
	_ = os.WriteFile(bundled, []byte("# bundled"), 0o644)

	got, err := ResolveConvertScript("", filepath.Join(dir, "state"), dir)
	if err != nil || got != bundled {
		t.Fatalf("expected bundled convert.py, got %q err=%v", got, err)
	}

	s1 := filepath.Join(dir, "Model-Q4-00001-of-00002.gguf")
	s2 := filepath.Join(dir, "Model-Q4-00002-of-00002.gguf")
	ng := filepath.Join(dir, "Model-ngram-Q8_0.gguf")
	mm := filepath.Join(dir, "mmproj-BF16.gguf")
	basePack := filepath.Join(dir, "base.basalt")
	for _, f := range []string{s1, s2, ng, mm, basePack} {
		_ = os.WriteFile(f, make([]byte, 128), 0o644)
	}

	entries, err := ScanGGUFs(dir)
	if err != nil || len(entries) != 3 {
		t.Fatalf("ScanGGUFs: entries=%+v err=%v", entries, err)
	}

	args, _, err := BuildConvertArgs(bundled, dir, ConvertRequest{
		PrimaryGGUF:  s1,
		ExtraGGUFs:   []string{ng},
		SectionsFrom: basePack,
		CompatBF16:   true,
		PleQ:         "q8_0",
		OutName:      "out.basalt",
	}, true)
	if err != nil {
		t.Fatalf("BuildConvertArgs: %v", err)
	}
	ggufCount := 0
	for _, a := range args {
		if a == "--gguf" {
			ggufCount++
		}
	}
	if ggufCount != 2 {
		t.Fatalf("expected 2 --gguf flags, got %d in %v", ggufCount, args)
	}

	fakePy := filepath.Join(dir, "fake_py.sh")
	_ = os.WriteFile(fakePy, []byte("#!/bin/sh\necho 'dry run: 12 sections, 1073741824 bytes (1.000 GiB) -> "+filepath.Join(dir, "out.basalt")+"'\n"), 0o755)
	rep, err := RunDryRun(context.Background(), fakePy, bundled, dir, ConvertRequest{
		PrimaryGGUF: s1,
		NoVision:    true,
		OutName:     "out.basalt",
	})
	if err != nil || !rep.OK || rep.Sections != 12 {
		t.Fatalf("RunDryRun: rep=%+v err=%v", rep, err)
	}
}
