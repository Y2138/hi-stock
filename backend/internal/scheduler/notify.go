package scheduler

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/smtp"
	"strconv"
	"strings"
	"time"
)

// SendFeishuWebhook sends a signed or unsigned Feishu custom-bot message.
// The signSecret never enters logs or error messages.
func SendFeishuWebhook(ctx context.Context, client *http.Client, webhookURL, signSecret, title, content string) error {
	if strings.TrimSpace(webhookURL) == "" {
		return fmt.Errorf("feishu webhook url is empty")
	}
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	text := content
	if title != "" {
		text = title + "\n" + content
	}
	payload := map[string]any{
		"msg_type": "text",
		"content":  map[string]any{"text": text},
	}
	if strings.TrimSpace(signSecret) != "" {
		ts := strconv.FormatInt(time.Now().Unix(), 10)
		stringToSign := ts + "\n" + signSecret
		mac := hmac.New(sha256.New, []byte(stringToSign))
		payload["timestamp"] = ts
		payload["sign"] = base64.StdEncoding.EncodeToString(mac.Sum(nil))
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, webhookURL, bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("feishu request failed: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode >= 400 {
		return fmt.Errorf("feishu HTTP %d", resp.StatusCode)
	}
	var env struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
	}
	if err := json.Unmarshal(body, &env); err == nil && env.Code != 0 {
		return fmt.Errorf("feishu code=%d msg=%s", env.Code, env.Msg)
	}
	return nil
}

type SMTPConfig struct {
	Host        string
	Port        int
	User        string
	Password    string `json:"-"`
	FromAddress string
}

// SendEmail sends a plain UTF-8 email via SMTP. Password never enters logs or errors.
func SendEmail(cfg SMTPConfig, recipients []string, subject, body string) error {
	if strings.TrimSpace(cfg.Host) == "" || len(recipients) == 0 {
		return fmt.Errorf("smtp host or recipients missing")
	}
	if cfg.Port <= 0 {
		cfg.Port = 587
	}
	from := cfg.FromAddress
	if from == "" {
		from = cfg.User
	}
	msg := fmt.Sprintf("From: %s\r\nTo: %s\r\nSubject: %s\r\nMIME-Version: 1.0\r\nContent-Type: text/plain; charset=UTF-8\r\n\r\n%s",
		from, strings.Join(recipients, ", "), subject, body)
	var auth smtp.Auth
	if cfg.User != "" {
		auth = smtp.PlainAuth("", cfg.User, cfg.Password, cfg.Host)
	}
	addr := fmt.Sprintf("%s:%d", cfg.Host, cfg.Port)
	return smtp.SendMail(addr, auth, from, recipients, []byte(msg))
}
