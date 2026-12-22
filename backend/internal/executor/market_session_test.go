package executor

import (
	"slices"
	"testing"
	"time"
)

func TestMarketRanking(t *testing.T) {
	a, b := -0.05, -0.15
	f := marketFacts{TradeDate: "2026-01-05", Indices: []marketBar{{Date: "2026-01-05", Name: "上证指数", Return: &b}, {Date: "2026-01-05", Name: "中证1000", Return: &a}}}
	if validateMarketRank(f, "上证 -0.15%，中证1000 -0.05%最弱") == nil || validateMarketRank(f, "上证 -0.15%跌幅最大") != nil || f.Indices[0].Name != "上证指数" {
		t.Fatal("涨跌排序校验或冻结顺序错误")
	}
}

func TestMarketSessionChecks(t *testing.T) {
	d := time.Date(2026, 1, 5, 0, 0, 0, 0, marketTZ)
	f := marketFacts{TradeDate: d.Format(time.DateOnly), AsOf: d.Add(15 * time.Hour)}
	for _, code := range marketCore {
		f.IndexMembers = append(f.IndexMembers, marketIndexMembers{IndexCode: code})
		f.History = append(f.History, marketBar{Code: code, Date: "2025-12-31"})
		for i, clock := range dailySlots {
			at, _ := time.ParseInLocation("2006-01-02 15:04", f.TradeDate+" "+clock, marketTZ)
			hi, lo, v := 10., 5., 2.
			if i == 3 || code == "000300.SH" && i == 4 {
				hi = 12
			}
			if code == "000300.SH" && i == 4 {
				hi = 13
			}
			f.Intraday = append(f.Intraday, marketBar{Code: code, At: at, Freq: "30m", High: &hi, Low: &lo, Turnover: &v})
		}
	}
	slices.Reverse(f.Intraday)
	stage := marketStageFacts(f, "postclose", "")
	s := marketSessions(stage, "")
	if len(s) != 4 || len(stage.History) != 4 || stage.Intraday[0].At.Hour() != 10 || f.Intraday[0].At.Hour() != 15 || len(s[0].Low) != 8 || *s[0].Morning != 8 || *s[0].Afternoon != 8 || *s[0].Tail != 2 {
		t.Fatal(s)
	}
	for _, bad := range []string{"四指数均在11:00–11:30冲出日内高点", "四指数一致：首 30 分钟低点、11:00–11:30 冲出日内高点", "分时仅覆盖 11:00–15:00", "history 为 null", "创业板14:30–15:30成交放大"} {
		if validateMarketText(s, bad) == nil {
			t.Fatal(bad)
		}
	}
	if err := validateMarketText(s, "沪深300在13:00–13:30出现日内高点，尾盘14:30–15:00回落"); err != nil {
		t.Fatal(err)
	}
	if marketTurningPoints(f, s) != "" {
		t.Fatal("不合并并列极值")
	}
	for i := range s {
		s[i].Low = s[i].Low[:1]
	}
	if got := marketTurningPoints(f, s); got != "四个核心指数的日内低点在 09:30–10:00，000001.SH、399006.SZ、000688.SH的日内高点在 11:00–11:30，000300.SH的日内高点在 13:00–13:30。" {
		t.Fatal(got)
	}
	one := marketStageFacts(f, "intraday", marketCore[0])
	one.AsOf = d.Add(13*time.Hour + 15*time.Minute)
	if len(one.IndexMembers) != 1 || len(f.IndexMembers) != 4 || len(one.History) != 1 {
		t.Fatal(one)
	}
	a := marketSessions(one, marketCore[0])[0]
	if len(a.Intervals) != 4 || len(a.Missing) != 0 || a.Afternoon != nil {
		t.Fatal(a)
	}
	one.Intraday = one.Intraday[1:]
	a = marketSessions(one, marketCore[0])[0]
	if len(a.Missing) != 1 || a.Morning != nil || a.Low != nil || validateMarketText([]marketSession{a}, "早盘分时缺段") != nil {
		t.Fatal(a)
	}
}
