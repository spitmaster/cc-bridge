// Package logger wraps zap with file rotation and mirrors every log record
// to the event bus so the Web UI can stream logs in real time.
package logger

import (
	"os"
	"path/filepath"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"gopkg.in/natefinch/lumberjack.v2"

	"github.com/cc-bridge/cc-bridge/internal/events"
)

// Config controls log sink behaviour.
type Config struct {
	Level      string
	Dir        string
	MaxSizeMB  int
	MaxAgeDays int
	MaxBackups int
}

// New builds a zap.Logger that writes JSON to a rotating file, pretty-prints
// to stdout, and publishes each record to the given event bus.
func New(cfg Config, bus *events.Bus) (*zap.Logger, error) {
	if cfg.Dir == "" {
		cfg.Dir = "logs"
	}
	if err := os.MkdirAll(cfg.Dir, 0o755); err != nil {
		return nil, err
	}

	level := zapcore.InfoLevel
	_ = level.UnmarshalText([]byte(cfg.Level))

	fileEnc := zapcore.NewJSONEncoder(zap.NewProductionEncoderConfig())
	consoleEncCfg := zap.NewDevelopmentEncoderConfig()
	consoleEncCfg.EncodeLevel = zapcore.CapitalColorLevelEncoder
	consoleEnc := zapcore.NewConsoleEncoder(consoleEncCfg)

	rotator := &lumberjack.Logger{
		Filename:   filepath.Join(cfg.Dir, "cc-bridge.log"),
		MaxSize:    valueOr(cfg.MaxSizeMB, 50),
		MaxAge:     valueOr(cfg.MaxAgeDays, 14),
		MaxBackups: valueOr(cfg.MaxBackups, 10),
		Compress:   false,
	}

	core := zapcore.NewTee(
		zapcore.NewCore(fileEnc, zapcore.AddSync(rotator), level),
		zapcore.NewCore(consoleEnc, zapcore.AddSync(os.Stdout), level),
		newBusCore(bus, level),
	)
	return zap.New(core, zap.AddCaller(), zap.AddStacktrace(zapcore.ErrorLevel)), nil
}

func valueOr(v, fallback int) int {
	if v <= 0 {
		return fallback
	}
	return v
}

// busCore emits every log entry to the event bus for UI streaming.
type busCore struct {
	zapcore.LevelEnabler
	bus  *events.Bus
	with []zapcore.Field
}

func newBusCore(bus *events.Bus, lvl zapcore.Level) zapcore.Core {
	return &busCore{LevelEnabler: lvl, bus: bus}
}

func (c *busCore) With(fields []zapcore.Field) zapcore.Core {
	clone := *c
	clone.with = append([]zapcore.Field(nil), c.with...)
	clone.with = append(clone.with, fields...)
	return &clone
}

func (c *busCore) Check(ent zapcore.Entry, ce *zapcore.CheckedEntry) *zapcore.CheckedEntry {
	if c.Enabled(ent.Level) {
		return ce.AddCore(ent, c)
	}
	return ce
}

func (c *busCore) Write(ent zapcore.Entry, fields []zapcore.Field) error {
	enc := zapcore.NewMapObjectEncoder()
	for _, f := range c.with {
		f.AddTo(enc)
	}
	for _, f := range fields {
		f.AddTo(enc)
	}
	project, _ := enc.Fields["project"].(string)
	payload := map[string]any{
		"ts":      ent.Time.Format(time.RFC3339Nano),
		"level":   ent.Level.CapitalString(),
		"msg":     ent.Message,
		"project": project,
		"fields":  enc.Fields,
	}
	c.bus.Publish("log", payload)
	return nil
}

func (c *busCore) Sync() error { return nil }
