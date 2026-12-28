package ops

import (
	"context"
	"net/http"
	"time"

	"hi-stock/backend/internal/research"
)

type auditRow struct {
	Run        int64  `json:"run_id"`
	Mode       string `json:"mode"`
	Status     string `json:"run_status"`
	Check      string `json:"check"`
	Model      int64  `json:"model_id,omitempty"`
	Role       int64  `json:"agent_version,omitempty"`
	Evaluation int64  `json:"evaluation_id,omitempty"`
	Cells      int    `json:"cells"`
	Steps      int    `json:"verified_steps"`
}

// Freeze the denominator before inspecting results. No user-provided list
// of preferred winners; failed attempts and older receipts remain visible.
func (a *API) researchAudit(_ http.ResponseWriter, r *http.Request) (any, error) {
	through, err := parsePositiveID(r.URL.Query().Get("through"), "through")
	if err != nil {
		return nil, err
	}
	limit, err := parseLimit(r, 5, 10)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
	defer cancel()
	rows, err := a.store.OLTP.Reader.QueryContext(ctx, `SELECT id,scope_key,status FROM job_run WHERE id<=? AND scope_key IN ('market_shadow','trend_shadow','chip_shadow','relay_shadow') ORDER BY id DESC LIMIT ?`, through, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []auditRow{}
	for rows.Next() {
		var row auditRow
		if err := rows.Scan(&row.Run, &row.Mode, &row.Status); err != nil {
			return nil, err
		}
		items = append(items, row)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	counts := map[string]int{}
	verifiedCells := 0
	for i := range items {
		x := &items[i]
		x.Check = "not_successful"
		if x.Status == "success" {
			if ctx.Err() != nil {
				x.Check = "budget_exhausted"
			} else {
				sh, err := research.LoadShadow(ctx, a.store, x.Run)
				switch {
				case err != nil || sh.Finding == nil || sh.Scope.Mode() != x.Mode:
					x.Check = "unavailable"
				default:
					x.Model, x.Role, x.Evaluation = sh.ModelID, sh.AgentVersion, sh.EvaluationID
					x.Cells = len(sh.Finding.Citations)
					switch {
					case sh.Template == "" && x.Cells == 0:
						x.Check = "legacy_unbound"
					case sh.Template == "" || x.Cells == 0:
						x.Check = "inconsistent"
					default:
						n, err := research.VerifyCitations(ctx, a.store, sh)
						if err == nil {
							x.Check = "verified_numeric"
							x.Steps = n
							verifiedCells += x.Cells
						} else if ctx.Err() != nil {
							x.Check = "budget_exhausted"
						} else {
							x.Check = "verification_failed"
						}
					}
				}
			}
		}
		counts[x.Check]++
	}
	return map[string]any{"through": through, "attempts": len(items), "counts": counts, "verified_cells": verifiedCells, "items": items, "quality_assessed": false, "production_authorized": false}, nil
}
