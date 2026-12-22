package workbench

import (
	"errors"
	"net/http"
	"time"

	"hi-stock/backend/internal/httpserver"
	"hi-stock/backend/internal/scheduler"
)

func (w *Workbench) sectorFormalRerun(_ http.ResponseWriter, r *http.Request) (int, any, error) {
	var body struct {
		Source  string `json:"source_run_id"`
		Confirm bool   `json:"confirm"`
	}
	post := r.Method == http.MethodPost
	if post {
		if err := w.requireWrite(); err != nil {
			return 0, nil, err
		}
		if err := httpserver.ReadJSON(r, &body); err != nil {
			return 0, nil, err
		}
		if _, err := parseID(body.Source); err != nil || !body.Confirm {
			return 0, nil, httpserver.BadRequest("请提供原定时运行编号，并确认正式补跑及自动入池")
		}
	}
	now := w.now().In(beijingLocation())
	id, scheduled, err := scheduler.SectorRerunSource(r.Context(), w.store.OLTP.Reader, now)
	unavailable := &httpserver.APIError{HTTPStatus: http.StatusConflict, Code: "SECTOR_RERUN_UNAVAILABLE", Message: scheduler.ErrSectorRerunUnavailable.Error()}
	if err != nil && !errors.Is(err, scheduler.ErrSectorRerunUnavailable) {
		return 0, nil, err
	}
	if !post {
		if err != nil {
			return http.StatusOK, map[string]string{"source_run_id": "", "reason": err.Error()}, nil
		}
		return http.StatusOK, map[string]string{"source_run_id": strconvFormat(id), "reason": ""}, nil
	}
	if err != nil || body.Source != strconvFormat(id) {
		return 0, nil, unavailable
	}
	result, called, err := w.callTrigger(r.Context(), "sectors.formal_rerun", map[string]any{
		"target_date": now.Format(time.DateOnly), "scheduled_for": scheduled, "source_run_id": body.Source,
	})
	if errors.Is(err, scheduler.ErrSectorRerunUnavailable) {
		return 0, nil, unavailable
	}
	if err != nil {
		return 0, nil, err
	}
	if !called || result == nil {
		return 0, nil, &httpserver.APIError{HTTPStatus: http.StatusConflict, Code: "EXECUTOR_NOT_CONFIGURED", Message: "未连接板块分析执行器"}
	}
	return http.StatusAccepted, result, nil
}
