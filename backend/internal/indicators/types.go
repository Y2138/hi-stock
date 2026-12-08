package indicators

const (
	// IndicatorCalculationVersion 与正式日线指标三版保持一致。
	IndicatorCalculationVersion = "正式日线指标三版"
	// StockCharacterCalculationVersion 与标的入池五维画像一版保持一致。
	StockCharacterCalculationVersion = "标的入池五维画像一版"
)

// BarInput 是单只标的的一根行情输入。
type BarInput struct {
	BarDate    string   `json:"bar_date"`
	BarTime    string   `json:"bar_time"`
	Open       float64  `json:"open"`
	High       float64  `json:"high"`
	Low        float64  `json:"low"`
	Close      float64  `json:"close"`
	Volume     *float64 `json:"volume"`
	Adjustment string   `json:"adjustment"`
	Kind       string   `json:"kind"`
}

// IndicatorPoint 是一根日线的正式指标值。
type IndicatorPoint struct {
	MA5      *float64 `json:"ma5"`
	MA10     *float64 `json:"ma10"`
	MA20     *float64 `json:"ma20"`
	MA60     *float64 `json:"ma60"`
	DIF      *float64 `json:"dif"`
	DEA      *float64 `json:"dea"`
	MACDHist *float64 `json:"macd_hist"`
	RSI14    *float64 `json:"rsi14"`
}

// DefenseRecoveryMetric 是跌破 MA10 后三日内的回收统计。
type DefenseRecoveryMetric struct {
	InputRowCount  int      `json:"input_row_count"`
	EventCount     int      `json:"event_count"`
	RecoveredCount int      `json:"recovered_count"`
	RecoveryRate   *float64 `json:"recovery_rate"`
}

// DefenseInput 是护盘回收统计需要的收盘价与 MA10。
type DefenseInput struct {
	Close float64  `json:"close"`
	MA10  *float64 `json:"ma10"`
}

// StockCharacterBar 是五维股性画像需要的单根日线。
type StockCharacterBar struct {
	Open   float64  `json:"open"`
	High   float64  `json:"high"`
	Low    float64  `json:"low"`
	Close  float64  `json:"close"`
	Volume *float64 `json:"volume"`
	MA10   *float64 `json:"ma10"`
	MA20   *float64 `json:"ma20"`
	MA60   *float64 `json:"ma60"`
}

// StockCharacterDimension 是单个股性维度的得分、标签与证据。
type StockCharacterDimension struct {
	Score    float64             `json:"score"`
	Label    string              `json:"label"`
	Evidence map[string]*float64 `json:"evidence"`
}

// StockCharacterDimensions 固定五个维度的接口字段顺序。
type StockCharacterDimensions struct {
	Washout       StockCharacterDimension `json:"washout"`
	Markup        StockCharacterDimension `json:"markup"`
	FalseBreakout StockCharacterDimension `json:"false_breakout"`
	Defense       StockCharacterDimension `json:"defense"`
	Volatility    StockCharacterDimension `json:"volatility"`
}

// StockCharacterKeyLevels 是画像对应的关键价位。
type StockCharacterKeyLevels struct {
	Close         *float64 `json:"close"`
	Support20D    *float64 `json:"support_20d"`
	Resistance20D *float64 `json:"resistance_20d"`
	MA20          *float64 `json:"ma20"`
	MA60          *float64 `json:"ma60"`
}

// StockCharacterProfile 是标的入池五维画像的完整接口载荷。
type StockCharacterProfile struct {
	Dimensions     StockCharacterDimensions `json:"dimensions"`
	Stage          *string                  `json:"stage"`
	StockCharacter string                   `json:"stock_character"`
	Tags           []string                 `json:"tags"`
	KeyLevels      StockCharacterKeyLevels  `json:"key_levels"`
}

// ValidationGap 是行情或指标口径的显式缺口。
type ValidationGap struct {
	Reason string `json:"reason"`
}

// SeriesResult 是单只标的的校验、指标与可选股性结果。
type SeriesResult struct {
	Status  string                 `json:"status"`
	Gaps    []ValidationGap        `json:"gaps"`
	Points  []IndicatorPoint       `json:"points"`
	Profile *StockCharacterProfile `json:"profile"`
	Defense *DefenseRecoveryMetric `json:"defense"`
}
