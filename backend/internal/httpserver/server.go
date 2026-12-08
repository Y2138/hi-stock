package httpserver

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

const MaxBodyBytes = 1024 * 1024 // 1 MiB

// APIError matches the frontend { error: { code, message, ...extra } } contract.
type APIError struct {
	HTTPStatus int
	Code       string
	Message    string
	Extra      map[string]any
}

func (e *APIError) Error() string {
	return fmt.Sprintf("%s (%d): %s", e.Code, e.HTTPStatus, e.Message)
}

func BadRequest(msg string, extra ...map[string]any) *APIError {
	return newAPIError(http.StatusBadRequest, "BAD_REQUEST", msg, extra...)
}

func NotFound(msg string) *APIError {
	return newAPIError(http.StatusNotFound, "NOT_FOUND", msg)
}

func Conflict(msg string, extra ...map[string]any) *APIError {
	return newAPIError(http.StatusConflict, "CONFLICT", msg, extra...)
}

func Forbidden(msg string) *APIError {
	return newAPIError(http.StatusForbidden, "FORBIDDEN", msg)
}

func DBUnavailable(msg string) *APIError {
	return newAPIError(http.StatusServiceUnavailable, "DB_UNAVAILABLE", msg)
}

func UpstreamUnavailable(code, msg string, extra ...map[string]any) *APIError {
	return newAPIError(http.StatusBadGateway, code, msg, extra...)
}

func ServiceUnavailable(code, msg string, extra ...map[string]any) *APIError {
	return newAPIError(http.StatusServiceUnavailable, code, msg, extra...)
}

func newAPIError(status int, code, msg string, extra ...map[string]any) *APIError {
	var ex map[string]any
	if len(extra) > 0 {
		ex = extra[0]
	}
	return &APIError{HTTPStatus: status, Code: code, Message: msg, Extra: ex}
}

// WriteJSON writes any JSON payload directly (no outer wrapper, matching Node router).
func WriteJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(payload)
}

// WriteError normalizes any Go error into { error: { code, message, ... } }.
func WriteError(w http.ResponseWriter, err error) {
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		log.Printf("[httpserver] internal error: %v", err)
		apiErr = &APIError{
			HTTPStatus: http.StatusInternalServerError,
			Code:       "INTERNAL",
			Message:    "服务内部错误",
		}
	}
	errObj := make(map[string]any, len(apiErr.Extra)+2)
	for k, v := range apiErr.Extra {
		errObj[k] = v
	}
	errObj["code"] = apiErr.Code
	errObj["message"] = apiErr.Message
	WriteJSON(w, apiErr.HTTPStatus, map[string]any{"error": errObj})
}

// ReadJSON decodes up to 1 MiB JSON request body; empty body returns nil without error.
func ReadJSON(r *http.Request, dst any) error {
	if r.Body == nil {
		return nil
	}
	limited := io.LimitReader(r.Body, MaxBodyBytes+1)
	raw, err := io.ReadAll(limited)
	if err != nil {
		return BadRequest("读取请求体失败")
	}
	if len(raw) > MaxBodyBytes {
		return BadRequest("请求体过大")
	}
	if len(strings.TrimSpace(string(raw))) == 0 {
		return nil
	}
	if err := json.Unmarshal(raw, dst); err != nil {
		return BadRequest("请求体不是合法 JSON")
	}
	return nil
}

// JSONHandler simplifies API endpoints that return a payload and optional error.
type JSONHandler func(w http.ResponseWriter, r *http.Request) (any, error)

// Wrap turns a JSONHandler into an http.HandlerFunc with 200 OK default.
func Wrap(h JSONHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		data, err := h(w, r)
		if err != nil {
			WriteError(w, err)
			return
		}
		if data == nil {
			return
		}
		WriteJSON(w, http.StatusOK, data)
	}
}

// WrapStatus turns a handler returning (status, data, error) into an http.HandlerFunc.
func WrapStatus(h func(w http.ResponseWriter, r *http.Request) (int, any, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		status, data, err := h(w, r)
		if err != nil {
			WriteError(w, err)
			return
		}
		if status == 0 {
			status = http.StatusOK
		}
		if data == nil {
			return
		}
		WriteJSON(w, status, data)
	}
}

var staticContentTypes = map[string]string{
	".html":  "text/html; charset=utf-8",
	".js":    "text/javascript; charset=utf-8",
	".mjs":   "text/javascript; charset=utf-8",
	".css":   "text/css; charset=utf-8",
	".json":  "application/json; charset=utf-8",
	".svg":   "image/svg+xml",
	".png":   "image/png",
	".ico":   "image/x-icon",
	".webp":  "image/webp",
	".woff":  "font/woff",
	".woff2": "font/woff2",
	".map":   "application/json; charset=utf-8",
}

var hashedAssetRe = regexp.MustCompile(`/assets/.+-[A-Za-z0-9_-]{8,}\.[a-z0-9]+$`)

// StaticCacheHeader mirrors staticCacheHeaders in server/http/router.ts.
func StaticCacheHeader(filePath string) string {
	slashPath := filepath.ToSlash(filePath)
	if hashedAssetRe.MatchString(slashPath) {
		return "public, max-age=31536000, immutable"
	}
	return "no-cache"
}

// NewSPAHandler serves built Vue 3 assets under appDir and falls back to index.html for SPA routes.
// Unknown /api/* paths return a JSON 404 error.
func NewSPAHandler(appDir string) http.Handler {
	absRoot, _ := filepath.Abs(appDir)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/") {
			WriteError(w, NotFound("接口不存在"))
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			WriteError(w, NotFound("资源不存在"))
			return
		}

		indexPath := filepath.Join(absRoot, "index.html")
		if fi, err := os.Stat(indexPath); err != nil || fi.IsDir() {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, buildGuideHTML)
			return
		}

		reqPath := r.URL.Path
		if reqPath != "/" {
			cleanRel := strings.TrimPrefix(filepath.Clean("/"+reqPath), "/")
			target := filepath.Join(absRoot, cleanRel)
			if strings.HasPrefix(target, absRoot+string(os.PathSeparator)) {
				if ct, ok := staticContentTypes[strings.ToLower(filepath.Ext(target))]; ok {
					if data, err := os.ReadFile(target); err == nil {
						w.Header().Set("Content-Type", ct)
						w.Header().Set("Cache-Control", StaticCacheHeader(target))
						w.WriteHeader(http.StatusOK)
						_, _ = w.Write(data)
						return
					}
				}
			}
			if filepath.Ext(reqPath) != "" {
				WriteError(w, NotFound("资源不存在"))
				return
			}
		}

		data, err := os.ReadFile(indexPath)
		if err != nil {
			WriteError(w, NotFound("资源不存在"))
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(data)
	})
}

const buildGuideHTML = `<!DOCTYPE html>
<html lang="zh-CN">
<head>
  <meta charset="utf-8" />
  <meta name="viewport" content="width=device-width, initial-scale=1" />
  <title>资产配置与投资研究工作台 · 前端未构建</title>
</head>
<body>
  <h1>前端产物尚未构建</h1>
  <p>请在仓库根目录运行 <code>npm run web:build:prod</code>，API 在 <code>/api/*</code> 下正常工作。</p>
</body>
</html>`
