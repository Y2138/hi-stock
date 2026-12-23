package scheduler

import (
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestDigestBudget(t *testing.T) {
	text := strings.Repeat("行情。", 500)
	if !strings.Contains(FeishuDigestText("提醒", "2026-12-22", text), text) {
		t.Fatal("dropped longer message")
	}
	got := boundedFeishuText("重点\n" + strings.Repeat("提醒😀\n\"&", 6000))
	raw, _ := json.Marshal(got)
	if !utf8.ValidString(got) || len(raw) > 18*1024 || !strings.HasPrefix(got, "重点") || !strings.Contains(got, "其余内容") {
		t.Fatal(len(raw))
	}
}
