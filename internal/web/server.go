// Package web wires HTTP routes, REST handlers, and SSE streaming.
package web

import (
	"context"
	"crypto/subtle"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"io/fs"
	"net/http"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/cc-bridge/cc-bridge/internal/claude"
	"github.com/cc-bridge/cc-bridge/internal/config"
	"github.com/cc-bridge/cc-bridge/internal/events"
	"github.com/cc-bridge/cc-bridge/internal/feishu"
	"github.com/cc-bridge/cc-bridge/internal/router"
)

//go:embed all:assets
var assetsFS embed.FS

// Deps bundles collaborators so the handler set stays thin.
type Deps struct {
	Store    *config.Store
	Claude   *claude.Manager
	Feishu   *feishu.Client
	Router   *router.Router
	Bus      *events.Bus
	Logger   *zap.Logger
	Version  string
	StartAt  time.Time
}

// Server is the cc-bridge HTTP server.
type Server struct {
	Deps
	mux    *http.ServeMux
	assets fs.FS
	tmpl   *template.Template
}

// New wires routes and template rendering.
func New(deps Deps) (*Server, error) {
	s := &Server{Deps: deps, mux: http.NewServeMux()}

	sub, err := fs.Sub(assetsFS, "assets")
	if err != nil {
		return nil, err
	}
	s.assets = sub

	tmpl, err := template.ParseFS(sub, "templates/*.html")
	if err != nil {
		return nil, fmt.Errorf("parse templates: %w", err)
	}
	s.tmpl = tmpl

	s.routes()
	return s, nil
}

// Handler returns the root handler, wrapped with Basic Auth when the server
// is bound to a non-loopback address.
func (s *Server) Handler() http.Handler {
	return s.authMiddleware(s.mux)
}

func (s *Server) routes() {
	// Static assets (/static/...)
	staticFS, _ := fs.Sub(s.assets, "static")
	s.mux.Handle("GET /static/", http.StripPrefix("/static/", http.FileServer(http.FS(staticFS))))

	// UI
	s.mux.HandleFunc("GET /{$}", s.handleIndex)

	// Feishu webhook
	s.mux.HandleFunc("POST /webhook/feishu", s.handleFeishuWebhook)

	// REST API
	s.mux.HandleFunc("GET /api/health", s.handleHealth)
	s.mux.HandleFunc("GET /api/config", s.handleGetConfig)
	s.mux.HandleFunc("PUT /api/config", s.handlePutConfig)
	s.mux.HandleFunc("GET /api/config/reveal", s.handleReveal)
	s.mux.HandleFunc("POST /api/config/test-feishu", s.handleTestFeishu)

	s.mux.HandleFunc("GET /api/projects", s.handleGetProjects)
	s.mux.HandleFunc("POST /api/projects/{name}/start", s.handleProjectAction("start"))
	s.mux.HandleFunc("POST /api/projects/{name}/stop", s.handleProjectAction("stop"))
	s.mux.HandleFunc("POST /api/projects/{name}/restart", s.handleProjectAction("restart"))
	s.mux.HandleFunc("POST /api/projects/{name}/send", s.handleProjectSend)

	// SSE
	s.mux.HandleFunc("GET /events", s.handleEvents)
}

// -------- middleware --------

func (s *Server) authMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cfg := s.Store.Current()
		if isLoopback(cfg.Server.Bind) || cfg.Server.AuthPassword == "" {
			next.ServeHTTP(w, r)
			return
		}
		_, pw, ok := r.BasicAuth()
		if !ok || subtle.ConstantTimeCompare([]byte(pw), []byte(cfg.Server.AuthPassword)) != 1 {
			w.Header().Set("WWW-Authenticate", `Basic realm="cc-bridge"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func isLoopback(bind string) bool {
	return bind == "" || bind == "127.0.0.1" || bind == "localhost" || bind == "::1"
}

// -------- UI --------

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	cfg := s.Store.Current()
	data := map[string]any{
		"BindWarning": !isLoopback(cfg.Server.Bind),
		"Bind":        cfg.Server.Bind,
		"Port":        cfg.Server.Port,
		"Version":     s.Version,
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := s.tmpl.ExecuteTemplate(w, "index.html", data); err != nil {
		s.Logger.Error("render index", zap.Error(err))
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}

// -------- health / config --------

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"status":         "ok",
		"version":        s.Version,
		"uptime_seconds": int(time.Since(s.StartAt).Seconds()),
		"process_count":  len(s.Claude.Snapshot()),
	})
}

func (s *Server) handleGetConfig(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.Store.Masked())
}

func (s *Server) handlePutConfig(w http.ResponseWriter, r *http.Request) {
	var next config.Config
	if err := json.NewDecoder(r.Body).Decode(&next); err != nil {
		writeError(w, http.StatusBadRequest, "parse body: "+err.Error())
		return
	}
	requiresRestart, err := s.Store.Replace(&next)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":               true,
		"requires_restart": requiresRestart,
	})
}

func (s *Server) handleReveal(w http.ResponseWriter, r *http.Request) {
	field := r.URL.Query().Get("field")
	val, err := s.Store.Reveal(field)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"value": val})
}

func (s *Server) handleTestFeishu(w http.ResponseWriter, r *http.Request) {
	var body struct {
		AppID     string `json:"app_id"`
		AppSecret string `json:"app_secret"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	// If secret is masked, reveal from stored config.
	if body.AppSecret == "••••••••" {
		cur := s.Store.Current()
		body.AppSecret = cur.Feishu.AppSecret
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	exp, err := feishu.TestCreds(ctx, body.AppID, body.AppSecret)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "tenant_access_token_expires_in": exp})
}

// -------- projects --------

func (s *Server) handleGetProjects(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.Claude.Snapshot())
}

func (s *Server) handleProjectAction(action string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		name := r.PathValue("name")
		var err error
		switch action {
		case "start":
			err = s.Claude.Start(name)
		case "stop":
			err = s.Claude.Stop(name)
		case "restart":
			err = s.Claude.Restart(name)
		}
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		p, _ := s.Claude.Get(name)
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "state": p.State})
	}
}

func (s *Server) handleProjectSend(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	var body struct {
		Content string `json:"content"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if strings.TrimSpace(body.Content) == "" {
		writeError(w, http.StatusBadRequest, "content required")
		return
	}
	reqID := fmt.Sprintf("web-%d", time.Now().UnixNano())
	// Detach from the request's ctx so the HTTP response can return immediately
	// while the subprocess streams into the event bus.
	bgCtx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	go func() {
		defer cancel()
		ch, err := s.Claude.Send(bgCtx, name, body.Content, reqID)
		if err != nil {
			s.Logger.Error("web send failed", zap.String("project", name), zap.Error(err))
			return
		}
		for range ch {
			// Events already published by the manager; we just drain.
		}
	}()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "request_id": reqID})
}

// -------- Feishu webhook --------

func (s *Server) handleFeishuWebhook(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	evt, err := s.Feishu.Decode(body)
	if err != nil {
		s.Logger.Warn("feishu decode failed", zap.Error(err))
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	switch evt.Type {
	case "url_verification":
		writeJSON(w, http.StatusOK, map[string]string{"challenge": evt.Challenge})
		return
	case "message_receive":
		// Ack fast, process async.
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		go s.Router.HandleFeishu(context.Background(), evt)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "ignored": true})
}

// -------- SSE --------

func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	topics := splitCSV(r.URL.Query().Get("topics"))
	ch, cancel := s.Bus.Subscribe(topics...)
	defer cancel()

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	flusher.Flush()

	// Replay recent history so late joiners see context.
	for _, ev := range s.Bus.Recent() {
		if !matchTopic(ev.Topic, topics) {
			continue
		}
		writeEvent(w, ev)
	}
	flusher.Flush()

	pingTicker := time.NewTicker(15 * time.Second)
	defer pingTicker.Stop()

	ctx := r.Context()
	for {
		select {
		case <-ctx.Done():
			return
		case ev, ok := <-ch:
			if !ok {
				return
			}
			writeEvent(w, ev)
			flusher.Flush()
		case <-pingTicker.C:
			fmt.Fprintf(w, ": ping\n\n")
			flusher.Flush()
		}
	}
}

func writeEvent(w io.Writer, ev events.Event) {
	b, err := json.Marshal(map[string]any{
		"ts":      ev.Time.Format(time.RFC3339Nano),
		"payload": ev.Payload,
	})
	if err != nil {
		return
	}
	fmt.Fprintf(w, "event: %s\ndata: %s\n\n", ev.Topic, b)
}

func matchTopic(topic string, wanted []string) bool {
	if len(wanted) == 0 {
		return true
	}
	for _, w := range wanted {
		if w == topic {
			return true
		}
	}
	return false
}

func splitCSV(s string) []string {
	if s == "" {
		return nil
	}
	parts := strings.Split(s, ",")
	out := parts[:0]
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

// -------- helpers --------

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

// ErrNotFound is used by clients when they expect a typed error.
var ErrNotFound = errors.New("not found")
