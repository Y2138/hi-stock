package market

import (
	"errors"
	"hi-stock/backend/internal/executor"
	"hi-stock/backend/internal/httpserver"
	"hi-stock/backend/internal/llm"
	"net/http"
	"time"
)

func (a *API) readMaterial(r *http.Request) (any, error) {
	q := r.URL.Query()
	cutoff := time.Now()
	if raw := q.Get("cutoff"); raw != "" {
		t, e := time.Parse(time.RFC3339Nano, raw)
		if e != nil || t.After(cutoff) {
			return nil, httpserver.BadRequest("截止时间无效")
		}
		cutoff = t
	}
	out, err := executor.ReadResearchNews(r.Context(), a.store, q.Get("code"), q.Get("keyword"), cutoff, cutoff)
	if errors.Is(err, llm.NoQualifiedData) {
		return nil, httpserver.NotFound("NO_QUALIFIED_DATA")
	}
	if errors.Is(err, llm.InvalidQuery) {
		return nil, httpserver.BadRequest("股票或关键词无效")
	}
	if err != nil {
		return nil, err
	}
	return out.(llm.EvidenceResult).Payload, nil
}

// Local acquisition entry, intentionally not an Agent tool.
func (a *API) prepareMaterial(_ http.ResponseWriter, r *http.Request) (int, any, error) {
	body, err := readObjectBody(r)
	if err != nil {
		return 0, nil, err
	}
	code, _ := body["code"].(string)
	topic, ok := body["topic"].(string)
	if !isResearchCode(code) || len(body) != 1 && !(len(body) == 2 && ok && topic != "") {
		return 0, nil, httpserver.BadRequest("指定股票代码 code，可选预设 topic")
	}
	out, err := executor.PrepareResearchMaterial(r.Context(), a.store, code, topic, []string{"financial", "web_search", "web_fetch"})
	if errors.Is(err, llm.InvalidQuery) || errors.Is(err, llm.OutsideScope) {
		return 0, nil, httpserver.BadRequest("股票或研究主题无效")
	}
	return 0, out, err
}
