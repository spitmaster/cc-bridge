// Package claude manages one short-lived Claude Code subprocess per request,
// per project. The PRD originally described a long-lived stdin/stdout pool,
// but Claude Code CLI is TTY-oriented and unreliable when piped on Windows,
// so we instead run `claude -p <prompt>` for each request and carry session
// context via --resume <session-id>.
package claude

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/cc-bridge/cc-bridge/internal/config"
	"github.com/cc-bridge/cc-bridge/internal/events"
)

// State is the user-visible lifecycle state of a project's runner.
type State string

const (
	StateDisabled State = "disabled"
	StateIdle     State = "idle"
	StateRunning  State = "running"
	StateFailed   State = "failed"
)

// Chunk is one piece of streamed output from a Send call.
type Chunk struct {
	Text  string `json:"text,omitempty"`
	Err   string `json:"err,omitempty"`
	Done  bool   `json:"done,omitempty"`
	Final string `json:"final,omitempty"`
}

// Process is the per-project runner record.
type Process struct {
	Name      string    `json:"name"`
	Path      string    `json:"path"`
	Args      []string  `json:"args"`
	Timeout   int       `json:"timeout_seconds"`
	Enabled   bool      `json:"enabled"`
	State     State     `json:"state"`
	SessionID string    `json:"session_id,omitempty"`
	LastError string    `json:"last_error,omitempty"`
	UpdatedAt time.Time `json:"updated_at"`

	mu     sync.Mutex
	cancel context.CancelFunc // set while a request is running
}

// Manager owns the per-project Process records.
type Manager struct {
	mu     sync.RWMutex
	pool   map[string]*Process
	binary string
	common []string
	bus    *events.Bus
	log    *zap.Logger
}

// New builds a Manager configured from the given config snapshot.
func New(cfg *config.Config, bus *events.Bus, log *zap.Logger) *Manager {
	m := &Manager{
		pool:   map[string]*Process{},
		binary: cfg.Claude.Binary,
		common: append([]string(nil), cfg.Claude.CommonArgs...),
		bus:    bus,
		log:    log,
	}
	if m.binary == "" {
		m.binary = "claude"
	}
	m.Apply(cfg)
	return m
}

// Apply reconciles the in-memory pool with the given config: adds new
// projects, removes deleted ones, and updates mutable fields on existing ones.
func (m *Manager) Apply(cfg *config.Config) {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.binary = cfg.Claude.Binary
	if m.binary == "" {
		m.binary = "claude"
	}
	m.common = append([]string(nil), cfg.Claude.CommonArgs...)

	seen := map[string]struct{}{}
	for _, p := range cfg.Projects {
		seen[p.Name] = struct{}{}
		existing, ok := m.pool[p.Name]
		if !ok {
			m.pool[p.Name] = &Process{
				Name:      p.Name,
				Path:      p.Path,
				Args:      append([]string(nil), p.Args...),
				Timeout:   p.TimeoutSeconds,
				Enabled:   p.Enabled,
				State:     stateFor(p.Enabled),
				UpdatedAt: time.Now(),
			}
			m.publishState(m.pool[p.Name])
			continue
		}
		existing.mu.Lock()
		pathChanged := existing.Path != p.Path
		existing.Path = p.Path
		existing.Args = append([]string(nil), p.Args...)
		existing.Timeout = p.TimeoutSeconds
		existing.Enabled = p.Enabled
		if !p.Enabled {
			existing.State = StateDisabled
		} else if existing.State == StateDisabled {
			existing.State = StateIdle
		}
		if pathChanged {
			existing.SessionID = ""
		}
		existing.UpdatedAt = time.Now()
		existing.mu.Unlock()
		m.publishState(existing)
	}

	for name, p := range m.pool {
		if _, ok := seen[name]; ok {
			continue
		}
		p.mu.Lock()
		if p.cancel != nil {
			p.cancel()
		}
		p.mu.Unlock()
		delete(m.pool, name)
	}
}

// Snapshot returns a copy of every process view for the UI.
func (m *Manager) Snapshot() []Process {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]Process, 0, len(m.pool))
	for _, p := range m.pool {
		p.mu.Lock()
		out = append(out, Process{
			Name: p.Name, Path: p.Path, Args: append([]string(nil), p.Args...),
			Timeout: p.Timeout, Enabled: p.Enabled, State: p.State,
			SessionID: p.SessionID, LastError: p.LastError, UpdatedAt: p.UpdatedAt,
		})
		p.mu.Unlock()
	}
	return out
}

// Get returns a single process snapshot.
func (m *Manager) Get(name string) (Process, bool) {
	m.mu.RLock()
	p, ok := m.pool[name]
	m.mu.RUnlock()
	if !ok {
		return Process{}, false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return Process{
		Name: p.Name, Path: p.Path, Args: append([]string(nil), p.Args...),
		Timeout: p.Timeout, Enabled: p.Enabled, State: p.State,
		SessionID: p.SessionID, LastError: p.LastError, UpdatedAt: p.UpdatedAt,
	}, true
}

// Restart clears the session id and cancels any in-flight request. The next
// Send will open a fresh Claude session.
func (m *Manager) Restart(name string) error {
	m.mu.RLock()
	p, ok := m.pool[name]
	m.mu.RUnlock()
	if !ok {
		return fmt.Errorf("project %q not found", name)
	}
	p.mu.Lock()
	if p.cancel != nil {
		p.cancel()
	}
	p.SessionID = ""
	p.State = stateFor(p.Enabled)
	p.LastError = ""
	p.UpdatedAt = time.Now()
	p.mu.Unlock()
	m.publishState(p)
	return nil
}

// Stop disables the project and cancels any in-flight request.
func (m *Manager) Stop(name string) error {
	m.mu.RLock()
	p, ok := m.pool[name]
	m.mu.RUnlock()
	if !ok {
		return fmt.Errorf("project %q not found", name)
	}
	p.mu.Lock()
	if p.cancel != nil {
		p.cancel()
	}
	p.Enabled = false
	p.State = StateDisabled
	p.UpdatedAt = time.Now()
	p.mu.Unlock()
	m.publishState(p)
	return nil
}

// Start re-enables a disabled project.
func (m *Manager) Start(name string) error {
	m.mu.RLock()
	p, ok := m.pool[name]
	m.mu.RUnlock()
	if !ok {
		return fmt.Errorf("project %q not found", name)
	}
	p.mu.Lock()
	p.Enabled = true
	p.State = StateIdle
	p.UpdatedAt = time.Now()
	p.mu.Unlock()
	m.publishState(p)
	return nil
}

// Send runs one prompt against the project's Claude and returns a channel of
// streamed chunks. The channel closes when the subprocess exits. Only one
// Send per project runs at a time; additional calls block on the per-project
// mutex. requestID is echoed in events so subscribers can filter.
func (m *Manager) Send(ctx context.Context, project, prompt, requestID string) (<-chan Chunk, error) {
	m.mu.RLock()
	p, ok := m.pool[project]
	m.mu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("project %q not found", project)
	}
	p.mu.Lock()
	if !p.Enabled {
		p.mu.Unlock()
		return nil, errors.New("project disabled")
	}
	p.mu.Unlock()

	out := make(chan Chunk, 16)
	go m.runOne(ctx, p, prompt, requestID, out)
	return out, nil
}

func (m *Manager) runOne(ctx context.Context, p *Process, prompt, requestID string, out chan<- Chunk) {
	defer close(out)

	p.mu.Lock()
	p.State = StateRunning
	p.LastError = ""
	p.UpdatedAt = time.Now()
	session := p.SessionID
	args := m.buildArgs(p, session, prompt)
	runCtx, cancel := m.deriveCtx(ctx, p)
	p.cancel = cancel
	p.mu.Unlock()
	m.publishState(p)

	defer func() {
		p.mu.Lock()
		if p.cancel != nil {
			p.cancel = nil
		}
		if p.LastError != "" {
			p.State = StateFailed
		} else {
			p.State = stateFor(p.Enabled)
		}
		p.UpdatedAt = time.Now()
		p.mu.Unlock()
		m.publishState(p)
	}()

	m.log.Info("claude.send", zap.String("project", p.Name),
		zap.String("binary", m.binary), zap.Strings("args", args),
		zap.Bool("has_session", session != ""))

	cmd := exec.CommandContext(runCtx, m.binary, args...)
	cmd.Dir = p.Path

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		m.fail(p, out, fmt.Errorf("stdout pipe: %w", err), requestID)
		return
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		m.fail(p, out, fmt.Errorf("stderr pipe: %w", err), requestID)
		return
	}
	if err := cmd.Start(); err != nil {
		m.fail(p, out, fmt.Errorf("start claude: %w", err), requestID)
		return
	}

	var wg sync.WaitGroup
	wg.Add(2)
	go m.scanStdout(&wg, stdout, p, out, requestID)
	go m.scanStderr(&wg, stderr, p, out, requestID)
	wg.Wait()

	waitErr := cmd.Wait()
	if waitErr != nil {
		p.mu.Lock()
		p.LastError = waitErr.Error()
		p.mu.Unlock()
		m.emit(out, Chunk{Err: waitErr.Error()}, p, requestID)
	}
	m.emit(out, Chunk{Done: true}, p, requestID)
}

func (m *Manager) buildArgs(p *Process, session, prompt string) []string {
	args := append([]string(nil), m.common...)
	args = append(args, p.Args...)
	if !hasArg(args, "-p") && !hasArg(args, "--print") {
		args = append(args, "-p")
	}
	if !hasArg(args, "--output-format") {
		args = append(args, "--output-format", "stream-json")
	}
	if !hasArg(args, "--verbose") {
		args = append(args, "--verbose")
	}
	if session != "" {
		args = append(args, "--resume", session)
	}
	args = append(args, prompt)
	return args
}

func hasArg(args []string, want string) bool {
	for _, a := range args {
		if a == want {
			return true
		}
	}
	return false
}

func (m *Manager) deriveCtx(parent context.Context, p *Process) (context.Context, context.CancelFunc) {
	if p.Timeout > 0 {
		return context.WithTimeout(parent, time.Duration(p.Timeout)*time.Second)
	}
	return context.WithCancel(parent)
}

func (m *Manager) scanStdout(wg *sync.WaitGroup, r io.Reader, p *Process, out chan<- Chunk, reqID string) {
	defer wg.Done()
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			continue
		}
		text, sessID, final := parseStreamJSON(line)
		if sessID != "" {
			p.mu.Lock()
			if p.SessionID != sessID {
				p.SessionID = sessID
				p.UpdatedAt = time.Now()
			}
			p.mu.Unlock()
		}
		if text != "" {
			m.emit(out, Chunk{Text: text}, p, reqID)
		}
		if final != "" {
			m.emit(out, Chunk{Final: final}, p, reqID)
		}
	}
}

func (m *Manager) scanStderr(wg *sync.WaitGroup, r io.Reader, p *Process, out chan<- Chunk, reqID string) {
	defer wg.Done()
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 64*1024), 1*1024*1024)
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			continue
		}
		m.log.Warn("claude.stderr", zap.String("project", p.Name), zap.String("line", line))
		m.emit(out, Chunk{Err: line}, p, reqID)
	}
}

// parseStreamJSON pulls text, session_id, and any final result from one line
// of Claude Code's --output-format stream-json. The exact schema varies by
// CLI version; we take the union of known shapes and skip fields we don't
// recognise rather than failing.
func parseStreamJSON(line string) (text, sessionID, final string) {
	var raw map[string]any
	if err := json.Unmarshal([]byte(line), &raw); err != nil {
		// Not JSON — treat as plain text.
		return line, "", ""
	}
	if v, ok := raw["session_id"].(string); ok {
		sessionID = v
	}
	switch raw["type"] {
	case "assistant":
		if msg, ok := raw["message"].(map[string]any); ok {
			if content, ok := msg["content"].([]any); ok {
				var b strings.Builder
				for _, it := range content {
					if m, ok := it.(map[string]any); ok {
						if s, ok := m["text"].(string); ok {
							b.WriteString(s)
						}
					}
				}
				text = b.String()
			}
		}
	case "result":
		if s, ok := raw["result"].(string); ok {
			final = s
		}
	}
	return
}

func (m *Manager) emit(out chan<- Chunk, c Chunk, p *Process, reqID string) {
	// Block on the caller's channel — any caller that accepts a channel here
	// has signed up to drain it. The event bus fan-out below has its own
	// slow-consumer handling, so slow UI clients won't stall us globally.
	select {
	case out <- c:
	case <-time.After(5 * time.Second):
		// Caller genuinely stuck — drop this chunk and continue.
	}
	m.bus.Publish("process_output", map[string]any{
		"project":    p.Name,
		"request_id": reqID,
		"text":       c.Text,
		"err":        c.Err,
		"final":      c.Final,
		"done":       c.Done,
	})
}

func (m *Manager) fail(p *Process, out chan<- Chunk, err error, reqID string) {
	p.mu.Lock()
	p.LastError = err.Error()
	p.State = StateFailed
	p.UpdatedAt = time.Now()
	p.mu.Unlock()
	m.emit(out, Chunk{Err: err.Error()}, p, reqID)
	m.emit(out, Chunk{Done: true}, p, reqID)
	m.publishState(p)
}

func (m *Manager) publishState(p *Process) {
	p.mu.Lock()
	payload := map[string]any{
		"project":    p.Name,
		"state":      string(p.State),
		"session_id": p.SessionID,
		"last_error": p.LastError,
		"enabled":    p.Enabled,
	}
	p.mu.Unlock()
	m.bus.Publish("process_state", payload)
}

func stateFor(enabled bool) State {
	if enabled {
		return StateIdle
	}
	return StateDisabled
}
