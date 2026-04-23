// Package feishu handles webhook verification and outbound message sending.
// It does NOT parse messages — that's the router's job — it only validates
// requests, decodes the bot event envelope, and exposes a SendText helper.
package feishu

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/cc-bridge/cc-bridge/internal/config"
	"github.com/cc-bridge/cc-bridge/internal/events"
)

// Client is a lazily-initialised Feishu bot client. It holds a token cache
// and lets callers swap credentials at runtime via UpdateCreds (used by the
// config hot-reload path).
type Client struct {
	mu         sync.RWMutex
	appID      string
	appSecret  string
	verifyTok  string
	encryptKey string
	botName    string

	token    string
	tokenExp time.Time

	http *http.Client
	log  *zap.Logger
	bus  *events.Bus
}

// New creates a client initialised from cfg. Creds may later change via
// UpdateCreds without reconstructing the client.
func New(cfg config.Feishu, log *zap.Logger, bus *events.Bus) *Client {
	return &Client{
		appID:      cfg.AppID,
		appSecret:  cfg.AppSecret,
		verifyTok:  cfg.VerificationToken,
		encryptKey: cfg.EncryptKey,
		botName:    cfg.BotName,
		http:       &http.Client{Timeout: 10 * time.Second},
		log:        log,
		bus:        bus,
	}
}

// UpdateCreds swaps in new credentials, invalidating any cached token.
func (c *Client) UpdateCreds(cfg config.Feishu) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.appID = cfg.AppID
	c.appSecret = cfg.AppSecret
	c.verifyTok = cfg.VerificationToken
	c.encryptKey = cfg.EncryptKey
	c.botName = cfg.BotName
	c.token = ""
	c.tokenExp = time.Time{}
}

// BotName returns the configured bot name (used by the router to strip @).
func (c *Client) BotName() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.botName
}

// Event is the normalised, decrypted message envelope passed to the router.
type Event struct {
	Type      string // "url_verification" | "message_receive" | "unknown"
	Challenge string // for url_verification
	ChatID    string
	SenderID  string
	MessageID string
	MsgType   string // "text" | ...
	Text      string // extracted plain text (for text messages)
	RawEvent  map[string]any
}

// Decode parses and verifies a Feishu webhook body.
// On url_verification challenges it returns an Event with Type/Challenge set.
func (c *Client) Decode(body []byte) (*Event, error) {
	c.mu.RLock()
	encryptKey := c.encryptKey
	verifyTok := c.verifyTok
	c.mu.RUnlock()

	// If encrypt_key is configured, body has a single {"encrypt":"..."} field.
	if encryptKey != "" {
		var wrap struct {
			Encrypt string `json:"encrypt"`
		}
		if err := json.Unmarshal(body, &wrap); err == nil && wrap.Encrypt != "" {
			plain, err := decryptPayload(encryptKey, wrap.Encrypt)
			if err != nil {
				return nil, fmt.Errorf("decrypt webhook: %w", err)
			}
			body = plain
		}
	}

	var env map[string]any
	if err := json.Unmarshal(body, &env); err != nil {
		return nil, fmt.Errorf("parse json: %w", err)
	}

	// url_verification challenge (Feishu event subscription setup)
	if t, _ := env["type"].(string); t == "url_verification" {
		// Optional token check (Feishu also sends a token field)
		if verifyTok != "" {
			if tok, _ := env["token"].(string); tok != "" && tok != verifyTok {
				return nil, errors.New("verification token mismatch")
			}
		}
		ch, _ := env["challenge"].(string)
		return &Event{Type: "url_verification", Challenge: ch}, nil
	}

	// v2 event envelope: { schema, header, event }
	hdr, _ := env["header"].(map[string]any)
	if verifyTok != "" && hdr != nil {
		if tok, _ := hdr["token"].(string); tok != "" && tok != verifyTok {
			return nil, errors.New("verification token mismatch")
		}
	}
	evt, _ := env["event"].(map[string]any)
	if evt == nil {
		return &Event{Type: "unknown", RawEvent: env}, nil
	}

	message, _ := evt["message"].(map[string]any)
	sender, _ := evt["sender"].(map[string]any)
	out := &Event{
		Type:     "message_receive",
		RawEvent: evt,
	}
	if message != nil {
		out.ChatID, _ = message["chat_id"].(string)
		out.MessageID, _ = message["message_id"].(string)
		out.MsgType, _ = message["message_type"].(string)
		if content, ok := message["content"].(string); ok && out.MsgType == "text" {
			var c struct{ Text string `json:"text"` }
			if err := json.Unmarshal([]byte(content), &c); err == nil {
				out.Text = c.Text
			}
		}
	}
	if sender != nil {
		if idObj, ok := sender["sender_id"].(map[string]any); ok {
			if v, ok := idObj["open_id"].(string); ok {
				out.SenderID = v
			}
		}
	}
	return out, nil
}

// decryptPayload implements Feishu's AES-256-CBC encrypt/decrypt scheme.
// Key = SHA256(encrypt_key); IV = first 16 bytes of ciphertext.
func decryptPayload(encryptKey, b64 string) ([]byte, error) {
	ct, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return nil, err
	}
	if len(ct) < aes.BlockSize {
		return nil, errors.New("ciphertext too short")
	}
	keyHash := sha256.Sum256([]byte(encryptKey))
	block, err := aes.NewCipher(keyHash[:])
	if err != nil {
		return nil, err
	}
	iv := ct[:aes.BlockSize]
	ct = ct[aes.BlockSize:]
	if len(ct)%aes.BlockSize != 0 {
		return nil, errors.New("ciphertext not block-aligned")
	}
	mode := cipher.NewCBCDecrypter(block, iv)
	mode.CryptBlocks(ct, ct)
	// PKCS#7 unpad
	if len(ct) == 0 {
		return nil, errors.New("empty plaintext")
	}
	pad := int(ct[len(ct)-1])
	if pad <= 0 || pad > aes.BlockSize || pad > len(ct) {
		return nil, errors.New("bad padding")
	}
	return ct[:len(ct)-pad], nil
}

// SendText posts a text message to the given chat_id.
func (c *Client) SendText(ctx context.Context, chatID, text string) error {
	body := map[string]any{
		"receive_id": chatID,
		"msg_type":   "text",
		"content":    mustJSON(map[string]string{"text": text}),
	}
	return c.postMessage(ctx, "chat_id", body)
}

// Reply sends a text reply in-thread to an existing message.
func (c *Client) Reply(ctx context.Context, messageID, text string) error {
	body := map[string]any{
		"msg_type": "text",
		"content":  mustJSON(map[string]string{"text": text}),
	}
	return c.doJSON(ctx, http.MethodPost,
		fmt.Sprintf("https://open.feishu.cn/open-apis/im/v1/messages/%s/reply", messageID),
		body, nil)
}

func (c *Client) postMessage(ctx context.Context, idType string, body map[string]any) error {
	url := "https://open.feishu.cn/open-apis/im/v1/messages?receive_id_type=" + idType
	return c.doJSON(ctx, http.MethodPost, url, body, nil)
}

func (c *Client) doJSON(ctx context.Context, method, url string, body any, out any) error {
	tok, err := c.tenantToken(ctx)
	if err != nil {
		return err
	}
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rdr = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, rdr)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("feishu %s %s: %d %s", method, url, resp.StatusCode, string(data))
	}
	var result struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(data, &result); err != nil {
		return fmt.Errorf("parse response: %w (%s)", err, string(data))
	}
	if result.Code != 0 {
		return fmt.Errorf("feishu api error: code=%d msg=%s", result.Code, result.Msg)
	}
	if out != nil && len(result.Data) > 0 {
		return json.Unmarshal(result.Data, out)
	}
	return nil
}

func (c *Client) tenantToken(ctx context.Context) (string, error) {
	c.mu.RLock()
	if c.token != "" && time.Now().Before(c.tokenExp) {
		t := c.token
		c.mu.RUnlock()
		return t, nil
	}
	c.mu.RUnlock()

	c.mu.Lock()
	defer c.mu.Unlock()
	if c.token != "" && time.Now().Before(c.tokenExp) {
		return c.token, nil
	}
	if c.appID == "" || c.appSecret == "" {
		return "", errors.New("feishu credentials not configured")
	}
	reqBody, _ := json.Marshal(map[string]string{
		"app_id":     c.appID,
		"app_secret": c.appSecret,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		"https://open.feishu.cn/open-apis/auth/v3/tenant_access_token/internal",
		bytes.NewReader(reqBody))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	resp, err := c.http.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	var tr struct {
		Code              int    `json:"code"`
		Msg               string `json:"msg"`
		TenantAccessToken string `json:"tenant_access_token"`
		Expire            int    `json:"expire"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&tr); err != nil {
		return "", err
	}
	if tr.Code != 0 {
		return "", fmt.Errorf("tenant_access_token: code=%d msg=%s", tr.Code, tr.Msg)
	}
	c.token = tr.TenantAccessToken
	// Refresh 60s before expiry to avoid edge races.
	c.tokenExp = time.Now().Add(time.Duration(max(tr.Expire-60, 60)) * time.Second)
	return c.token, nil
}

// TestCreds does a one-off tenant-token exchange with arbitrary creds,
// returning the expiry on success. It never mutates the client's state.
func TestCreds(ctx context.Context, appID, appSecret string) (int, error) {
	body, _ := json.Marshal(map[string]string{
		"app_id": appID, "app_secret": appSecret,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		"https://open.feishu.cn/open-apis/auth/v3/tenant_access_token/internal",
		bytes.NewReader(body))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	var tr struct {
		Code   int    `json:"code"`
		Msg    string `json:"msg"`
		Expire int    `json:"expire"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&tr); err != nil {
		return 0, err
	}
	if tr.Code != 0 {
		return 0, fmt.Errorf("code=%d msg=%s", tr.Code, tr.Msg)
	}
	return tr.Expire, nil
}

func mustJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}
