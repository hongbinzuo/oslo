package model

import "time"

type FeatureSnapshot struct {
	GeneratedAt          time.Time `json:"generated_at"`
	Symbol               string    `json:"symbol"`
	Price                float64   `json:"price"`
	WeeklyOpen           float64   `json:"weekly_open"`
	YearlyOpen           float64   `json:"yearly_open"`
	OIChange5mPct        float64   `json:"oi_change_5m_pct"`
	FundingRate          float64   `json:"funding_rate"`
	RSI15m               float64   `json:"rsi_15m"`
	Trend15m             float64   `json:"trend_15m"`
	Trend1h              float64   `json:"trend_1h"`
	Trend4h              float64   `json:"trend_4h"`
	SweepHigh            bool      `json:"sweep_high"`
	SweepLow             bool      `json:"sweep_low"`
	DistanceToResistance float64   `json:"distance_to_resistance"`
	DistanceToSupport    float64   `json:"distance_to_support"`
	ReferenceResistance  float64   `json:"reference_resistance"`
	ReferenceSupport     float64   `json:"reference_support"`
	CandleOpenTime       time.Time `json:"candle_open_time"`
	CandleCloseTime      time.Time `json:"candle_close_time"`

	// Price action features for scalp engine
	FibGoldenHigh     float64 `json:"fib_golden_high"`
	FibGoldenLow      float64 `json:"fib_golden_low"`
	NearGoldenPocket  bool    `json:"near_golden_pocket"`
	OrderBlockHigh    float64 `json:"order_block_high"`
	OrderBlockLow     float64 `json:"order_block_low"`
	NearOrderBlock    bool    `json:"near_order_block"`
	TrendlineBreak    string  `json:"trendline_break"`
	PinBar            bool    `json:"pin_bar"`
	Engulfing         string  `json:"engulfing"`
	PriceAtSupport    bool    `json:"price_at_support"`
	PriceAtResistance bool    `json:"price_at_resistance"`
}

type Signal struct {
	GeneratedAt time.Time `json:"generated_at"`
	Symbol      string    `json:"symbol"`
	Direction   string    `json:"direction"`
	Mode        string    `json:"mode"`
	Entry       float64   `json:"entry"`
	StopLoss    float64   `json:"stop_loss"`
	Target1     float64   `json:"target_1"`
	RR          float64   `json:"rr"`
	Leverage    float64   `json:"leverage"`
	FundPct     float64   `json:"fund_pct"`
	Score       float64   `json:"score"`
	Confidence  float64   `json:"confidence"`
	Reasons     []string  `json:"reasons"`
	CandleOpen  time.Time `json:"candle_open"`
	Status      string    `json:"status,omitempty"`
	ClosedAt    time.Time `json:"closed_at,omitempty"`
	ClosePrice  float64   `json:"close_price,omitempty"`
}

type StyleProfile struct {
	Version           string         `json:"version"`
	SampleSize        int            `json:"sample_size"`
	ShortBias         float64        `json:"short_bias"`
	SLRatio           float64        `json:"sl_ratio"`
	TargetRatio       float64        `json:"target_ratio"`
	PreferredLeverage float64        `json:"preferred_leverage"`
	PreferredRiskPct  float64        `json:"preferred_risk_pct"`
	DefaultRR         float64        `json:"default_rr"`
	DirectionCount    map[string]int `json:"direction_count"`
}
