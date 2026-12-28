package research

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"hi-stock/backend/internal/storage"
)

// A citation points to a numeric cell, not a whole report. The service, not
// the model, supplies the displayed number. No automatic claim about causality.
type Citation struct {
	Handle string       `json:"handle"`
	Row    *int         `json:"row"`
	Column string       `json:"column"`
	Value  *json.Number `json:"value"`
}

var marker = regexp.MustCompile(`\{\{([1-9][0-9]?)\}\}`)
var alteredNumber = regexp.MustCompile(`(?:[+−－﹣-]\s*|\}\}[.．]?)\{\{`)

func bindCells(store *storage.Store, sh *Shadow, f Finding) (string, error) {
	if len(f.Citations) == 0 || len(f.Citations) > 16 {
		return "", errors.New("SUBMISSION_REJECTED: citations 须有1–16个数值引用")
	}
	text := f.Conclusion
	if len(text) > 3000 || alteredNumber.MatchString(text) {
		return "", errors.New("SUBMISSION_REJECTED: 数字不可拼接，正负号取自结果本身")
	}
	clean := marker.ReplaceAllString(text, "")
	if strings.ContainsAny(clean, "{}") || strings.IndexFunc(clean, unicode.IsDigit) >= 0 || strings.TrimSpace(clean) == "" {
		return "", errors.New("SUBMISSION_REJECTED: conclusion 中所有数字须写成 {{1}} 等占位符，日期和代码放在 population")
	}
	used := map[int]bool{}
	for _, m := range marker.FindAllStringSubmatch(text, -1) {
		n, _ := strconv.Atoi(m[1])
		if n > len(f.Citations) {
			return "", errors.New("SUBMISSION_REJECTED: 占位符超出引用列表")
		}
		used[n] = true
	}
	seen := map[string]bool{}
	tables := map[string]Table{}
	for i, c := range f.Citations {
		n := i + 1
		e, ok := sh.Evidence[c.Handle]
		if !used[n] || !ok || e.Handle != c.Handle || e.Scope != sh.Scope || e.Analysis == nil || !slices.Contains(f.Handles, c.Handle) || c.Row == nil || *c.Row < 0 || *c.Row >= e.Rows || c.Value == nil {
			return "", fmt.Errorf("SUBMISSION_REJECTED: 引用 %d 须在正文使用、列入 handles 且行号从0开始", n)
		}
		key := fmt.Sprintf("%s:%d:%s", c.Handle, *c.Row, c.Column)
		if seen[key] {
			return "", fmt.Errorf("SUBMISSION_REJECTED: 引用 %d 位置重复，请复用同一占位符", n)
		}
		seen[key] = true
		t, ok := tables[c.Handle]
		if !ok {
			var err error
			t, err = load(store, e)
			if err != nil {
				return "", err
			}
			tables[c.Handle] = t
		}
		col := slices.Index(t.Columns, c.Column)
		if col < 0 || col >= len(t.Rows[*c.Row]) {
			return "", fmt.Errorf("SUBMISSION_REJECTED: 引用 %d 列不存在", n)
		}
		actual, ok := t.Rows[*c.Row][col].(json.Number)
		if !ok || len(c.Value.String()) > 64 {
			return "", fmt.Errorf("SUBMISSION_REJECTED: 引用 %d 必须为非空数值", n)
		}
		// Bound exponents before exact decimal comparison; do not accept float
		// rounding of large counts or accidental unit conversions.
		if _, err := c.Value.Float64(); err != nil {
			return "", errors.New("SUBMISSION_REJECTED: 数值超出范围")
		}
		a, ok1 := new(big.Rat).SetString(actual.String())
		b, ok2 := new(big.Rat).SetString(c.Value.String())
		if !ok1 || !ok2 || a.Cmp(b) != 0 {
			return "", fmt.Errorf("SUBMISSION_REJECTED: 引用 %d 与结果不符，按原行列读取；需换算或舍入请先在 SQL 中计算", n)
		}
		text = strings.ReplaceAll(text, fmt.Sprintf("{{%d}}", n), actual.String())
	}
	return text, nil
}

// Verify the full dependency graph once per audit, including intermediate
// results. No re-querying the present-day market and no model invocation.
func VerifyCitations(ctx context.Context, store *storage.Store, sh Shadow) (int, error) {
	if sh.Finding == nil || sh.Template == "" {
		return 0, errors.New("NO_CITATIONS")
	}
	f := *sh.Finding
	f.Conclusion = sh.Template
	rendered, err := bindCells(store, &sh, f)
	if err != nil || rendered != sh.Finding.Conclusion {
		return 0, errors.New("CITATION_MISMATCH")
	}
	verified := map[string]bool{}
	visiting := map[string]bool{}
	var walk func(string) error
	walk = func(h string) error {
		if verified[h] {
			return nil
		}
		e, ok := sh.Evidence[h]
		if !ok || visiting[h] || e.Scope != sh.Scope || e.Handle != h || len(visiting) >= 12 {
			return errors.New("EVIDENCE_MISMATCH")
		}
		if e.Analysis == nil {
			return nil
		}
		visiting[h] = true
		for _, parent := range e.Analysis.Inputs {
			if err := walk(parent); err != nil {
				return err
			}
		}
		delete(visiting, h)
		if err := Replay(ctx, store, sh.Scope, sh.Evidence, h); err != nil {
			return err
		}
		verified[h] = true
		return nil
	}
	for _, c := range f.Citations {
		if err := walk(c.Handle); err != nil {
			return 0, err
		}
	}
	return len(verified), nil
}
