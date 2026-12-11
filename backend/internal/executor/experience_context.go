package executor

import (
	"context"
	"strings"
	"time"

	"hi-stock/backend/internal/llm"
	"hi-stock/backend/internal/storage"
)

// experienceBlock renders the active experiences of a domain as the direct-
// injection context shared by the sector, pool and watch Agents.
//
// A zero anchor injects the freshest rules. A non-zero anchor keeps a replayed
// run from recalling experiences distilled after the evidence it judges. An
// unavailable store is not fatal: the Agent still has `search_experiences` and
// the frozen evidence, so the analysis proceeds without the hint block.
func experienceBlock(ctx context.Context, store *storage.Store, domain string, anchor time.Time) string {
	if store == nil || store.OLTP == nil || store.OLTP.Reader == nil {
		return ""
	}
	items, err := llm.ReadActiveExperiences(ctx, store, domain, anchor, llm.DefaultExperienceLimit)
	if err != nil || len(items) == 0 {
		return ""
	}
	return strings.TrimSpace(llm.FormatExperiencesContext(items))
}
