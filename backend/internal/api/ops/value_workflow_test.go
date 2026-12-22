package ops

import (
	"net/http"
	"testing"
)

func TestNewPresetWorkflowIsPortableAndPreservesEdits(t *testing.T) {
	a := newTestAPI(t, Hooks{})
	seed := func() {
		status, raw := requestJSON(t, a.mux, http.MethodPost, "/api/agents/presets/subagents", map[string]any{})
		requireStatus(t, status, 201, raw)
		if len(asSlice(t, asMap(t, raw)["failed"])) != 0 {
			t.Fatal(raw)
		}
	}
	seed()
	expected := map[string]string{"价值一-便宜与预期派": "fd20199caa58548e1dfdfde39bce5d443cfc5052754db65cf4f2c794bf267010", "价值二-企业质量派": "89d72d57d60ae2fb64e3fde9b80ac26ffc8de4624a7e7c8fe3bf090d663e20ce", "A股-价值派": "94398796e8154da53ad622b029c8ff72d5080eb832ab48e0bb5bfddb13b9c301"}
	for key, digest := range expected {
		var id string
		if err := a.store.OLTP.Reader.QueryRow(`SELECT agent_id FROM agent_preset WHERE preset_key=?`, key).Scan(&id); err != nil {
			t.Fatal(err)
		}
		path := "/api/agents/" + id + "/task-prompts/workbench_sector_analysis"
		get := func() map[string]any {
			status, raw := requestJSON(t, a.mux, http.MethodGet, path, nil)
			requireStatus(t, status, 200, raw)
			return section(t, asMap(t, raw), "effective")
		}
		current := get()
		if current["sha256"] != digest || hashText(current["content"].(string)) != digest {
			t.Fatal(key, current["sha256"])
		}
		status, raw := requestJSON(t, a.mux, http.MethodPatch, path, map[string]any{"mode": "custom", "content": "本机自定义流程", "expected_revision_id": current["version_token"]})
		requireStatus(t, status, 200, raw)
		seed()
		if get()["content"] != "本机自定义流程" {
			t.Fatal("overwritten", key)
		}
	}
	var n int
	if err := a.store.OLTP.Reader.QueryRow(`SELECT count(*) FROM agent_task_prompt WHERE task_code='workbench_sector_analysis'`).Scan(&n); err != nil || n != 3 {
		t.Fatal(n, err)
	}
}
