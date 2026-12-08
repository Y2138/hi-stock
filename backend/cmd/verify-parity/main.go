package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"strings"
	"time"
)

type endpointCase struct {
	Name string
	Path string
}

func main() {
	oldBase := flag.String("old", "http://127.0.0.1:8899", "legacy Node+PG base URL")
	newBase := flag.String("new", "http://127.0.0.1:8898", "new Go+DuckDB+SQLite base URL")
	flag.Parse()

	cases := []endpointCase{
		{"health", "/api/health"},
		{"instruments", "/api/instruments?q=600519&limit=5"},
		{"instruments_search", "/api/instruments/search?q=%E8%8C%85%E5%8F%B0&limit=5"},
		{"market_bars_600519", "/api/market/bars?code=600519.SH&freq=day&limit=60"},
		{"market_calendar", "/api/market/calendar?from=2026-11-01&to=2026-12-08"},
		{"market_research", "/api/market/research?code=600519.SH&dataset=daily_bar"},
		{"market_structure", "/api/market/structure?dataset=limit_up_pool&limit=10"},
		{"market_coverage", "/api/market/coverage"},
		{"market_fetch_runs", "/api/market/fetch-runs?limit=10"},
		{"boards", "/api/boards?limit=10"},
		{"concepts", "/api/concepts?limit=10"},
		{"futures", "/api/futures"},
		{"macro_factors", "/api/macro/factors"},
		{"market_news_dates", "/api/market-news/dates"},
		{"market_news", "/api/market-news?limit=10"},
		{"system_settings", "/api/system/settings"},
		{"llm_providers", "/api/llm/providers"},
		{"messages_feishu", "/api/settings/messages/feishu"},
		{"messages_email", "/api/settings/messages/email"},
		{"workbench_instance", "/api/workbench/instance"},
		{"workbench_readiness", "/api/workbench/readiness"},
		{"workbench_home_briefing", "/api/workbench/home/briefing"},
		{"workbench_home_indices", "/api/workbench/home/indices"},
		{"workbench_index_board", "/api/workbench/index-board"},
		{"workbench_coverage", "/api/workbench/coverage"},
		{"workbench_expectations", "/api/workbench/expectations"},
		{"workbench_watch", "/api/workbench/watch"},
		{"workbench_pool", "/api/workbench/pool"},
		{"workbench_sectors", "/api/workbench/sectors"},
		{"workbench_sector_radar", "/api/workbench/sector-radar"},
		{"workbench_research", "/api/workbench/research"},
		{"workbench_attention", "/api/workbench/attention"},
		{"agents", "/api/agents"},
		{"agents_main", "/api/agents/main"},
		{"agents_tools", "/api/agents/tools"},
		{"memory", "/api/memory"},
		{"memory_policy", "/api/memory/policy"},
		{"jobs", "/api/jobs"},
		{"job_runs", "/api/job-runs?limit=10"},
		{"volume_snapshots", "/api/volume/snapshots"},
	}

	client := &http.Client{Timeout: 30 * time.Second}
	fmt.Printf("%-26s | %-11s | %-11s | %-8s | %s\n", "ENDPOINT", "OLD(Node)", "NEW(Go)", "SPEEDUP", "PARITY")
	fmt.Println(strings.Repeat("-", 96))

	var totalOld, totalNew time.Duration
	failures := 0

	for _, tc := range cases {
		oldCode, oldBody, oldDur, oldErr := fetch(client, *oldBase+tc.Path)
		newCode, newBody, newDur, newErr := fetch(client, *newBase+tc.Path)
		totalOld += oldDur
		totalNew += newDur

		speedup := float64(oldDur) / maxFloat(1, float64(newDur))
		parity := "OK"
		if oldErr != nil || newErr != nil {
			parity = fmt.Sprintf("ERR old=%v new=%v", oldErr, newErr)
			failures++
		} else if newCode >= 500 || (oldCode == 200 && newCode != 200) {
			parity = fmt.Sprintf("STATUS old=%d new=%d", oldCode, newCode)
			failures++
		} else if oldCode == 200 && newCode == 200 {
			missing := diffTopKeys(oldBody, newBody)
			if len(missing) > 0 {
				parity = fmt.Sprintf("MISSING_KEYS: %s", strings.Join(missing, ","))
			}
		} else {
			parity = fmt.Sprintf("status old=%d new=%d", oldCode, newCode)
		}

		fmt.Printf("%-26s | %8.1f ms | %8.1f ms | %6.1fx  | %s\n",
			tc.Name,
			float64(oldDur.Microseconds())/1000.0,
			float64(newDur.Microseconds())/1000.0,
			speedup,
			parity,
		)
	}

	fmt.Println(strings.Repeat("-", 96))
	fmt.Printf("TOTAL (%d endpoints): OLD=%.1f ms | NEW=%.1f ms | AGGREGATE SPEEDUP=%.1fx | FAILURES=%d\n",
		len(cases),
		float64(totalOld.Microseconds())/1000.0,
		float64(totalNew.Microseconds())/1000.0,
		float64(totalOld)/maxFloat(1, float64(totalNew)),
		failures,
	)
	if failures > 0 {
		os.Exit(1)
	}
}

func fetch(client *http.Client, url string) (int, []byte, time.Duration, error) {
	t0 := time.Now()
	resp, err := client.Get(url)
	if err != nil {
		return 0, nil, time.Since(t0), err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	return resp.StatusCode, body, time.Since(t0), err
}

func diffTopKeys(oldRaw, newRaw []byte) []string {
	var oldMap, newMap map[string]any
	if err := json.Unmarshal(oldRaw, &oldMap); err != nil {
		return nil
	}
	if err := json.Unmarshal(newRaw, &newMap); err != nil {
		return []string{"<not-object>"}
	}
	var missing []string
	for k := range oldMap {
		if _, ok := newMap[k]; !ok {
			missing = append(missing, k)
		}
	}
	sort.Strings(missing)
	return missing
}

func maxFloat(a, b float64) float64 {
	if a > b {
		return a
	}
	return b
}
