package market

import (
	"database/sql"
	"errors"
	"net/http"
	"strconv"
	"time"

	"hi-stock/backend/internal/executor"
	"hi-stock/backend/internal/httpserver"
	"hi-stock/backend/internal/llm"
)

func (a *API) fetchDisclosureText(_ http.ResponseWriter, r *http.Request) (int, any, error) {
	var body struct {
		ID int64 `json:"id"`
	}
	if err := httpserver.ReadJSON(r, &body); err != nil {
		return 0, nil, err
	}
	if body.ID <= 0 {
		return 0, nil, httpserver.BadRequest("需要本地公告编号 id")
	}
	out, err := executor.FetchDisclosureText(r.Context(), a.store, body.ID)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil, httpserver.NotFound("公告目录不存在")
	}
	if err != nil {
		return 0, nil, httpserver.BadRequest("公告原件获取或解析失败，未生成文本证据")
	}
	return 0, out, nil
}
func (a *API) disclosureText(r *http.Request) (any, error) {
	q := r.URL.Query()
	id, err := strconv.ParseInt(q.Get("id"), 10, 64)
	if err != nil || id <= 0 || !isResearchCode(q.Get("code")) {
		return nil, httpserver.BadRequest("需指定 code 和本地公告编号 id")
	}
	page, err := parseQueryInt(q.Get("page"), 0, 0, 600, "page")
	if err != nil {
		return nil, err
	}
	cutoff := time.Now()
	if t := q.Get("cutoff"); t != "" {
		v, e := time.Parse(time.RFC3339Nano, t)
		if e != nil || v.After(cutoff) {
			return nil, httpserver.BadRequest("无效截止时间")
		}
		cutoff = v
	}
	out, err := executor.DisclosureText(r.Context(), a.store, q.Get("code"), id, q.Get("keyword"), page, cutoff, cutoff)
	if errors.Is(err, llm.InvalidQuery) {
		return nil, httpserver.BadRequest("请指定1至48字关键词或有效页码")
	}
	if errors.Is(err, llm.NoQualifiedData) || errors.Is(err, llm.NoTextMatch) {
		return nil, httpserver.NotFound(err.Error())
	}
	if err != nil {
		return nil, err
	}
	return out.(llm.EvidenceResult).Payload, nil
}
