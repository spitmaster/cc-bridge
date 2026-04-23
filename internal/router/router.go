// Package router parses incoming Feishu messages, dispatches them to the
// right Claude project, streams output back, and sends the consolidated
// reply to Feishu.
package router

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/cc-bridge/cc-bridge/internal/claude"
	"github.com/cc-bridge/cc-bridge/internal/config"
	"github.com/cc-bridge/cc-bridge/internal/events"
	"github.com/cc-bridge/cc-bridge/internal/feishu"
)

// Router glues Feishu → Claude → Feishu.
type Router struct {
	mu       sync.RWMutex
	prefix   string
	allow    []string
	deny     []string
	timeout  time.Duration

	feishu   *feishu.Client
	claude   *claude.Manager
	log      *zap.Logger
	bus      *events.Bus
}

// New returns a Router configured from cfg.
func New(cfg *config.Config, f *feishu.Client, cm *claude.Manager, log *zap.Logger, bus *events.Bus) *Router {
	r := &Router{feishu: f, claude: cm, log: log, bus: bus}
	r.Apply(cfg)
	return r
}

// Apply refreshes routing parameters from a new config snapshot.
func (r *Router) Apply(cfg *config.Config) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.prefix = cfg.Router.TriggerPrefix
	if r.prefix == "" {
		r.prefix = "#"
	}
	r.allow = append([]string(nil), cfg.Router.AllowKeywords...)
	r.deny = append([]string(nil), cfg.Router.DenyKeywords...)
	r.timeout = time.Duration(cfg.Router.DefaultTimeoutSeconds) * time.Second
	if r.timeout == 0 {
		r.timeout = 5 * time.Minute
	}
}

// Parsed represents a validated, dispatchable message.
type Parsed struct {
	Project string
	Prompt  string
}

// Parse extracts project + prompt from raw text. Formats accepted:
//   "#project content..."
//   "@BotName #project content..."
// Returns an error if the format is not recognised or prefix missing.
func (r *Router) Parse(raw string) (*Parsed, error) {
	text := stripBotMention(raw, r.feishu.BotName())
	text = strings.TrimSpace(text)
	r.mu.RLock()
	prefix := r.prefix
	r.mu.RUnlock()
	if !strings.HasPrefix(text, prefix) {
		return nil, fmt.Errorf("missing trigger prefix %q", prefix)
	}
	rest := strings.TrimSpace(text[len(prefix):])
	if rest == "" {
		return nil, errors.New("empty message")
	}
	parts := strings.SplitN(rest, " ", 2)
	project := parts[0]
	if project == "" {
		return nil, errors.New("project name missing")
	}
	var prompt string
	if len(parts) == 2 {
		prompt = strings.TrimSpace(parts[1])
	}
	if prompt == "" {
		return nil, errors.New("prompt missing")
	}
	return &Parsed{Project: project, Prompt: prompt}, nil
}

// Screen runs allow/deny filters against the parsed prompt. Returns a reason
// when the message should be rejected.
func (r *Router) Screen(p *Parsed) error {
	r.mu.RLock()
	allow := r.allow
	deny := r.deny
	r.mu.RUnlock()
	lo := strings.ToLower(p.Prompt)
	for _, d := range deny {
		if d == "" {
			continue
		}
		if strings.Contains(lo, strings.ToLower(d)) {
			return fmt.Errorf("blocked by deny keyword: %s", d)
		}
	}
	if len(allow) > 0 {
		ok := false
		for _, a := range allow {
			if a == "" {
				continue
			}
			if strings.Contains(lo, strings.ToLower(a)) {
				ok = true
				break
			}
		}
		if !ok {
			return errors.New("not matching any allow keyword")
		}
	}
	return nil
}

// HandleFeishu parses, dispatches, consolidates output, and replies to Feishu.
// It returns after the reply has been sent (or an error has been reported).
func (r *Router) HandleFeishu(ctx context.Context, evt *feishu.Event) {
	r.bus.Publish("feishu_message_in", map[string]any{
		"chat_id":    evt.ChatID,
		"sender_id":  evt.SenderID,
		"message_id": evt.MessageID,
		"text":       evt.Text,
	})

	parsed, err := r.Parse(evt.Text)
	if err != nil {
		r.replyError(ctx, evt, fmt.Sprintf("无法识别指令:%s\n示例:#project-a 修复 foo.go 的空指针", err))
		return
	}
	if err := r.Screen(parsed); err != nil {
		r.replyError(ctx, evt, "指令被拦截:"+err.Error())
		return
	}

	r.mu.RLock()
	timeout := r.timeout
	r.mu.RUnlock()
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	reqID := fmt.Sprintf("feishu-%d", time.Now().UnixNano())
	ch, err := r.claude.Send(runCtx, parsed.Project, parsed.Prompt, reqID)
	if err != nil {
		r.replyError(ctx, evt, "执行失败:"+err.Error())
		return
	}

	var buf strings.Builder
	for chunk := range ch {
		if chunk.Final != "" {
			buf.Reset()
			buf.WriteString(chunk.Final)
		} else if chunk.Text != "" {
			buf.WriteString(chunk.Text)
		} else if chunk.Err != "" && buf.Len() == 0 {
			// Only surface stderr if no real output arrived.
			buf.WriteString("[stderr] " + chunk.Err)
		}
	}

	reply := strings.TrimSpace(buf.String())
	if reply == "" {
		reply = "(Claude 未返回任何内容)"
	}
	r.sendReply(ctx, evt, reply)
}

func (r *Router) replyError(ctx context.Context, evt *feishu.Event, msg string) {
	r.log.Warn("router.reject", zap.String("reason", msg), zap.String("text", evt.Text))
	r.sendReply(ctx, evt, msg)
}

func (r *Router) sendReply(ctx context.Context, evt *feishu.Event, text string) {
	// Feishu single-message limit (~30KB for text). Split if needed.
	for _, chunk := range splitForFeishu(text, 4000) {
		var err error
		if evt.MessageID != "" {
			err = r.feishu.Reply(ctx, evt.MessageID, chunk)
		} else if evt.ChatID != "" {
			err = r.feishu.SendText(ctx, evt.ChatID, chunk)
		} else {
			err = errors.New("no chat_id and no message_id on event")
		}
		if err != nil {
			r.log.Error("feishu send failed", zap.Error(err))
		}
		r.bus.Publish("feishu_message_out", map[string]any{
			"chat_id":    evt.ChatID,
			"message_id": evt.MessageID,
			"text":       chunk,
			"error":      errString(err),
		})
	}
}

func splitForFeishu(s string, max int) []string {
	if len(s) <= max {
		return []string{s}
	}
	var parts []string
	for len(s) > max {
		cut := max
		if i := strings.LastIndexByte(s[:max], '\n'); i > max/2 {
			cut = i
		}
		parts = append(parts, s[:cut])
		s = strings.TrimLeft(s[cut:], "\n")
	}
	if s != "" {
		parts = append(parts, s)
	}
	return parts
}

// stripBotMention removes a leading "@BotName" and normalises the Feishu
// placeholder "@_user_N" that appears in mention-text messages.
func stripBotMention(text, botName string) string {
	t := text
	if botName != "" {
		lower := strings.ToLower(t)
		probe := "@" + strings.ToLower(botName)
		if strings.HasPrefix(lower, probe) {
			t = strings.TrimSpace(t[len(probe):])
		}
	}
	// Feishu frequently prefixes mentions with tokens like "@_user_1 "
	for strings.HasPrefix(t, "@_user_") {
		if i := strings.IndexByte(t, ' '); i > 0 {
			t = strings.TrimSpace(t[i+1:])
		} else {
			break
		}
	}
	return t
}

func errString(e error) string {
	if e == nil {
		return ""
	}
	return e.Error()
}
