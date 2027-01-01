package engine

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// State describes the current systemd lifecycle state of Basalt-Ada.
type State struct {
	Scope  string `json:"scope"` // "systemd-user" or "systemd-system"
	Unit   string `json:"unit"`
	Active string `json:"active"` // active, inactive, failed, activating, deactivating, unknown
}

// DiscoveredUnit holds paths auto-discovered from basalt.service's ExecStart.
type DiscoveredUnit struct {
	User        bool
	Unit        string
	InstallRoot string
	ConfigPath  string
	APIKeyFile  string
}

// Controller abstracts systemd operations (for clean testing).
type Controller interface {
	Status(ctx context.Context) State
	Start(ctx context.Context) error
	Stop(ctx context.Context) error
	Restart(ctx context.Context) error
	StreamLogs(ctx context.Context, tail int, emit func(string)) error
}

// Systemd manages a system or user systemd unit via systemctl and journalctl.
type Systemd struct {
	User bool
	Unit string
	Run  func(ctx context.Context, name string, args ...string) (string, error)
}

// Detect checks whether unit is a user unit or system unit, and extracts
// --config, --api-key-file, and install root from its ExecStart when available.
func Detect(unit string) DiscoveredUnit {
	if unit == "" {
		unit = "basalt.service"
	}
	res := DiscoveredUnit{Unit: unit}
	if _, err := exec.LookPath("systemctl"); err != nil {
		return res
	}
	if unitExists(true, unit) {
		res.User = true
		parseUnitExecStart(true, unit, &res)
		return res
	}
	if unitExists(false, unit) {
		res.User = false
		parseUnitExecStart(false, unit, &res)
		return res
	}
	return res
}

func unitExists(user bool, unit string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	args := []string{"show", "-p", "LoadState", "--value", unit}
	if user {
		args = append([]string{"--user"}, args...)
	}
	out, err := exec.CommandContext(ctx, "systemctl", args...).Output()
	if err != nil {
		return false
	}
	st := strings.TrimSpace(string(out))
	return st == "loaded" || st == "masked"
}

func parseUnitExecStart(user bool, unit string, out *DiscoveredUnit) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	args := []string{"show", "-p", "ExecStart", "--value", unit}
	if user {
		args = append([]string{"--user"}, args...)
	}
	raw, err := exec.CommandContext(ctx, "systemctl", args...).Output()
	if err != nil {
		return
	}
	ParseExecStartLine(string(raw), out)
}

// ParseExecStartLine parses `systemctl show -p ExecStart --value` output to discover paths.
func ParseExecStartLine(line string, out *DiscoveredUnit) {
	// Format example:
	// { path=/home/basalt/basalt/current/bin/basalt ; argv[]=/home/basalt/basalt/current/bin/basalt serve --config /home/basalt/basalt/basalt_config.json --api-key-file /home/basalt/basalt/api-key ; ... }
	argvPart := line
	if idx := strings.Index(line, "argv[]="); idx >= 0 {
		argvPart = line[idx+len("argv[]="):]
		if semi := strings.Index(argvPart, " ;"); semi >= 0 {
			argvPart = argvPart[:semi]
		}
	}
	fields := strings.Fields(argvPart)
	if len(fields) == 0 {
		return
	}
	bin := fields[0]
	if strings.HasSuffix(bin, "/current/bin/basalt") {
		out.InstallRoot = filepath.Dir(filepath.Dir(filepath.Dir(bin)))
	} else if strings.HasSuffix(bin, "/bin/basalt") {
		out.InstallRoot = filepath.Dir(filepath.Dir(bin))
	}
	for i := 1; i < len(fields); i++ {
		switch {
		case fields[i] == "--config" && i+1 < len(fields):
			out.ConfigPath = fields[i+1]
			i++
		case strings.HasPrefix(fields[i], "--config="):
			out.ConfigPath = strings.TrimPrefix(fields[i], "--config=")
		case fields[i] == "--api-key-file" && i+1 < len(fields):
			out.APIKeyFile = fields[i+1]
			i++
		case strings.HasPrefix(fields[i], "--api-key-file="):
			out.APIKeyFile = strings.TrimPrefix(fields[i], "--api-key-file=")
		}
	}
}

func (s *Systemd) scope() string {
	if s.User {
		return "systemd-user"
	}
	return "systemd-system"
}

func (s *Systemd) unitName() string {
	if s.Unit == "" {
		return "basalt.service"
	}
	return s.Unit
}

func (s *Systemd) baseArgs(extra ...string) []string {
	if s.User {
		return append([]string{"--user"}, extra...)
	}
	return extra
}

func (s *Systemd) runCmd(ctx context.Context, name string, args ...string) (string, error) {
	if s.Run != nil {
		return s.Run(ctx, name, args...)
	}
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

func (s *Systemd) Status(ctx context.Context) State {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	out, _ := s.runCmd(ctx, "systemctl", s.baseArgs("is-active", s.unitName())...)
	line, _, _ := strings.Cut(out, "\n")
	line = strings.TrimSpace(line)
	active := "unknown"
	switch line {
	case "active", "inactive", "failed", "activating", "deactivating", "reloading":
		active = line
	}
	return State{Scope: s.scope(), Unit: s.unitName(), Active: active}
}

func (s *Systemd) control(ctx context.Context, op string) error {
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	out, err := s.runCmd(ctx, "systemctl", s.baseArgs("--no-ask-password", op, s.unitName())...)
	if err != nil {
		low := strings.ToLower(out)
		if strings.Contains(low, "interactive authentication required") || strings.Contains(low, "access denied") || strings.Contains(low, "permission denied") {
			return fmt.Errorf("systemctl %s %s denied by polkit — run `basalt-companion install` to see the 1-command polkit rule", op, s.unitName())
		}
		if out != "" {
			return fmt.Errorf("systemctl %s %s failed: %s", op, s.unitName(), out)
		}
		return fmt.Errorf("systemctl %s %s failed: %w", op, s.unitName(), err)
	}
	return nil
}

func (s *Systemd) Start(ctx context.Context) error   { return s.control(ctx, "start") }
func (s *Systemd) Stop(ctx context.Context) error    { return s.control(ctx, "stop") }
func (s *Systemd) Restart(ctx context.Context) error { return s.control(ctx, "restart") }

func (s *Systemd) StreamLogs(ctx context.Context, tail int, emit func(string)) error {
	if tail <= 0 {
		tail = 150
	}
	args := s.baseArgs("-u", s.unitName(), "-n", fmt.Sprintf("%d", tail), "-f", "--no-pager", "-o", "short-iso")
	cmd := exec.CommandContext(ctx, "journalctl", args...)
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("journalctl unavailable: %w", err)
	}
	var wg sync.WaitGroup
	scan := func(r io.Reader) {
		defer wg.Done()
		sc := bufio.NewScanner(r)
		sc.Buffer(make([]byte, 0, 64*1024), 256*1024)
		for sc.Scan() {
			emit(sc.Text())
		}
	}
	wg.Add(2)
	go scan(stdout)
	go scan(stderr)
	wg.Wait()
	err = cmd.Wait()
	if ctx.Err() != nil {
		return nil
	}
	return err
}
