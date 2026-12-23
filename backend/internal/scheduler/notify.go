package scheduler

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"mime"
	"net"
	"net/http"
	"net/smtp"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var feishuOfficialWebhookPattern = regexp.MustCompile(`^https://open\.feishu\.cn/open-apis/bot/v2/hook/[a-zA-Z0-9-]{16,100}$`)

// ValidateFeishuWebhook enforces official Feishu webhook URLs only (SSRF guard).
func ValidateFeishuWebhook(webhookURL string) error {
	trimmed := strings.TrimSpace(webhookURL)
	if !feishuOfficialWebhookPattern.MatchString(trimmed) {
		return errors.New("feishu webhook must match official https://open.feishu.cn/open-apis/bot/v2/hook/<token>")
	}
	return nil
}

// Budget the JSON string, not the rune count. Reserve space for the signed envelope.
func boundedFeishuText(text string) string {
	text = strings.NewReplacer("<", "＜", ">", "＞").Replace(strings.TrimSpace(text))
	const budget = 18 * 1024
	if raw, _ := json.Marshal(text); len(raw) <= budget {
		return text
	}
	const suffix = "\n…其余内容请在本机工作台查看。"
	runes := []rune(text)
	lo, hi := 0, min(len(runes), budget)
	for lo < hi {
		mid := (lo + hi + 1) / 2
		raw, _ := json.Marshal(string(runes[:mid]) + suffix)
		if len(raw) <= budget {
			lo = mid
		} else {
			hi = mid - 1
		}
	}
	head := string(runes[:lo])
	if i := strings.LastIndexAny(head, "。！？\n"); i > len(head)/2 {
		head = head[:i] + string([]rune(head[i:])[0])
	}
	return strings.TrimSpace(head) + suffix
}

// SendFeishuWebhook validates and sends a signed or unsigned Feishu custom-bot message.
// Redirects are blocked and signSecret never enters logs or error messages.
func SendFeishuWebhook(ctx context.Context, client *http.Client, webhookURL, signSecret, title, content string) error {
	if err := ValidateFeishuWebhook(webhookURL); err != nil {
		return err
	}
	return sendFeishuWebhookRaw(ctx, client, webhookURL, signSecret, title, content)
}

func sendFeishuWebhookRaw(ctx context.Context, client *http.Client, webhookURL, signSecret, title, content string) error {
	trimmedURL := strings.TrimSpace(webhookURL)
	if trimmedURL == "" {
		return fmt.Errorf("feishu webhook url is empty")
	}
	httpClient := client
	if httpClient == nil {
		httpClient = &http.Client{
			Timeout: 15 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return errors.New("redirects are not allowed for webhook requests")
			},
		}
	} else {
		cp := *httpClient
		cp.CheckRedirect = func(*http.Request, []*http.Request) error {
			return errors.New("redirects are not allowed for webhook requests")
		}
		httpClient = &cp
	}

	text := content
	if strings.TrimSpace(title) != "" {
		text = strings.TrimSpace(title) + "\n" + content
	}
	payload := map[string]any{
		"msg_type": "text",
		"content":  map[string]any{"text": boundedFeishuText(text)},
	}
	if strings.TrimSpace(signSecret) != "" {
		ts := strconv.FormatInt(time.Now().Unix(), 10)
		stringToSign := ts + "\n" + strings.TrimSpace(signSecret)
		mac := hmac.New(sha256.New, []byte(stringToSign))
		payload["timestamp"] = ts
		payload["sign"] = base64.StdEncoding.EncodeToString(mac.Sum(nil))
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, trimmedURL, bytes.NewReader(raw))
	if err != nil {
		return fmt.Errorf("build feishu request failed")
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("feishu request failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("feishu HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	var env struct {
		Code       *int `json:"code"`
		StatusCode *int `json:"StatusCode"`
	}
	if err != nil || json.Unmarshal(body, &env) != nil || (env.Code == nil && env.StatusCode == nil) {
		return errors.New("feishu returned no valid delivery receipt")
	}
	for _, code := range []*int{env.Code, env.StatusCode} {
		if code != nil && *code != 0 {
			return fmt.Errorf("feishu code=%d", *code)
		}
	}
	return nil
}

type SMTPConfig struct {
	Host        string
	Port        int
	Secure      bool // true = implicit TLS (465), false = STARTTLS (587)
	User        string
	Password    string `json:"-"`
	FromAddress string
}

// SendEmail sends a multipart (UTF-8 plain + HTML) email via SMTP with TLS 1.2+.
// Host, user, password, and recipients never enter returned errors.
func SendEmail(cfg SMTPConfig, recipients []string, subject, body string) error {
	host := strings.TrimSpace(cfg.Host)
	if host == "" || len(recipients) == 0 {
		return errors.New("smtp configuration incomplete")
	}
	port := cfg.Port
	if port <= 0 {
		if cfg.Secure {
			port = 465
		} else {
			port = 587
		}
	}
	from := strings.TrimSpace(cfg.FromAddress)
	if from == "" {
		from = strings.TrimSpace(cfg.User)
	}
	if from == "" {
		return errors.New("smtp sender address missing")
	}

	msgBytes := buildMultipartEmail(from, recipients, subject, body)
	addr := net.JoinHostPort(host, strconv.Itoa(port))
	tlsCfg := &tls.Config{
		ServerName: host,
		MinVersion: tls.VersionTLS12,
	}

	dialer := &net.Dialer{Timeout: 15 * time.Second}
	var client *smtp.Client
	if cfg.Secure {
		conn, err := tls.DialWithDialer(dialer, "tcp", addr, tlsCfg)
		if err != nil {
			return errors.New("smtp tls connection failed")
		}
		_ = conn.SetDeadline(time.Now().Add(25 * time.Second))
		client, err = smtp.NewClient(conn, host)
		if err != nil {
			_ = conn.Close()
			return errors.New("smtp handshake failed")
		}
	} else {
		conn, err := dialer.Dial("tcp", addr)
		if err != nil {
			return errors.New("smtp connection failed")
		}
		_ = conn.SetDeadline(time.Now().Add(25 * time.Second))
		client, err = smtp.NewClient(conn, host)
		if err != nil {
			_ = conn.Close()
			return errors.New("smtp handshake failed")
		}
		if ok, _ := client.Extension("STARTTLS"); ok {
			if err := client.StartTLS(tlsCfg); err != nil {
				_ = client.Close()
				return errors.New("smtp starttls failed")
			}
		} else {
			_ = client.Close()
			return errors.New("smtp server does not support STARTTLS")
		}
	}
	defer client.Close()

	if strings.TrimSpace(cfg.User) != "" {
		auth := smtp.PlainAuth("", cfg.User, cfg.Password, host)
		if err := client.Auth(auth); err != nil {
			return errors.New("smtp authentication failed")
		}
	}
	if err := client.Mail(from); err != nil {
		return errors.New("smtp sender rejected")
	}
	for _, rcpt := range recipients {
		rcpt = strings.TrimSpace(rcpt)
		if rcpt == "" {
			continue
		}
		if err := client.Rcpt(rcpt); err != nil {
			return errors.New("smtp recipient rejected")
		}
	}
	wc, err := client.Data()
	if err != nil {
		return errors.New("smtp data command failed")
	}
	if _, err := wc.Write(msgBytes); err != nil {
		_ = wc.Close()
		return errors.New("smtp write body failed")
	}
	if err := wc.Close(); err != nil {
		return errors.New("smtp commit failed")
	}
	_ = client.Quit()
	return nil
}

func buildMultipartEmail(from string, recipients []string, subject, markdownBody string) []byte {
	boundary := "hi-stock-alt-boundary-9f3a7c"
	encodedSubject := mime.QEncoding.Encode("UTF-8", subject)
	htmlBody := renderSimpleEmailHTML(markdownBody)

	var buf bytes.Buffer
	fmt.Fprintf(&buf, "From: %s\r\n", from)
	fmt.Fprintf(&buf, "To: %s\r\n", strings.Join(recipients, ", "))
	fmt.Fprintf(&buf, "Subject: %s\r\n", encodedSubject)
	fmt.Fprintf(&buf, "MIME-Version: 1.0\r\n")
	fmt.Fprintf(&buf, "Content-Type: multipart/alternative; boundary=%q\r\n\r\n", boundary)

	fmt.Fprintf(&buf, "--%s\r\n", boundary)
	fmt.Fprintf(&buf, "Content-Type: text/plain; charset=UTF-8\r\nContent-Transfer-Encoding: base64\r\n\r\n")
	buf.WriteString(wrapBase64(markdownBody))
	fmt.Fprintf(&buf, "\r\n--%s\r\n", boundary)
	fmt.Fprintf(&buf, "Content-Type: text/html; charset=UTF-8\r\nContent-Transfer-Encoding: base64\r\n\r\n")
	buf.WriteString(wrapBase64(htmlBody))
	fmt.Fprintf(&buf, "\r\n--%s--\r\n", boundary)
	return buf.Bytes()
}

func wrapBase64(s string) string {
	enc := base64.StdEncoding.EncodeToString([]byte(s))
	var out strings.Builder
	for i := 0; i < len(enc); i += 76 {
		end := i + 76
		if end > len(enc) {
			end = len(enc)
		}
		out.WriteString(enc[i:end])
		out.WriteString("\r\n")
	}
	return out.String()
}

func renderSimpleEmailHTML(body string) string {
	lines := strings.Split(strings.ReplaceAll(body, "\r\n", "\n"), "\n")
	var content strings.Builder
	for _, raw := range lines {
		line := strings.TrimSpace(raw)
		if line == "" {
			continue
		}
		switch {
		case strings.HasPrefix(line, "### "):
			fmt.Fprintf(&content, `<h3 style="margin:16px 0 8px;font-size:15px;color:#3d362e;">%s</h3>`, html.EscapeString(strings.TrimPrefix(line, "### ")))
		case strings.HasPrefix(line, "## "):
			fmt.Fprintf(&content, `<h2 style="margin:18px 0 10px;font-size:17px;color:#3d362e;border-bottom:1px solid #e7ddcd;padding-bottom:6px;">%s</h2>`, html.EscapeString(strings.TrimPrefix(line, "## ")))
		case strings.HasPrefix(line, "# "):
			fmt.Fprintf(&content, `<h1 style="margin:20px 0 12px;font-size:20px;color:#3d362e;">%s</h1>`, html.EscapeString(strings.TrimPrefix(line, "# ")))
		case strings.HasPrefix(line, "- ") || strings.HasPrefix(line, "* "):
			fmt.Fprintf(&content, `<p style="margin:4px 0 4px 12px;">• %s</p>`, html.EscapeString(line[2:]))
		default:
			fmt.Fprintf(&content, `<p style="margin:8px 0;">%s</p>`, html.EscapeString(line))
		}
	}
	return fmt.Sprintf(`<!DOCTYPE html><html lang="zh-CN"><head><meta charset="utf-8"><title>hi-stock 工作台</title></head><body style="margin:0;padding:0;background:#faf6ef;"><div style="max-width:720px;margin:0 auto;padding:24px 16px;"><div style="background:#ffffff;border:1px solid #e7ddcd;border-radius:10px;padding:24px 28px;font:14px/1.75 -apple-system,BlinkMacSystemFont,'PingFang SC',sans-serif;color:#3d362e;">%s</div></div></body></html>`, content.String())
}
