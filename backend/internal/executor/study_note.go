package executor

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

// Only audited source windows can be attached. This describes the input,
// never the number of observations selected by a model's own calculation.
type studyWindow struct {
	Code       string `json:"code"`
	Basis      string `json:"basis"`
	First      string `json:"first"`
	Last       string `json:"last"`
	Rows       int    `json:"rows"`
	Requested  int    `json:"requested"`
	Continuity string `json:"continuity,omitempty"`
}

type studyNote struct {
	SampleID   string       `json:"sample_id,omitempty"`
	Hypothesis string       `json:"hypothesis"`
	Counter    string       `json:"counter"`
	Decision   string       `json:"decision"`
	Reason     string       `json:"reason"`
	Window     *studyWindow `json:"window,omitempty"`
}

type studySourceKey struct{}

type studySources map[string]map[string]studyWindow

const studyGuide = "若用历史窗口检验假设，可在本股候选或本指数结论附 study：sample_id 取本次历史表目录的标识，hypothesis 写可证伪判断，counter 写最强反例或反例检索局限，decision 选保留、修正、推翻或待核，reason 说明证据如何改变判断。输入行数不是筛选后样本数，不能当胜率；不写 SQL、句柄或内部过程。未做则省略。"

func studySpec() map[string]any {
	text := map[string]any{"type": "string", "minLength": 1, "maxLength": 180}
	return marketObject(map[string]any{"sample_id": marketJSONType("string"), "hypothesis": text, "counter": text, "decision": marketEnum("保留", "修正", "推翻", "待核"), "reason": text}, "sample_id", "hypothesis", "counter", "decision", "reason")
}

func studyWindows(tool string, raw json.RawMessage) map[string]studyWindow {
	basis := "指数未复权日线"
	switch tool {
	case "read_sector_history":
		basis = "个股前复权日线"
	case "read_market_bars":
	default:
		return nil
	}
	var src struct {
		Requested int `json:"requested_per_code"`
		Rows      []struct {
			Code string `json:"code"`
			Date string `json:"bar_date"`
			Age  *int   `json:"session_age"`
		} `json:"rows"`
	}
	if json.Unmarshal(raw, &src) != nil || src.Requested < 1 || src.Requested > 250 {
		return nil
	}
	windows := map[string]studyWindow{}
	previous := map[string]int{}
	for _, r := range src.Rows {
		if _, err := time.Parse(time.DateOnly, r.Date); err != nil || r.Code == "" {
			return nil
		}
		w := windows[r.Code]
		if w.Rows == 0 {
			w = studyWindow{Code: r.Code, Basis: basis, Requested: src.Requested, Last: r.Date, Continuity: "continuous"}
		} else if r.Date >= w.First {
			return nil
		}
		if r.Age == nil || *r.Age < 1 {
			if w.Continuity != "gap" {
				w.Continuity = "unknown"
			}
			delete(previous, r.Code)
		} else {
			if age, ok := previous[r.Code]; ok && *r.Age != age+1 {
				w.Continuity = "gap"
			}
			previous[r.Code] = *r.Age
		}
		w.Rows++
		w.First = r.Date
		if w.Rows > w.Requested {
			return nil
		}
		windows[r.Code] = w
	}
	return windows
}

func bindStudy(ctx context.Context, code string, n *studyNote) error {
	if n == nil {
		return nil
	}
	sources, _ := ctx.Value(studySourceKey{}).(studySources)
	window, ok := sources[n.SampleID][code]
	if !ok || n.Window != nil || window.Code != code {
		return errors.New("study 只接受本轮同标的历史表 sample_id，不得自行填写 window")
	}
	if !slices.Contains([]string{"保留", "修正", "推翻", "待核"}, n.Decision) {
		return errors.New("study.decision 须为保留、修正、推翻或待核")
	}
	for _, p := range []*string{&n.Hypothesis, &n.Counter, &n.Reason} {
		*p = strings.Join(strings.Fields(*p), " ")
		if *p == "" || utf8.RuneCountInString(*p) > 180 || strings.Contains(*p, "```") || strings.Contains(strings.ToLower(*p), "select ") || strings.Contains(*p, "n_") {
			return errors.New("研究记录各项须为1至180字的简明判断，不含查询语句或句柄")
		}
	}
	n.SampleID = ""
	n.Window = &window
	return nil
}
