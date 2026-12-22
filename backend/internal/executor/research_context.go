package executor

import (
	"errors"
	"time"
)

// researchContext describes the original evidence, not the time of a retry.
type researchContext struct {
	Version   string    `json:"version"`
	Phase     string    `json:"phase"`
	TradeDate string    `json:"trade_date"`
	ForDate   string    `json:"for_date"`
	AsOf      time.Time `json:"as_of"`
	Cutoff    time.Time `json:"cutoff"`
	FrozenAt  time.Time `json:"frozen_at"`
}

func (c researchContext) validate() error {
	day, err := time.ParseInLocation(time.DateOnly, c.TradeDate, marketTZ)
	target, targetErr := time.ParseInLocation(time.DateOnly, c.ForDate, marketTZ)
	if err != nil || targetErr != nil || c.Version != "research.v1" || c.AsOf.IsZero() || c.AsOf.After(c.Cutoff) || c.Cutoff.After(c.FrozenAt) || target.Before(day) {
		return errors.New("研究证据版本、日期或截止时间无效")
	}
	closeAt := day.Add(15 * time.Hour)
	switch c.Phase {
	case "preopen":
		if target.After(day) && c.AsOf.Equal(closeAt) && !c.Cutoff.After(target.Add(9*time.Hour+30*time.Minute)) {
			return nil
		}
	case "postclose":
		if c.AsOf.Equal(closeAt) && c.Cutoff.Before(day.AddDate(0, 0, 1)) {
			return nil
		}
	case "intraday":
		if target.Equal(day) && quoteFresh(c.AsOf, c.Cutoff, c.TradeDate) {
			return nil
		}
	}
	return errors.New("行情不属于指定研究时段")
}

type breadthSample struct {
	BarTime        time.Time `json:"bar_time"`
	Adjustment     string    `json:"adjustment,omitempty"`
	PreviousSource string    `json:"previous_source,omitempty"`
	Exchange       string    `json:"exchange,omitempty"`
	ID             int64     `json:"id"`
	Close          float64   `json:"close"`
	Previous       float64   `json:"previous"`
	AvailableAt    time.Time `json:"available_at"`
}

type breadthEvidence struct {
	Expected *int            `json:"expected,omitempty"`
	Samples  []breadthSample `json:"samples"`
}
