package executor

import "time"

// manualTarget contains server-resolved scope, never supplied directly by the browser.
type manualTarget struct {
	AsOf        time.Time      `json:"as_of,omitzero"`
	ID          string         `json:"id"`
	Label       string         `json:"label"`
	Code        string         `json:"code,omitempty"`
	AgentID     int64          `json:"agent_id"`
	VersionID   int64          `json:"version_id"`
	ModelID     int64          `json:"model_id"`
	Tools       []string       `json:"tools"`
	Prompt      string         `json:"prompt"`
	Instruction string         `json:"instruction"`
	Facts       any            `json:"facts,omitempty"`
	Finance     map[string]any `json:"finance,omitempty"`
	Gaps        []string       `json:"gaps,omitempty"`
}

type manualRequest struct {
	Kind     string    `json:"kind"`
	Subject  string    `json:"subject"`
	Day      string    `json:"day"`
	Phase    string    `json:"phase"`
	Question string    `json:"question,omitempty"`
	Force    bool      `json:"force_refresh"`
	AgentIDs []string  `json:"agent_ids,omitempty"`
	Cutoff   time.Time `json:"cutoff"`
}

type manualStock struct {
	Code  string    `json:"code"`
	Price float64   `json:"price"`
	AsOf  time.Time `json:"as_of"`
	Facts any       `json:"facts"`
	Gaps  []string  `json:"gaps,omitempty"`
}
