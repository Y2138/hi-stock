package llm

import (
	"context"
	"errors"
	"net"
	"net/http"
	"strings"
	"time"
)

// ProbeResult captures the outcome of a live completion probe against a model.
type ProbeResult struct {
	OK          bool   `json:"ok"`
	Status      string `json:"status"` // ok | no_key | auth | unsupported | rate_limited | timeout | error
	ModelKey    string `json:"model_key"`
	ProviderKey string `json:"provider_key"`
	ElapsedMs   int64  `json:"elapsed_ms"`
	CheckedAt   string `json:"checked_at"`
	HTTPStatus  int    `json:"http_status,omitempty"`
	Detail      string `json:"detail,omitempty"`
}

// ProbeConfig sends a minimal real completion request to verify that the
// configured provider, protocol, API key, and model_key actually respond.
func ProbeConfig(ctx context.Context, client *Client, cfg *ModelConfig, timeout time.Duration) ProbeResult {
	started := time.Now()
	res := ProbeResult{
		OK:        false,
		Status:    "error",
		CheckedAt: time.Now().UTC().Format(time.RFC3339Nano),
	}
	if cfg != nil {
		res.ModelKey = cfg.ModelKey
		res.ProviderKey = cfg.ProviderKey
	}
	if cfg == nil || strings.TrimSpace(cfg.APIKey) == "" {
		res.Status = "no_key"
		res.ElapsedMs = time.Since(started).Milliseconds()
		return res
	}
	if strings.TrimSpace(cfg.BaseURL) == "" || strings.TrimSpace(cfg.ModelKey) == "" {
		res.Status = "unsupported"
		res.ElapsedMs = time.Since(started).Milliseconds()
		return res
	}
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	if client == nil {
		client = NewClient(timeout)
	}
	probeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	resp, err := client.ChatWithOptions(probeCtx, cfg, []Message{
		{Role: "system", Content: "只回复 OK 两个字符。"},
		{Role: "user", Content: "ping"},
	}, nil, ChatOptions{
		MaxTokens: 64,
		NoRetry:   true,
	})
	res.ElapsedMs = time.Since(started).Milliseconds()
	if err == nil && resp != nil && strings.TrimSpace(resp.Content) != "" && resp.FinishReason != "failed" {
		res.OK = true
		res.Status = "ok"
		return res
	}

	if err == nil {
		err = errors.New("model returned no completion")
	}
	res.Status, res.HTTPStatus, res.Detail = classifyProbeError(err)
	return res
}

func classifyProbeError(err error) (status string, httpStatus int, detail string) {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return "timeout", 0, "请求超时"
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return "timeout", 0, "连接超时"
	}
	var httpErr *HTTPError
	if errors.As(err, &httpErr) {
		httpStatus = httpErr.StatusCode
		switch httpStatus {
		case http.StatusUnauthorized, http.StatusForbidden:
			return "auth", httpStatus, "认证失败"
		case http.StatusPaymentRequired:
			return "error", httpStatus, InsufficientBalanceMessage(httpErr)
		case http.StatusTooManyRequests:
			return "rate_limited", httpStatus, "模型请求受限"
		case http.StatusNotFound:
			return "unsupported", httpStatus, "未找到模型或接口"
		case http.StatusBadRequest:
			if httpErr.unsupported {
				return "unsupported", httpStatus, "模型或协议不支持该请求"
			}
		}
		return "error", httpStatus, "模型服务请求失败"
	}
	return "error", 0, "模型服务未返回有效响应"
}
