package engine

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
)

// State describes the current lifecycle status of the Basalt-Ada engine.
type State struct {
	Adapter string `json:"adapter"`
	Unit    string `json:"unit,omitempty"`
	Active  string `json:"active"` // active, inactive, failed, activating, deactivating, unknown
	PID     int    `json:"pid,omitempty"`
	Hint    string `json:"hint,omitempty"`
}

// Adapter abstracts how Basalt-Ada is started, stopped, restarted, and tailed.
type Adapter interface {
	Name() string
	Status(ctx context.Context) State
	Start(ctx context.Context) error
	Stop(ctx context.Context) error
	Restart(ctx context.Context) error
	StreamLogs(ctx context.Context, tail int, emit func(string)) error
}

// SystemdAdapter manages a system or user systemd unit.
type SystemdAdapter struct {
	User bool
	Unit string
	Run  func(ctx context.Context, name string, args ...string) (string, error)
}

func (s *SystemdAdapter) Name() string {
	if s.User {
		return "systemd-user"
	}
	return "systemd-system"
}

func (s *SystemdAdapter) unitName() string {
	if s.Unit == "" {
		return "basalt.service"
	}
	return s.Unit
}

func (s *SystemdAdapter) runCmd(ctx context.Context, name string, args ...string) (string, error) {
	if s.Run != nil {
		return s.Run(ctx, name, args...)
	}
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

func (s *SystemdAdapter) baseArgs(extra ...string) []string {
	var args []string
	if s.User {
		args = append(args, "--user")
	}
	return append(args, extra...)
}

func (s *SystemdAdapter) Status(ctx context.Context) State {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	out, _ := s.runCmd(ctx, "systemctl", s.baseArgs("is-active", s.unitName())...)
	// systemctl is-active prints a single word even when exit code != 0
	line, _, _ := strings.Cut(out, "\n")
	line = strings.TrimSpace(line)
	active := "unknown"
	switch line {
	case "active", "inactive", "failed", "activating", "deactivating", "reloading":
		active = line
	}
	return State{
		Adapter: s.Name(),
		Unit:    s.unitName(),
		Active:  active,
	}
}

func (s *SystemdAdapter) control(ctx context.Context, op string) error {
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	out, err := s.runCmd(ctx, "systemctl", s.baseArgs("--no-ask-password", op, s.unitName())...)
	if err != nil {
		low := strings.ToLower(out)
		if strings.Contains(low, "interactive authentication required") || strings.Contains(low, "access denied") || strings.Contains(low, "permission denied") {
			return fmt.Errorf("systemctl %s %s denied by polkit; install the polkit rule documented in README.md to allow non-interactive control", op, s.unitName())
		}
		if out != "" {
			return fmt.Errorf("systemctl %s %s failed: %s", op, s.unitName(), out)
		}
		return fmt.Errorf("systemctl %s %s failed: %w", op, s.unitName(), err)
	}
	return nil
}

func (s *SystemdAdapter) Start(ctx context.Context) error   { return s.control(ctx, "start") }
func (s *SystemdAdapter) Stop(ctx context.Context) error    { return s.control(ctx, "stop") }
func (s *SystemdAdapter) Restart(ctx context.Context) error { return s.control(ctx, "restart") }

func (s *SystemdAdapter) StreamLogs(ctx context.Context, tail int, emit func(string)) error {
	if tail <= 0 {
		tail = 120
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

// ManagedAdapter directly supervises `bin/basalt serve` as a child process group.
type ManagedAdapter struct {
	BinaryFunc func() string
	ConfigPath string
	APIKeyFile string
	WorkDir    func() string

	mu     sync.Mutex
	cmd    *exec.Cmd
	done   chan struct{}
	failed bool
	logs   []string
	subs   map[int]chan string
	nextID int
}

// NewManagedAdapter creates a subprocess-supervised engine adapter.
func NewManagedAdapter(binaryFn, workDirFn func() string, configPath, apiKeyFile string) *ManagedAdapter {
	return &ManagedAdapter{
		BinaryFunc: binaryFn,
		WorkDir:    workDirFn,
		ConfigPath: configPath,
		APIKeyFile: apiKeyFile,
		subs:       make(map[int]chan string),
	}
}

func (m *ManagedAdapter) Name() string { return "managed" }

func (m *ManagedAdapter) Status(_ context.Context) State {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.cmd != nil && m.cmd.Process != nil {
		return State{Adapter: m.Name(), Active: "active", PID: m.cmd.Process.Pid}
	}
	if m.failed {
		return State{Adapter: m.Name(), Active: "failed"}
	}
	return State{Adapter: m.Name(), Active: "inactive"}
}

func (m *ManagedAdapter) appendLine(line string) {
	line = strings.TrimRight(line, "\r\n")
	if line == "" {
		return
	}
	stamped := time.Now().Format("2006-01-02T15:04:05") + " " + line
	m.mu.Lock()
	m.logs = append(m.logs, stamped)
	if len(m.logs) > 1500 {
		m.logs = m.logs[len(m.logs)-1500:]
	}
	for _, ch := range m.subs {
		select {
		case ch <- stamped:
		default:
		}
	}
	m.mu.Unlock()
}

func (m *ManagedAdapter) Start(_ context.Context) error {
	m.mu.Lock()
	if m.cmd != nil {
		m.mu.Unlock()
		return nil
	}
	bin := ""
	if m.BinaryFunc != nil {
		bin = m.BinaryFunc()
	}
	if bin == "" {
		m.mu.Unlock()
		return errors.New("basalt binary path not configured")
	}
	args := []string{"serve"}
	if m.ConfigPath != "" {
		args = append(args, "--config", m.ConfigPath)
	}
	if m.APIKeyFile != "" {
		args = append(args, "--api-key-file", m.APIKeyFile)
	}
	cmd := exec.Command(bin, args...)
	if m.WorkDir != nil {
		if wd := m.WorkDir(); wd != "" {
			cmd.Dir = wd
		}
	}
	if cmd.Dir == "" {
		cmd.Dir = filepath.Dir(filepath.Dir(bin))
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		m.mu.Unlock()
		return err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		m.mu.Unlock()
		return err
	}
	if err := cmd.Start(); err != nil {
		m.failed = true
		m.mu.Unlock()
		return fmt.Errorf("failed to start managed basalt: %w", err)
	}
	done := make(chan struct{})
	m.cmd = cmd
	m.done = done
	m.failed = false
	m.mu.Unlock()

	m.appendLine(fmt.Sprintf("[companion] started %s (pid %d)", bin, cmd.Process.Pid))

	go func() {
		var wg sync.WaitGroup
		pump := func(r io.Reader) {
			defer wg.Done()
			sc := bufio.NewScanner(r)
			sc.Buffer(make([]byte, 0, 64*1024), 256*1024)
			for sc.Scan() {
				m.appendLine(sc.Text())
			}
		}
		wg.Add(2)
		go pump(stdout)
		go pump(stderr)
		wg.Wait()
		err := cmd.Wait()

		m.mu.Lock()
		if m.cmd == cmd {
			m.cmd = nil
			m.done = nil
			m.failed = err != nil
		}
		m.mu.Unlock()
		if err != nil {
			m.appendLine(fmt.Sprintf("[companion] process exited: %v", err))
		} else {
			m.appendLine("[companion] process exited cleanly")
		}
		close(done)
	}()
	return nil
}

func (m *ManagedAdapter) Stop(_ context.Context) error {
	m.mu.Lock()
	cmd := m.cmd
	done := m.done
	m.mu.Unlock()
	if cmd == nil || cmd.Process == nil {
		return nil
	}
	_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		<-done
	}
	m.mu.Lock()
	m.failed = false
	m.mu.Unlock()
	return nil
}

func (m *ManagedAdapter) Restart(ctx context.Context) error {
	if err := m.Stop(ctx); err != nil {
		return err
	}
	return m.Start(ctx)
}

func (m *ManagedAdapter) StreamLogs(ctx context.Context, tail int, emit func(string)) error {
	if tail <= 0 {
		tail = 120
	}
	m.mu.Lock()
	start := max(0, len(m.logs)-tail)
	backlog := slices.Clone(m.logs[start:])
	ch := make(chan string, 128)
	id := m.nextID
	m.nextID++
	m.subs[id] = ch
	m.mu.Unlock()

	defer func() {
		m.mu.Lock()
		delete(m.subs, id)
		m.mu.Unlock()
	}()

	for _, line := range backlog {
		emit(line)
	}
	for {
		select {
		case <-ctx.Done():
			return nil
		case line := <-ch:
			emit(line)
		}
	}
}

// AutoSelect chooses systemd-user, systemd-system, or managed based on explicit mode or installed units.
func AutoSelect(mode, unit string, binaryFn, workDirFn func() string, configPath, apiKeyFile string) Adapter {
	if unit == "" {
		unit = "basalt.service"
	}
	switch mode {
	case "systemd-system":
		return &SystemdAdapter{User: false, Unit: unit}
	case "systemd-user":
		return &SystemdAdapter{User: true, Unit: unit}
	case "managed":
		return NewManagedAdapter(binaryFn, workDirFn, configPath, apiKeyFile)
	}

	if _, err := exec.LookPath("systemctl"); err == nil {
		if unitExists(true, unit) {
			return &SystemdAdapter{User: true, Unit: unit}
		}
		if unitExists(false, unit) {
			return &SystemdAdapter{User: false, Unit: unit}
		}
	}
	return NewManagedAdapter(binaryFn, workDirFn, configPath, apiKeyFile)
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
	state := strings.TrimSpace(string(out))
	return state == "loaded" || state == "masked"
}
