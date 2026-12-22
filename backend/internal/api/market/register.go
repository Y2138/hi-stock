package market

import (
	"net/http"
	"time"

	"hi-stock/backend/internal/httpserver"
	"hi-stock/backend/internal/storage"
)

// API owns the read paths and settings endpoints of the market workbench.
type API struct {
	store     *storage.Store
	startedAt time.Time
}

// Register mounts every market, board, futures, news, system-settings, LLM and
// message-settings route on mux. All payloads are written directly, matching
// httpserver.WriteJSON and the Go API contract.
func Register(mux *http.ServeMux, store *storage.Store) {
	api := &API{store: store, startedAt: time.Now()}

	mux.HandleFunc("GET /api/health", api.handle(api.health))
	mux.HandleFunc("GET /api/instruments", api.get(api.instruments))
	mux.HandleFunc("GET /api/instruments/search", api.get(api.instrumentSearch))

	mux.HandleFunc("GET /api/concepts", api.get(api.concepts))
	mux.HandleFunc("GET /api/concepts/{code}", api.get(api.conceptDetail))
	mux.HandleFunc("GET /api/concepts/{code}/members", api.get(api.conceptMembers))

	mux.HandleFunc("GET /api/boards", api.get(api.boards))
	mux.HandleFunc("GET /api/boards/{code}/constituents", api.get(api.boardConstituents))

	mux.HandleFunc("GET /api/futures", api.get(api.futuresList))
	mux.HandleFunc("GET /api/futures/{code}", api.get(api.futuresDetail))

	mux.HandleFunc("GET /api/market/bars", api.get(api.marketBars))
	mux.HandleFunc("GET /api/market/calendar", api.get(api.marketCalendar))
	mux.HandleFunc("GET /api/market/research", api.get(api.marketResearch))
	mux.HandleFunc("POST /api/market/research/material",api.handle(api.prepareMaterial))
	mux.HandleFunc("GET /api/market/research/material",api.get(api.readMaterial))
	mux.HandleFunc("GET /api/market/initialization",api.get(api.initialization))
	mux.HandleFunc("POST /api/market/research/financial-history", api.handle(api.financialHistory))
	mux.HandleFunc("GET /api/market/disclosures", api.get(api.disclosures))
	mux.HandleFunc("POST /api/market/disclosures/text",api.handle(api.fetchDisclosureText))
	mux.HandleFunc("GET /api/market/disclosures/text",api.get(api.disclosureText))
	mux.HandleFunc("POST /api/market/disclosures/sync", api.handle(api.syncDisclosures))
	mux.HandleFunc("GET /api/market/disclosures/provider", api.get(api.providerNotices))
	mux.HandleFunc("POST /api/market/disclosures/financial-batch", api.handle(api.financialBatch))
	mux.HandleFunc("GET /api/market/structure", api.get(api.marketStructure))
	mux.HandleFunc("GET /api/market/coverage", api.get(api.marketCoverage))
	mux.HandleFunc("GET /api/market/fetch-runs", api.get(api.marketFetchRuns))

	mux.HandleFunc("GET /api/macro/factors", api.get(api.macroFactors))
	mux.HandleFunc("GET /api/market-news/dates", api.get(api.marketNewsDates))
	mux.HandleFunc("GET /api/market-news", api.get(api.marketNews))

	mux.HandleFunc("GET /api/system/settings", api.get(api.systemSettings))
	mux.HandleFunc("PATCH /api/system/settings", api.handle(api.updateSystemSettings))

	mux.HandleFunc("GET /api/llm/model-capabilities", api.get(api.llmModelCapabilities))
	mux.HandleFunc("GET /api/llm/providers", api.get(api.llmProviders))
	mux.HandleFunc("POST /api/llm/providers", api.handle(api.createLLMProvider))
	mux.HandleFunc("PATCH /api/llm/providers/{id}", api.handle(api.updateLLMProvider))
	mux.HandleFunc("DELETE /api/llm/providers/{id}", api.handle(api.deleteLLMProvider))
	mux.HandleFunc("POST /api/llm/providers/{id}/models", api.handle(api.createLLMModel))
	mux.HandleFunc("PATCH /api/llm/models/{id}", api.handle(api.updateLLMModel))
	mux.HandleFunc("DELETE /api/llm/models/{id}", api.handle(api.deleteLLMModel))
	mux.HandleFunc("POST /api/llm/models/{id}/activate", api.handle(api.activateLLMModel))
	mux.HandleFunc("POST /api/llm/models/{id}/probe", api.handle(api.probeLLMModel))

	mux.HandleFunc("GET /api/settings/messages/feishu", api.get(api.getFeishuSettings))
	mux.HandleFunc("PATCH /api/settings/messages/feishu", api.handle(api.updateFeishuSettings))
	mux.HandleFunc("GET /api/settings/messages/email", api.get(api.getEmailSettings))
	mux.HandleFunc("PATCH /api/settings/messages/email", api.handle(api.updateEmailSettings))
	mux.HandleFunc("PATCH /api/settings/messages/subscriptions", api.handle(api.updateSubscriptions))
	mux.HandleFunc("GET /api/settings/messages/history", api.get(api.messageHistory))
	mux.HandleFunc("GET /api/settings/messages/email/deliveries", api.get(api.emailDeliveries))
	mux.HandleFunc("POST /api/settings/messages/email/test", api.handle(api.queueTestEmail))
	mux.HandleFunc("POST /api/settings/messages/email/deliveries/{id}/retry", api.handle(api.retryEmailDelivery))
}

type handlerFunc func(w http.ResponseWriter, r *http.Request) (int, any, error)

func (a *API) handle(fn handlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		status, payload, err := fn(w, r)
		if err != nil {
			httpserver.WriteError(w, err)
			return
		}
		if status == 0 {
			status = http.StatusOK
		}
		httpserver.WriteJSON(w, status, payload)
	}
}

func (a *API) get(fn func(r *http.Request) (any, error)) http.HandlerFunc {
	return a.handle(func(_ http.ResponseWriter, r *http.Request) (int, any, error) {
		payload, err := fn(r)
		return http.StatusOK, payload, err
	})
}
