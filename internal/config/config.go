package config

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// LossyFlag describes one active quality- or thinking-truncating flag in basalt_config.json.
type LossyFlag struct {
	Scope   string `json:"scope"`   // "engine" or model alias/filename
	Key     string `json:"key"`     // flag name
	Value   any    `json:"value"`   // configured value
	Level   string `json:"level"`   // "lossy" or "note"
	Summary string `json:"summary"` // concise explanation
}

// ConfigError is one validation finding from `bin/basalt config check --json`.
type ConfigError struct {
	Path    string `json:"path,omitempty"`
	Message string `json:"message"`
}

// DoctorCheck is one check row from `bin/basalt doctor --json`.
type DoctorCheck struct {
	ID      string `json:"id"`
	Status  string `json:"status"` // ok, warn, fail
	Message string `json:"message"`
}

// PreflightResult aggregates config check, doctor, and lossy-flag inspection.
type PreflightResult struct {
	OK           bool          `json:"ok"`
	ConfigErrors []ConfigError `json:"config_errors,omitempty"`
	DoctorChecks []DoctorCheck `json:"doctor_checks,omitempty"`
	RawOutput    string        `json:"raw_output,omitempty"`
	LossyFlags   []LossyFlag   `json:"lossy_flags,omitempty"`
}

// WebConsoleInfo tells the UI whether Basalt-Ada's own console is enabled and its host/port.
type WebConsoleInfo struct {
	NoUI    bool   `json:"no_ui"`
	Host    string `json:"host"`
	Port    int    `json:"port"`
	WebHost string `json:"web_host,omitempty"`
	WebPort int    `json:"web_port,omitempty"`
}

// StripJSONC removes `//` end-of-line comments outside double-quoted JSON strings.
func StripJSONC(src []byte) []byte {
	var out bytes.Buffer
	out.Grow(len(src))
	inString := false
	escaped := false
	for i := 0; i < len(src); i++ {
		c := src[i]
		if inString {
			out.WriteByte(c)
			if escaped {
				escaped = false
			} else if c == '\\' {
				escaped = true
			} else if c == '"' {
				inString = false
			}
			continue
		}
		if c == '"' {
			inString = true
			out.WriteByte(c)
			continue
		}
		if c == '/' && i+1 < len(src) && src[i+1] == '/' {
			for i < len(src) && src[i] != '\n' {
				i++
			}
			if i < len(src) && src[i] == '\n' {
				out.WriteByte('\n')
			}
			continue
		}
		out.WriteByte(c)
	}
	return out.Bytes()
}

// Parse parses a JSON / JSONC basalt_config.json into a generic map preserving all fields.
func Parse(raw []byte) (map[string]any, error) {
	cleaned := StripJSONC(raw)
	var doc map[string]any
	dec := json.NewDecoder(bytes.NewReader(cleaned))
	dec.UseNumber()
	if err := dec.Decode(&doc); err != nil {
		return nil, fmt.Errorf("invalid JSON: %w", err)
	}
	if doc == nil {
		return nil, errors.New("config must be a JSON object")
	}
	return doc, nil
}

// Load reads and parses basalt_config.json from disk.
func Load(path string) (map[string]any, []byte, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, err
	}
	doc, err := Parse(raw)
	return doc, raw, err
}

// Format marshals a config object as pretty 2-space JSON with trailing newline.
func Format(doc map[string]any) ([]byte, error) {
	b, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(b, '\n'), nil
}

// ServerEndpoint extracts server.host and server.port (defaults: 127.0.0.1, 8080).
func ServerEndpoint(doc map[string]any) (string, int) {
	host := "127.0.0.1"
	port := 8080
	srv, _ := doc["server"].(map[string]any)
	if srv == nil {
		return host, port
	}
	if h, ok := srv["host"].(string); ok && strings.TrimSpace(h) != "" {
		host = strings.TrimSpace(h)
	}
	if p, ok := asInt(srv["port"]); ok && p > 0 {
		port = p
	}
	return host, port
}

// ConsoleInfo extracts web UI availability and listener host/port from server config.
func ConsoleInfo(doc map[string]any) WebConsoleInfo {
	host, port := ServerEndpoint(doc)
	info := WebConsoleInfo{Host: host, Port: port}
	srv, _ := doc["server"].(map[string]any)
	if srv == nil {
		return info
	}
	if b, ok := srv["no-ui"].(bool); ok {
		info.NoUI = b
	}
	if wh, ok := srv["web-host"].(string); ok && strings.TrimSpace(wh) != "" {
		info.WebHost = strings.TrimSpace(wh)
	}
	if wp, ok := asInt(srv["web-port"]); ok && wp > 0 {
		info.WebPort = wp
	}
	return info
}

// ReferencedModels maps resolved absolute .basalt paths to the config entries referencing them.
func ReferencedModels(doc map[string]any, configPath string) map[string][]string {
	refs := make(map[string][]string)
	baseDir := filepath.Dir(configPath)
	models, _ := doc["models"].([]any)
	for i, item := range models {
		entry, _ := item.(map[string]any)
		if entry == nil {
			continue
		}
		mPath, _ := entry["model"].(string)
		if mPath == "" {
			continue
		}
		resolved := mPath
		if !filepath.IsAbs(resolved) && baseDir != "" {
			resolved = filepath.Join(baseDir, resolved)
		}
		resolved = filepath.Clean(resolved)
		label, _ := entry["alias"].(string)
		if label == "" {
			label = strings.TrimSuffix(filepath.Base(resolved), ".basalt")
		}
		if label == "" {
			label = fmt.Sprintf("models[%d]", i)
		}
		refs[resolved] = append(refs[resolved], label)
	}
	return refs
}

// CustomCacheDirs collects explicit conversation-cache-dir paths from engine and model entries.
func CustomCacheDirs(doc map[string]any) []string {
	var dirs []string
	seen := make(map[string]bool)
	add := func(m map[string]any) {
		if m == nil {
			return
		}
		if d, ok := m["conversation-cache-dir"].(string); ok && strings.TrimSpace(d) != "" {
			clean := filepath.Clean(d)
			if !seen[clean] {
				seen[clean] = true
				dirs = append(dirs, clean)
			}
		}
	}
	if eng, ok := doc["engine"].(map[string]any); ok {
		add(eng)
	}
	if models, ok := doc["models"].([]any); ok {
		for _, item := range models {
			if m, ok := item.(map[string]any); ok {
				add(m)
			}
		}
	}
	return dirs
}

// InferModelsDir picks the most likely models directory from basalt_config.json or installRoot/models.
func InferModelsDir(doc map[string]any, configPath, installRoot string) string {
	if doc != nil {
		baseDir := filepath.Dir(configPath)
		if models, ok := doc["models"].([]any); ok {
			for _, item := range models {
				if entry, ok := item.(map[string]any); ok {
					if mp, ok := entry["model"].(string); ok && mp != "" {
						if !filepath.IsAbs(mp) && baseDir != "" {
							mp = filepath.Join(baseDir, mp)
						}
						return filepath.Dir(filepath.Clean(mp))
					}
				}
			}
		}
	}
	if installRoot != "" {
		return filepath.Join(installRoot, "models")
	}
	return ""
}

// DetectLossyFlags inspects engine and model entries for active lossy speed or thinking-cutoff flags.
// Semantics verified against Basalt-Ada docs/configuration/sampling.md & index.md:
//   - answer-room: 0 DISABLES thinking cutoff (lossless, NOT flagged). "auto" or N > 0 enables thinking cutoff (flagged).
//   - relaxed-drafting: true or numeric probability enables approximate draft acceptance (flagged).
//   - route-tail-skip: true or integer >= 1 skips low-ranked off-GPU experts (flagged).
//   - route-prior, prompt-replay, short-text-guard: output-changing flags (noted).
func DetectLossyFlags(doc map[string]any) []LossyFlag {
	var flags []LossyFlag
	inspect := func(scope string, m map[string]any) {
		if m == nil {
			return
		}
		if v, exists := m["answer-room"]; exists && v != nil {
			if isActiveAnswerRoom(v) {
				flags = append(flags, LossyFlag{
					Scope:   scope,
					Key:     "answer-room",
					Value:   v,
					Level:   "lossy",
					Summary: "Reserves output tokens by cutting thinking off early (set 0 to disable cutoff).",
				})
			}
		}
		if v, exists := m["relaxed-drafting"]; exists && isTruthyOrPositive(v) {
			flags = append(flags, LossyFlag{
				Scope:   scope,
				Key:     "relaxed-drafting",
				Value:   v,
				Level:   "lossy",
				Summary: "Accepts speculative drafts above probability threshold; changes sampled output.",
			})
		}
		if v, exists := m["route-tail-skip"]; exists && isTruthyOrPositive(v) {
			flags = append(flags, LossyFlag{
				Scope:   scope,
				Key:     "route-tail-skip",
				Value:   v,
				Level:   "lossy",
				Summary: "Skips low-ranked off-GPU experts; changes output.",
			})
		}
		if v, exists := m["route-prior"]; exists && isTruthyOrPositive(v) {
			flags = append(flags, LossyFlag{
				Scope:   scope,
				Key:     "route-prior",
				Value:   v,
				Level:   "note",
				Summary: "Biases router scores toward GPU-resident experts; changes output.",
			})
		}
		if v, exists := m["prompt-replay"]; exists && isTruthyOrPositive(v) {
			flags = append(flags, LossyFlag{
				Scope:   scope,
				Key:     "prompt-replay",
				Value:   v,
				Level:   "note",
				Summary: "DeepSeek prompt replay clips upper layers to tail tokens; changes output.",
			})
		}
		if v, exists := m["short-text-guard"]; exists && isTruthyOrPositive(v) {
			flags = append(flags, LossyFlag{
				Scope:   scope,
				Key:     "short-text-guard",
				Value:   v,
				Level:   "note",
				Summary: "DeepSeek short-text guard alters routing on short prompts.",
			})
		}
	}

	if eng, ok := doc["engine"].(map[string]any); ok {
		inspect("engine", eng)
	}
	if models, ok := doc["models"].([]any); ok {
		for i, item := range models {
			m, _ := item.(map[string]any)
			if m == nil {
				continue
			}
			scope, _ := m["alias"].(string)
			if scope == "" {
				if mp, ok := m["model"].(string); ok && mp != "" {
					scope = strings.TrimSuffix(filepath.Base(mp), ".basalt")
				} else {
					scope = fmt.Sprintf("models[%d]", i)
				}
			}
			inspect(scope, m)
		}
	}
	return flags
}

func isActiveAnswerRoom(v any) bool {
	switch x := v.(type) {
	case string:
		s := strings.TrimSpace(strings.ToLower(x))
		if s == "auto" {
			return true
		}
		if n, err := strconv.Atoi(s); err == nil {
			return n > 0
		}
		return false
	case json.Number:
		if n, err := x.Int64(); err == nil {
			return n > 0
		}
		if f, err := x.Float64(); err == nil {
			return f > 0
		}
		return false
	case float64:
		return x > 0
	case int:
		return x > 0
	case int64:
		return x > 0
	default:
		return false
	}
}

func isTruthyOrPositive(v any) bool {
	switch x := v.(type) {
	case bool:
		return x
	case json.Number:
		if f, err := x.Float64(); err == nil {
			return f > 0
		}
		return false
	case float64:
		return x > 0
	case int:
		return x > 0
	case int64:
		return x > 0
	case string:
		s := strings.TrimSpace(strings.ToLower(x))
		if s == "" || s == "false" || s == "off" || s == "0" {
			return false
		}
		if s == "true" || s == "on" {
			return true
		}
		if f, err := strconv.ParseFloat(s, 64); err == nil {
			return f > 0
		}
		return true
	default:
		return false
	}
}

func asInt(v any) (int, bool) {
	switch x := v.(type) {
	case json.Number:
		n, err := x.Int64()
		return int(n), err == nil
	case float64:
		return int(x), true
	case int:
		return x, true
	case string:
		n, err := strconv.Atoi(strings.TrimSpace(x))
		return n, err == nil
	default:
		return 0, false
	}
}

// ValidateCandidate writes candidate bytes beside configPath and runs both
// `bin/basalt config check --json` and `bin/basalt doctor --json --config`.
func ValidateCandidate(ctx context.Context, basaltBin, configPath string, candidate []byte) (PreflightResult, error) {
	doc, err := Parse(candidate)
	if err != nil {
		return PreflightResult{
			OK:           false,
			ConfigErrors: []ConfigError{{Message: err.Error()}},
		}, nil
	}
	res := PreflightResult{
		OK:         true,
		LossyFlags: DetectLossyFlags(doc),
	}

	if basaltBin == "" {
		return PreflightResult{
			OK:           false,
			ConfigErrors: []ConfigError{{Message: "basalt binary not found; cannot run preflight validation"}},
			LossyFlags:   res.LossyFlags,
		}, nil
	}

	dir := filepath.Dir(configPath)
	if dir == "" {
		dir = "."
	}
	tmp, err := os.CreateTemp(dir, ".basalt_config.candidate-*.json")
	if err != nil {
		return res, fmt.Errorf("failed to create candidate config file: %w", err)
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if _, err := tmp.Write(candidate); err != nil {
		tmp.Close()
		return res, err
	}
	if err := tmp.Close(); err != nil {
		return res, err
	}

	// Step 1: `bin/basalt config check <candidate> --json` (fast schema + flag check)
	checkCtx, cancel1 := context.WithTimeout(ctx, 20*time.Second)
	defer cancel1()
	checkCmd := exec.CommandContext(checkCtx, basaltBin, "config", "check", tmpPath, "--json")
	checkOut, checkErr := checkCmd.CombinedOutput()
	var checkReport struct {
		OK     bool          `json:"ok"`
		Errors []ConfigError `json:"errors"`
	}
	if json.Unmarshal(extractJSON(checkOut), &checkReport) == nil {
		res.ConfigErrors = checkReport.Errors
		if !checkReport.OK || len(checkReport.Errors) > 0 {
			res.OK = false
		}
	} else if checkErr != nil && len(bytes.TrimSpace(checkOut)) > 0 {
		// Older binaries without `config check` will still be validated by `doctor` below.
		low := strings.ToLower(string(checkOut))
		if !strings.Contains(low, "unknown") && !strings.Contains(low, "usage") {
			res.OK = false
			res.ConfigErrors = append(res.ConfigErrors, ConfigError{Message: strings.TrimSpace(string(checkOut))})
		}
	}

	// Step 2: `bin/basalt doctor --json --config <candidate>` (fallback to non-JSON)
	docCtx, cancel2 := context.WithTimeout(ctx, 30*time.Second)
	defer cancel2()
	docCmd := exec.CommandContext(docCtx, basaltBin, "doctor", "--json", "--config", tmpPath)
	docOut, docErr := docCmd.CombinedOutput()
	var docReport struct {
		OK     bool          `json:"ok"`
		Checks []DoctorCheck `json:"checks"`
	}
	if json.Unmarshal(extractJSON(docOut), &docReport) == nil && len(docReport.Checks) > 0 {
		res.DoctorChecks = docReport.Checks
		if !docReport.OK || docErr != nil {
			res.OK = false
		}
	} else {
		// Fallback for binaries without `--json`
		fbCtx, cancel3 := context.WithTimeout(ctx, 30*time.Second)
		defer cancel3()
		fbCmd := exec.CommandContext(fbCtx, basaltBin, "doctor", "--config", tmpPath)
		fbOut, fbErr := fbCmd.CombinedOutput()
		res.RawOutput = strings.TrimSpace(string(fbOut))
		if fbErr != nil {
			res.OK = false
			res.DoctorChecks = append(res.DoctorChecks, DoctorCheck{
				ID:      "doctor",
				Status:  "fail",
				Message: res.RawOutput,
			})
		} else {
			res.DoctorChecks = append(res.DoctorChecks, DoctorCheck{
				ID:      "doctor",
				Status:  "ok",
				Message: "basalt doctor passed",
			})
		}
	}

	return res, nil
}

func extractJSON(b []byte) []byte {
	idx := bytes.IndexByte(b, '{')
	if idx < 0 {
		return b
	}
	return b[idx:]
}

// BackupPath returns the .bak path next to configPath.
func BackupPath(configPath string) string {
	return configPath + ".bak"
}

// HasBackup reports whether a .bak file exists for configPath.
func HasBackup(configPath string) bool {
	if configPath == "" {
		return false
	}
	info, err := os.Stat(BackupPath(configPath))
	return err == nil && info.Mode().IsRegular()
}

// AtomicWriteFile writes data to a temporary file in the target directory, syncs, chmods, and renames.
func AtomicWriteFile(path string, data []byte, mode os.FileMode) error {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, ".companion-tmp-*")
	if err != nil {
		return err
	}
	tmpName := f.Name()
	defer os.Remove(tmpName)

	if _, err = f.Write(data); err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Chmod(tmpName, mode.Perm())
	}
	if err != nil {
		return err
	}
	return os.Rename(tmpName, path)
}

// SaveWithBackup copies the existing configPath to .bak atomically, then writes data atomically.
func SaveWithBackup(configPath string, data []byte) error {
	mode := os.FileMode(0o644)
	if info, err := os.Stat(configPath); err == nil {
		mode = info.Mode().Perm()
		if old, err := os.ReadFile(configPath); err == nil {
			if err := AtomicWriteFile(BackupPath(configPath), old, mode); err != nil {
				return fmt.Errorf("failed to write backup %s: %w", BackupPath(configPath), err)
			}
		}
	}
	return AtomicWriteFile(configPath, data, mode)
}
