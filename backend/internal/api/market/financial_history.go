package market

import (
	"hi-stock/backend/internal/executor"
	"hi-stock/backend/internal/httpserver"
	"net/http"
)

func (a *API) financialHistory(_ http.ResponseWriter, r *http.Request) (int, any, error) {
	body, err := readObjectBody(r)
	if err != nil {
		return 0, nil, err
	}
	list, _ := body["codes"].([]any)
	if len(body) != 1 || len(list) < 1 || len(list) > 5 {
		return 0, nil, httpserver.BadRequest("仅接受 codes 数组，指定1至5只股票")
	}
	codes := []string{}
	ids := map[string]int64{}
	for _, item := range list {
		code, _ := item.(string)
		if !isResearchCode(code) || ids[code] != 0 {
			return 0, nil, httpserver.BadRequest("请指定不重复的完整股票代码")
		}
		var id int64
		if err := a.store.OLAP.DB.QueryRowContext(r.Context(), `SELECT id FROM market_instrument WHERE kind='stock' AND code=?`, code).Scan(&id); err != nil {
			return 0, nil, httpserver.BadRequest("未找到本地股票：" + code)
		}
		ids[code] = id
		codes = append(codes, code)
	}
	out, err := executor.SyncFinancialHistory(r.Context(), a.store, codes, ids)
	return 0, out, err
}
