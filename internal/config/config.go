// Package config loads and persists the YAML config file, transparently
// encrypting Feishu secrets at rest with an AES-GCM key derived from the
// machine identity.
package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sync"

	"gopkg.in/yaml.v3"
)

// Config is the root shape persisted to disk.
type Config struct {
	Server   Server    `yaml:"server" json:"server"`
	Feishu   Feishu    `yaml:"feishu" json:"feishu"`
	Router   Router    `yaml:"router" json:"router"`
	Claude   Claude    `yaml:"claude" json:"claude"`
	Projects []Project `yaml:"projects" json:"projects"`
	Logging  Logging   `yaml:"logging" json:"logging"`
}

type Server struct {
	Bind            string `yaml:"bind" json:"bind"`
	Port            int    `yaml:"port" json:"port"`
	AuthPassword    string `yaml:"auth_password" json:"auth_password"`
	AutoOpenBrowser bool   `yaml:"auto_open_browser" json:"auto_open_browser"`
}

type Feishu struct {
	AppID             string `yaml:"app_id" json:"app_id"`
	AppSecret         string `yaml:"app_secret" json:"app_secret"`
	VerificationToken string `yaml:"verification_token" json:"verification_token"`
	EncryptKey        string `yaml:"encrypt_key" json:"encrypt_key"`
	BotName           string `yaml:"bot_name" json:"bot_name"`
	WebhookPath       string `yaml:"webhook_path" json:"webhook_path"`
}

type Router struct {
	TriggerPrefix         string   `yaml:"trigger_prefix" json:"trigger_prefix"`
	AllowKeywords         []string `yaml:"allow_keywords" json:"allow_keywords"`
	DenyKeywords          []string `yaml:"deny_keywords" json:"deny_keywords"`
	DefaultTimeoutSeconds int      `yaml:"default_timeout_seconds" json:"default_timeout_seconds"`
}

type Claude struct {
	Binary               string   `yaml:"binary" json:"binary"`
	CommonArgs           []string `yaml:"common_args" json:"common_args"`
	MaxRestarts          int      `yaml:"max_restarts" json:"max_restarts"`
	RestartWindowSeconds int      `yaml:"restart_window_seconds" json:"restart_window_seconds"`
}

type Project struct {
	Name           string   `yaml:"name" json:"name"`
	Path           string   `yaml:"path" json:"path"`
	Args           []string `yaml:"args,omitempty" json:"args,omitempty"`
	TimeoutSeconds int      `yaml:"timeout_seconds,omitempty" json:"timeout_seconds,omitempty"`
	Enabled        bool     `yaml:"enabled" json:"enabled"`
}

type Logging struct {
	Level      string `yaml:"level" json:"level"`
	Dir        string `yaml:"dir" json:"dir"`
	MaxSizeMB  int    `yaml:"max_size_mb" json:"max_size_mb"`
	MaxAgeDays int    `yaml:"max_age_days" json:"max_age_days"`
	MaxBackups int    `yaml:"max_backups" json:"max_backups"`
}

// Defaults returns a fresh Config populated with sensible first-run values.
func Defaults() *Config {
	return &Config{
		Server: Server{
			Bind:            "127.0.0.1",
			Port:            7788,
			AutoOpenBrowser: true,
		},
		Feishu: Feishu{
			WebhookPath: "/webhook/feishu",
			BotName:     "ClaudeBot",
		},
		Router: Router{
			TriggerPrefix:         "#",
			DenyKeywords:          []string{"rm -rf", "sudo", "format"},
			DefaultTimeoutSeconds: 300,
		},
		Claude: Claude{
			CommonArgs:           []string{"-p", "--output-format", "stream-json"},
			MaxRestarts:          5,
			RestartWindowSeconds: 600,
		},
		Projects: []Project{},
		Logging: Logging{
			Level:      "INFO",
			Dir:        "./logs",
			MaxSizeMB:  50,
			MaxAgeDays: 14,
			MaxBackups: 10,
		},
	}
}

// Store owns the config lifecycle: loading, writing, and broadcasting changes.
type Store struct {
	mu   sync.RWMutex
	path string
	key  []byte
	cfg  *Config
	subs []chan<- *Config
}

// Open reads the config from disk or creates it from defaults if missing.
// Secret fields are decrypted in place.
func Open(path string) (*Store, error) {
	s := &Store{
		path: path,
		key:  deriveKey(machineID()),
	}
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		s.cfg = Defaults()
		if err := s.saveLocked(); err != nil {
			return nil, fmt.Errorf("write default config: %w", err)
		}
		return s, nil
	} else if err != nil {
		return nil, err
	}
	cfg, err := s.readFromDisk()
	if err != nil {
		return nil, err
	}
	s.cfg = cfg
	return s, nil
}

// Current returns a deep-ish copy of the in-memory config (projects slice copied).
func (s *Store) Current() *Config {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return cloneCfg(s.cfg)
}

// cloneCfg is the lock-free clone helper used by both Current (with RLock held)
// and Replace (with write lock held, where RLock would deadlock).
func cloneCfg(c *Config) *Config {
	out := *c
	out.Projects = append([]Project(nil), c.Projects...)
	return &out
}

// Masked returns the config with secret fields replaced by a fixed mask.
func (s *Store) Masked() *Config {
	c := s.Current()
	c.Feishu.AppSecret = maskIfSet(c.Feishu.AppSecret)
	c.Feishu.VerificationToken = maskIfSet(c.Feishu.VerificationToken)
	c.Feishu.EncryptKey = maskIfSet(c.Feishu.EncryptKey)
	c.Server.AuthPassword = maskIfSet(c.Server.AuthPassword)
	return c
}

func maskIfSet(v string) string {
	if v == "" {
		return ""
	}
	return "••••••••"
}

// Reveal returns a plaintext secret field by dotted path.
func (s *Store) Reveal(field string) (string, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	switch field {
	case "feishu.app_secret":
		return s.cfg.Feishu.AppSecret, nil
	case "feishu.verification_token":
		return s.cfg.Feishu.VerificationToken, nil
	case "feishu.encrypt_key":
		return s.cfg.Feishu.EncryptKey, nil
	case "server.auth_password":
		return s.cfg.Server.AuthPassword, nil
	}
	return "", fmt.Errorf("unknown field %q", field)
}

// Replace applies a new config after validation, persists it, and notifies
// subscribers. It returns whether the change requires a process restart
// (bind/port/logging.dir changes).
func (s *Store) Replace(next *Config) (requiresRestart bool, err error) {
	if err := Validate(next); err != nil {
		return false, err
	}
	s.mu.Lock()
	old := s.cfg
	mergeSecrets(next, old)
	s.cfg = next
	if err := s.saveLocked(); err != nil {
		s.cfg = old
		s.mu.Unlock()
		return false, err
	}
	requiresRestart = old.Server.Bind != next.Server.Bind ||
		old.Server.Port != next.Server.Port ||
		old.Logging.Dir != next.Logging.Dir
	subs := append([]chan<- *Config(nil), s.subs...)
	cfgCopy := cloneCfg(s.cfg)
	s.mu.Unlock()

	for _, ch := range subs {
		select {
		case ch <- cfgCopy:
		default:
		}
	}
	return requiresRestart, nil
}

// Subscribe returns a channel fed a copy of Config whenever Replace succeeds.
func (s *Store) Subscribe() <-chan *Config {
	ch := make(chan *Config, 4)
	s.mu.Lock()
	s.subs = append(s.subs, ch)
	s.mu.Unlock()
	return ch
}

// mergeSecrets replaces mask placeholders in `next` with the real values from
// `old`, so the UI can PUT the masked config back without clobbering secrets.
func mergeSecrets(next, old *Config) {
	unmask := func(new, existing string) string {
		if new == "••••••••" {
			return existing
		}
		return new
	}
	next.Feishu.AppSecret = unmask(next.Feishu.AppSecret, old.Feishu.AppSecret)
	next.Feishu.VerificationToken = unmask(next.Feishu.VerificationToken, old.Feishu.VerificationToken)
	next.Feishu.EncryptKey = unmask(next.Feishu.EncryptKey, old.Feishu.EncryptKey)
	next.Server.AuthPassword = unmask(next.Server.AuthPassword, old.Server.AuthPassword)
}

var projectNameRe = regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)

// Validate checks invariants before a Config is accepted.
func Validate(c *Config) error {
	if c.Server.Port < 1 || c.Server.Port > 65535 {
		return fmt.Errorf("server.port out of range: %d", c.Server.Port)
	}
	if c.Server.Bind != "127.0.0.1" && c.Server.Bind != "localhost" {
		if c.Server.AuthPassword == "" {
			return errors.New("non-localhost bind requires server.auth_password")
		}
	}
	names := map[string]struct{}{}
	for i, p := range c.Projects {
		if !projectNameRe.MatchString(p.Name) {
			return fmt.Errorf("projects[%d].name invalid: %q", i, p.Name)
		}
		if _, dup := names[p.Name]; dup {
			return fmt.Errorf("duplicate project name: %q", p.Name)
		}
		names[p.Name] = struct{}{}
		if p.Path == "" {
			return fmt.Errorf("projects[%d].path required", i)
		}
		if info, err := os.Stat(p.Path); err != nil || !info.IsDir() {
			return fmt.Errorf("projects[%d].path not a directory: %s", i, p.Path)
		}
	}
	return nil
}

func (s *Store) readFromDisk() (*Config, error) {
	data, err := os.ReadFile(s.path)
	if err != nil {
		return nil, err
	}
	var cfg Config
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return nil, err
	}
	for _, f := range []*string{
		&cfg.Feishu.AppSecret,
		&cfg.Feishu.VerificationToken,
		&cfg.Feishu.EncryptKey,
		&cfg.Server.AuthPassword,
	} {
		pt, err := decrypt(*f, s.key)
		if err != nil {
			return nil, fmt.Errorf("decrypt secret: %w", err)
		}
		*f = pt
	}
	return &cfg, nil
}

// saveLocked persists the current in-memory config. Caller must hold s.mu.
func (s *Store) saveLocked() error {
	// Clone before encrypting so the in-memory copy stays plaintext.
	out := *s.cfg
	var err error
	if out.Feishu.AppSecret, err = encrypt(out.Feishu.AppSecret, s.key); err != nil {
		return err
	}
	if out.Feishu.VerificationToken, err = encrypt(out.Feishu.VerificationToken, s.key); err != nil {
		return err
	}
	if out.Feishu.EncryptKey, err = encrypt(out.Feishu.EncryptKey, s.key); err != nil {
		return err
	}
	if out.Server.AuthPassword, err = encrypt(out.Server.AuthPassword, s.key); err != nil {
		return err
	}
	buf, err := yaml.Marshal(&out)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o755); err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, buf, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.path)
}
