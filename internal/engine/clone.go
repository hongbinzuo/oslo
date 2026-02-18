package engine

import (
	"math"
	"strings"
	"time"

	"oslo/internal/model"
)

type CloneEngine struct {
	profile model.StyleProfile
}

func NewCloneEngine(profile model.StyleProfile) *CloneEngine {
	if profile.PreferredLeverage <= 0 {
		profile.PreferredLeverage = 20
	}
	if profile.PreferredRiskPct <= 0 {
		profile.PreferredRiskPct = 7
	}
	if profile.DefaultRR <= 0 {
		profile.DefaultRR = 2
	}
	return &CloneEngine{profile: profile}
}

func (e *CloneEngine) Profile() model.StyleProfile {
	return e.profile
}

func (e *CloneEngine) Generate(feature model.FeatureSnapshot) *model.Signal {
	longScore := 0.0
	shortScore := 0.0
	longReasons := make([]string, 0, 6)
	shortReasons := make([]string, 0, 6)

	if feature.Trend4h >= 0 {
		longScore += 20
		longReasons = append(longReasons, "4h trend non-negative")
	}
	if feature.Trend4h <= 0 {
		shortScore += 20
		shortReasons = append(shortReasons, "4h trend non-positive")
	}

	if feature.SweepLow {
		longScore += 30
		longReasons = append(longReasons, "liquidity sweep low")
	}
	if feature.SweepHigh {
		shortScore += 30
		shortReasons = append(shortReasons, "liquidity sweep high")
	}

	if feature.OIChange5mPct >= 2 {
		longScore += 12
		shortScore += 12
	}
	if feature.OIChange5mPct >= 4 {
		longScore += 8
		shortScore += 8
	}

	if feature.RSI15m <= 35 {
		longScore += 20
		longReasons = append(longReasons, "15m RSI oversold")
	}
	if feature.RSI15m >= 65 {
		shortScore += 20
		shortReasons = append(shortReasons, "15m RSI overbought")
	}

	if feature.Price < feature.WeeklyOpen && feature.Price < feature.YearlyOpen {
		longScore += 10
		longReasons = append(longReasons, "below key opens")
	}
	if feature.Price > feature.WeeklyOpen && feature.Price > feature.YearlyOpen {
		shortScore += 10
		shortReasons = append(shortReasons, "above key opens")
	}

	if feature.FundingRate >= 0.02 {
		shortScore += 10
		shortReasons = append(shortReasons, "funding crowded long")
	}
	if feature.FundingRate <= -0.02 {
		longScore += 10
		longReasons = append(longReasons, "funding crowded short")
	}

	maxScore := math.Max(longScore, shortScore)
	if maxScore < 60 {
		return nil
	}

	direction := "LONG"
	score := longScore
	reasons := longReasons
	if shortScore > longScore {
		direction = "SHORT"
		score = shortScore
		reasons = shortReasons
	}

	score = clamp(score, 0, 100)
	entry := feature.Price
	rr := clamp(e.profile.DefaultRR, 1.5, 3.0)

	var stopLoss float64
	var target1 float64
	if direction == "LONG" {
		slDistance := math.Max(feature.Price*0.006, feature.DistanceToSupport)
		stopLoss = entry - slDistance
		target1 = entry + rr*slDistance
	} else {
		slDistance := math.Max(feature.Price*0.006, feature.DistanceToResistance)
		stopLoss = entry + slDistance
		target1 = entry - rr*slDistance
	}

	levMultiplier := 1.0
	if score >= 80 {
		levMultiplier = 1.2
	}
	leverage := clamp(e.profile.PreferredLeverage*levMultiplier, 5, 50)
	fundPct := e.profile.PreferredRiskPct
	if score < 70 {
		fundPct = fundPct * 0.8
	}

	if len(reasons) > 4 {
		reasons = reasons[:4]
	}
	for i := range reasons {
		reasons[i] = strings.TrimSpace(reasons[i])
	}

	return &model.Signal{
		GeneratedAt: feature.GeneratedAt,
		Symbol:      feature.Symbol,
		Direction:   direction,
		Mode:        "swing",
		Entry:       round(entry, 2),
		StopLoss:    round(stopLoss, 2),
		Target1:     round(target1, 2),
		RR:          round(math.Abs((target1-entry)/(entry-stopLoss)), 2),
		Leverage:    round(leverage, 2),
		FundPct:     round(fundPct, 2),
		Score:       round(score, 1),
		Confidence:  round(clamp(score/100, 0, 1), 2),
		Reasons:     reasons,
		CandleOpen:  feature.CandleOpenTime,
	}
}

func clamp(v, lo, hi float64) float64 {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

func round(v float64, places int) float64 {
	mul := math.Pow(10, float64(places))
	return math.Round(v*mul) / mul
}

func NextRunTime(now time.Time, interval time.Duration) time.Time {
	if interval <= 0 {
		interval = 5 * time.Minute
	}
	base := now.UTC().Truncate(interval)
	if base.Equal(now.UTC()) {
		return base.Add(5 * time.Second)
	}
	return base.Add(interval).Add(5 * time.Second)
}
