package jobs

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	StatusRunning   = "running"
	StatusDone      = "done"
	StatusFailed    = "failed"
	StatusCancelled = "cancelled"

	maxLogLines    = 2000
	maxHistoryJobs = 25
)

// Snapshot is the JSON summary of a background job.
type Snapshot struct {
	ID         string     `json:"id"`
	Kind       string     `json:"kind"`
	Title      string     `json:"title"`
	Status     string     `json:"status"`
	StartedAt  time.Time  `json:"started_at"`
	FinishedAt *time.Time `json:"finished_at,omitempty"`
	Error      string     `json:"error,omitempty"`
	Result     any        `json:"result,omitempty"`
	LogCount   int        `json:"log_count"`
}

// Event is pushed to SSE subscribers for live job updates.
type Event struct {
	Type     string    `json:"type"` // "line" or "state"
	Line     string    `json:"line,omitempty"`
	Snapshot *Snapshot `json:"snapshot,omitempty"`
}

type jobEntry struct {
	mu          sync.Mutex
	snap        Snapshot
	logs        []string
	cancel      context.CancelFunc
	subscribers map[int]chan Event
	nextSubID   int
	done        chan struct{}
}

func (j *jobEntry) snapshotLocked() Snapshot {
	s := j.snap
	s.LogCount = len(j.logs)
	return s
}

func (j *jobEntry) appendLog(line string) {
	line = strings.TrimSpace(strings.TrimRight(line, "\r\n"))
	if line == "" {
		return
	}
	if len(line) > 4000 {
		line = line[:4000] + "…"
	}
	stamped := time.Now().Format("15:04:05") + "  " + line

	j.mu.Lock()
	j.logs = append(j.logs, stamped)
	if len(j.logs) > maxLogLines {
		j.logs = j.logs[len(j.logs)-maxLogLines:]
	}
	ev := Event{Type: "line", Line: stamped}
	for _, ch := range j.subscribers {
		select {
		case ch <- ev:
		default:
		}
	}
	j.mu.Unlock()
}

func (j *jobEntry) finish(status string, res any, err error) {
	now := time.Now()
	j.mu.Lock()
	j.snap.Status = status
	j.snap.FinishedAt = &now
	j.snap.Result = res
	if err != nil {
		j.snap.Error = err.Error()
	}
	snap := j.snapshotLocked()
	ev := Event{Type: "state", Snapshot: &snap}
	for _, ch := range j.subscribers {
		select {
		case ch <- ev:
		default:
		}
		close(ch)
	}
	j.subscribers = nil
	close(j.done)
	j.mu.Unlock()
}

// Manager coordinates detached background jobs.
type Manager struct {
	mu        sync.Mutex
	jobs      map[string]*jobEntry
	order     []string
	exclusive map[string]string
}

func NewManager() *Manager {
	return &Manager{
		jobs:      make(map[string]*jobEntry),
		exclusive: make(map[string]string),
	}
}

func (m *Manager) Start(kind, title string, exclusiveKind bool, fn func(ctx context.Context, logf func(string, ...any)) (any, error)) (Snapshot, error) {
	m.mu.Lock()
	if exclusiveKind {
		if activeID, ok := m.exclusive[kind]; ok {
			m.mu.Unlock()
			return Snapshot{}, fmt.Errorf("a %s job (%s) is already running", kind, activeID)
		}
	}

	id := strings.ToLower(rand.Text()[:10])
	ctx, cancel := context.WithCancel(context.Background())
	entry := &jobEntry{
		snap: Snapshot{
			ID:        id,
			Kind:      kind,
			Title:     title,
			Status:    StatusRunning,
			StartedAt: time.Now(),
		},
		cancel:      cancel,
		subscribers: make(map[int]chan Event),
		done:        make(chan struct{}),
	}
	m.jobs[id] = entry
	m.order = append(m.order, id)
	if exclusiveKind {
		m.exclusive[kind] = id
	}
	m.pruneLocked()
	snap := entry.snap
	m.mu.Unlock()

	logf := func(format string, args ...any) {
		entry.appendLog(fmt.Sprintf(format, args...))
	}

	go func() {
		defer cancel()
		defer func() {
			if exclusiveKind {
				m.mu.Lock()
				if m.exclusive[kind] == id {
					delete(m.exclusive, kind)
				}
				m.mu.Unlock()
			}
		}()

		res, err := fn(ctx, logf)
		switch {
		case ctx.Err() != nil:
			entry.appendLog("Job cancelled.")
			entry.finish(StatusCancelled, res, errors.New("cancelled"))
		case err != nil:
			logf("Error: %v", err)
			entry.finish(StatusFailed, res, err)
		default:
			entry.finish(StatusDone, res, nil)
		}
	}()

	return snap, nil
}

func (m *Manager) pruneLocked() {
	if len(m.order) <= maxHistoryJobs {
		return
	}
	var kept []string
	for _, id := range m.order {
		j := m.jobs[id]
		if j == nil {
			continue
		}
		j.mu.Lock()
		running := j.snap.Status == StatusRunning
		j.mu.Unlock()
		if running || len(m.order)-len(kept) <= maxHistoryJobs {
			kept = append(kept, id)
		} else {
			delete(m.jobs, id)
		}
	}
	m.order = kept
}

func (m *Manager) List() []Snapshot {
	m.mu.Lock()
	ids := slices.Clone(m.order)
	entries := make([]*jobEntry, 0, len(ids))
	for i := len(ids) - 1; i >= 0; i-- {
		if j := m.jobs[ids[i]]; j != nil {
			entries = append(entries, j)
		}
	}
	m.mu.Unlock()

	out := make([]Snapshot, 0, len(entries))
	for _, j := range entries {
		j.mu.Lock()
		out = append(out, j.snapshotLocked())
		j.mu.Unlock()
	}
	return out
}

func (m *Manager) Get(id string) (Snapshot, []string, bool) {
	m.mu.Lock()
	j := m.jobs[id]
	m.mu.Unlock()
	if j == nil {
		return Snapshot{}, nil, false
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.snapshotLocked(), slices.Clone(j.logs), true
}

func (m *Manager) Cancel(id string) error {
	m.mu.Lock()
	j := m.jobs[id]
	m.mu.Unlock()
	if j == nil {
		return errors.New("job not found")
	}
	j.mu.Lock()
	running := j.snap.Status == StatusRunning
	cancel := j.cancel
	j.mu.Unlock()
	if !running {
		return errors.New("job is not running")
	}
	cancel()
	return nil
}

func (m *Manager) Wait(id string) {
	m.mu.Lock()
	j := m.jobs[id]
	m.mu.Unlock()
	if j != nil {
		<-j.done
	}
}

func (m *Manager) Subscribe(id string) (Snapshot, []string, <-chan Event, func(), bool) {
	m.mu.Lock()
	j := m.jobs[id]
	m.mu.Unlock()
	if j == nil {
		return Snapshot{}, nil, nil, func() {}, false
	}

	j.mu.Lock()
	defer j.mu.Unlock()
	snap := j.snapshotLocked()
	backlog := slices.Clone(j.logs)
	if j.snap.Status != StatusRunning {
		ch := make(chan Event)
		close(ch)
		return snap, backlog, ch, func() {}, true
	}
	ch := make(chan Event, 128)
	subID := j.nextSubID
	j.nextSubID++
	j.subscribers[subID] = ch
	unsub := func() {
		j.mu.Lock()
		delete(j.subscribers, subID)
		j.mu.Unlock()
	}
	return snap, backlog, ch, unsub, true
}

// splitLinesOrCR splits on \n or \r so progress bars (e.g. hf download) stream cleanly.
func splitLinesOrCR(data []byte, atEOF bool) (advance int, token []byte, err error) {
	if atEOF && len(data) == 0 {
		return 0, nil, nil
	}
	if i := bytes.IndexAny(data, "\r\n"); i >= 0 {
		adv := i + 1
		if data[i] == '\r' && i+1 < len(data) && data[i+1] == '\n' {
			adv++
		}
		return adv, data[:i], nil
	}
	if atEOF {
		return len(data), data, nil
	}
	return 0, nil, nil
}

// StreamCommand runs cmd in its own process group, streaming stdout/stderr lines
// (including carriage-return progress updates, lightly throttled) and killing the
// entire process group on cancellation.
func StreamCommand(ctx context.Context, cmd *exec.Cmd, logf func(string, ...any)) error {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}

	done := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			if cmd.Process != nil {
				_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
				select {
				case <-done:
				case <-time.After(3 * time.Second):
					_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
				}
			}
		case <-done:
		}
	}()

	var wg sync.WaitGroup
	readPipe := func(r io.Reader) {
		defer wg.Done()
		sc := bufio.NewScanner(r)
		sc.Buffer(make([]byte, 0, 64*1024), 512*1024)
		sc.Split(splitLinesOrCR)
		var lastProgress time.Time
		for sc.Scan() {
			text := stripANSI(sc.Text())
			if strings.TrimSpace(text) == "" {
				continue
			}
			// Throttle rapid progress-bar ticks to at most ~2/sec so logs stay readable.
			if strings.Contains(text, "%|") || strings.Contains(text, "B/s]") {
				if time.Since(lastProgress) < 500*time.Millisecond {
					continue
				}
				lastProgress = time.Now()
			}
			logf("%s", text)
		}
	}
	wg.Add(2)
	go readPipe(stdout)
	go readPipe(stderr)

	wg.Wait()
	err = cmd.Wait()
	close(done)
	return err
}

func stripANSI(s string) string {
	if !strings.ContainsRune(s, '\x1b') {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == '\x1b' && i+1 < len(s) && s[i+1] == '[' {
			i += 2
			for i < len(s) && !((s[i] >= 'A' && s[i] <= 'Z') || (s[i] >= 'a' && s[i] <= 'z')) {
				i++
			}
			continue
		}
		b.WriteByte(s[i])
	}
	return b.String()
}
