package engine

import (
	"math"

	"oslo/internal/model"
)

type ScalpEngine struct {
	profile    model.StyleProfile
	minReasons int
}

func NewScalpEngine(profile model.StyleProfile, minReasons int) *ScalpEngine {
	if profile.PreferredLeverage <= 0 {
		profile.PreferredLeverage = 50
	}
	if profile.DefaultRR <= 0 {
		profile.DefaultRR = 2
	}
	if minReasons <= 0 {
		minReasons = 2
	}
	return &ScalpEngine{
		profile:    profile,
		minReasons: minReasons,
	}
}

// evaluate checks price action conditions and returns direction + reasons.
// Any single condition group is enough to trigger a signal.
func (e *ScalpEngine) evaluate(f model.FeatureSnapshot) (string, []string) {
	var longReasons, shortReasons []string

	// 1. Golden Pocket bounce + candle confirmation
	if f.NearGoldenPocket {
		if f.PinBar || f.Engulfing == "BULL" {
			longReasons = append(longReasons, "golden pocket bounce")
		}
		if f.PinBar || f.Engulfing == "BEAR" {
			shortReasons = append(shortReasons, "golden pocket rejection")
		}
	}

	// 2. Liquidity sweep reversal
	if f.SweepLow {
		longReasons = append(longReasons, "sweep low reversal")
	}
	if f.SweepHigh {
		shortReasons = append(shortReasons, "sweep high reversal")
	}

	// 3. Support/Resistance + candle pattern
	if f.PriceAtSupport && (f.PinBar || f.Engulfing == "BULL") {
		longReasons = append(longReasons, "support + reversal candle")
	}
	if f.PriceAtResistance && (f.PinBar || f.Engulfing == "BEAR") {
		shortReasons = append(shortReasons, "resistance + reversal candle")
	}

	// 4. Order Block reaction
	if f.NearOrderBlock {
		if f.OrderBlockLow > 0 && f.Price > f.OrderBlockLow && (f.PinBar || f.Engulfing == "BULL") {
			longReasons = append(longReasons, "demand order block")
		}
		if f.OrderBlockHigh > 0 && f.Price < f.OrderBlockHigh && (f.PinBar || f.Engulfing == "BEAR") {
			shortReasons = append(shortReasons, "supply order block")
		}
	}

	// 5. Trendline break
	if f.TrendlineBreak == "UP" {
		longReasons = append(longReasons, "trendline break up")
	}
	if f.TrendlineBreak == "DOWN" {
		shortReasons = append(shortReasons, "trendline break down")
	}

	// Need at least 1 reason to trigger
	if len(longReasons) == 0 && len(shortReasons) == 0 {
		return "", nil
	}
	if len(longReasons) > len(shortReasons) {
		return "LONG", longReasons
	}
	if len(shortReasons) > len(longReasons) {
		return "SHORT", shortReasons
	}
	// Tie: use short bias from profile
	if e.profile.ShortBias > 0.5 {
		return "SHORT", shortReasons
	}
	return "LONG", longReasons
}

func (e *ScalpEngine) Generate(f model.FeatureSnapshot) *model.Signal {
	dir, reasons := e.evaluate(f)
	if dir == "" {
		return nil
	}
	if len(reasons) < e.minReasons {
		return nil
	}
	if !isTrendAligned(dir, f.Trend15m, f.Trend1h) {
		return nil
	}

	entry := f.Price
	rr := clamp(e.profile.DefaultRR, 1.5, 3.0)
	leverage := clamp(e.profile.PreferredLeverage, 20, 100)
	fundPct := clamp(e.profile.PreferredRiskPct*0.6, 3, 10)

	var sl, tp float64
	if dir == "LONG" {
		slDist := math.Max(f.Price*0.004, f.DistanceToSupport*0.5)
		sl = entry - slDist
		tp = entry + rr*slDist
	} else {
		slDist := math.Max(f.Price*0.004, f.DistanceToResistance*0.5)
		sl = entry + slDist
		tp = entry - rr*slDist
	}

	score := float64(len(reasons)) * 25
	score = clamp(score, 25, 100)

	if len(reasons) > 4 {
		reasons = reasons[:4]
	}

	return &model.Signal{
		GeneratedAt: f.GeneratedAt,
		Symbol:      f.Symbol,
		Direction:   dir,
		Mode:        "scalp",
		Entry:       round(entry, 2),
		StopLoss:    round(sl, 2),
		Target1:     round(tp, 2),
		RR:          round(rr, 2),
		Leverage:    round(leverage, 2),
		FundPct:     round(fundPct, 2),
		Score:       round(score, 1),
		Confidence:  round(clamp(score/100, 0, 1), 2),
		Reasons:     reasons,
		CandleOpen:  f.CandleOpenTime,
	}
}

func isTrendAligned(direction string, trend15m, trend1h float64) bool {
	if direction == "LONG" {
		return trend15m > 0 && trend1h > 0
	}
	if direction == "SHORT" {
		return trend15m < 0 && trend1h < 0
	}
	return false
}
