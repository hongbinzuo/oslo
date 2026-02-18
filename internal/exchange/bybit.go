package exchange

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"oslo/internal/model"
)

type Candle struct {
	OpenTime  time.Time
	CloseTime time.Time
	Open      float64
	High      float64
	Low       float64
	Close     float64
}

type BybitClient struct {
	baseURLs   []string
	httpClient *http.Client
}

type bybitEnvelope struct {
	RetCode int             `json:"retCode"`
	RetMsg  string          `json:"retMsg"`
	Result  json.RawMessage `json:"result"`
}

func NewBybitClient(baseURLs []string, timeout time.Duration) *BybitClient {
	if len(baseURLs) == 0 {
		baseURLs = []string{"https://api.bybit.com", "https://api.bytick.com"}
	}
	return &BybitClient{
		baseURLs: baseURLs,
		httpClient: &http.Client{
			Timeout: timeout,
		},
	}
}

func (c *BybitClient) BuildFeature(ctx context.Context, symbol string, now time.Time) (model.FeatureSnapshot, error) {
	candles5m, err := c.fetchKlines(ctx, symbol, "5", 200)
	if err != nil {
		return model.FeatureSnapshot{}, fmt.Errorf("fetch 5m klines: %w", err)
	}
	candles15m, err := c.fetchKlines(ctx, symbol, "15", 200)
	if err != nil {
		return model.FeatureSnapshot{}, fmt.Errorf("fetch 15m klines: %w", err)
	}

	latest5m, ok := latestClosed(candles5m, now)
	if !ok {
		return model.FeatureSnapshot{}, errors.New("no closed 5m candle")
	}
	closed5m := closedCandles(candles5m, now)
	closed15m := closedCandles(candles15m, now)
	if len(closed5m) < 60 || len(closed15m) < 30 {
		return model.FeatureSnapshot{}, errors.New("insufficient candle history")
	}

	weeklyOpen, err := c.fetchLatestOpen(ctx, symbol, "W", now)
	if err != nil {
		weeklyOpen = latest5m.Open
	}
	yearlyOpen, err := c.fetchYearlyOpen(ctx, symbol, now.UTC().Year(), now)
	if err != nil {
		yearlyOpen = weeklyOpen
	}

	oiChange, err := c.fetchOIChange5m(ctx, symbol)
	if err != nil {
		oiChange = 0
	}
	funding, err := c.fetchFundingRate(ctx, symbol)
	if err != nil {
		funding = 0
	}

	rsi15 := calcRSI(closes(closed15m), 14)
	trend15m := pctChange(closed5m, 3)
	trend1h := pctChange(closed5m, 12)
	trend4h := pctChange(closed5m, 48)

	resistance, support := referenceLevels(closed5m, 48)
	distToRes := math.Max(resistance-latest5m.Close, latest5m.Close*0.002)
	distToSup := math.Max(latest5m.Close-support, latest5m.Close*0.002)
	sweepHigh, sweepLow := detectSweep(closed5m, 20)

	// Price action features for scalp engine
	fibHigh, fibLow := calcFibLevels(closed5m, 48)
	obHigh, obLow := detectOrderBlock(closed5m, 20)
	tlBreak := detectTrendlineBreak(closed5m, 30)
	pinBar := detectPinBar(latest5m)
	engulfing := ""
	if len(closed5m) >= 2 {
		engulfing = detectEngulfing(closed5m[len(closed5m)-2], latest5m)
	}

	return model.FeatureSnapshot{
		GeneratedAt:          now.UTC(),
		Symbol:               symbol,
		Price:                latest5m.Close,
		WeeklyOpen:           weeklyOpen,
		YearlyOpen:           yearlyOpen,
		OIChange5mPct:        oiChange,
		FundingRate:          funding,
		RSI15m:               rsi15,
		Trend15m:             trend15m,
		Trend1h:              trend1h,
		Trend4h:              trend4h,
		SweepHigh:            sweepHigh,
		SweepLow:             sweepLow,
		DistanceToResistance: distToRes,
		DistanceToSupport:    distToSup,
		ReferenceResistance:  resistance,
		ReferenceSupport:     support,
		CandleOpenTime:       latest5m.OpenTime,
		CandleCloseTime:      latest5m.CloseTime,
		FibGoldenHigh:        fibHigh,
		FibGoldenLow:         fibLow,
		NearGoldenPocket:     isNearLevel(latest5m.Close, fibHigh, 0.003) || isNearLevel(latest5m.Close, fibLow, 0.003),
		OrderBlockHigh:       obHigh,
		OrderBlockLow:        obLow,
		NearOrderBlock:       isNearLevel(latest5m.Close, obHigh, 0.003) || isNearLevel(latest5m.Close, obLow, 0.003),
		TrendlineBreak:       tlBreak,
		PinBar:               pinBar,
		Engulfing:            engulfing,
		PriceAtSupport:       isNearLevel(latest5m.Close, support, 0.003),
		PriceAtResistance:    isNearLevel(latest5m.Close, resistance, 0.003),
	}, nil
}

func (c *BybitClient) FetchKlines(ctx context.Context, symbol string, interval string, limit int) ([]Candle, error) {
	return c.fetchKlines(ctx, symbol, interval, limit)
}

func (c *BybitClient) fetchKlines(ctx context.Context, symbol, interval string, limit int) ([]Candle, error) {
	q := url.Values{}
	q.Set("category", "linear")
	q.Set("symbol", symbol)
	q.Set("interval", interval)
	q.Set("limit", strconv.Itoa(limit))

	endpoint := fmt.Sprintf("/v5/market/kline?%s", q.Encode())
	body, err := c.get(ctx, endpoint)
	if err != nil {
		return nil, err
	}

	var env bybitEnvelope
	if err := json.Unmarshal(body, &env); err != nil {
		return nil, fmt.Errorf("decode bybit envelope: %w", err)
	}
	if env.RetCode != 0 {
		return nil, fmt.Errorf("bybit retCode=%d retMsg=%s", env.RetCode, env.RetMsg)
	}

	var result struct {
		List [][]string `json:"list"`
	}
	if err := json.Unmarshal(env.Result, &result); err != nil {
		return nil, fmt.Errorf("decode kline result: %w", err)
	}

	candles := make([]Candle, 0, len(result.List))
	intervalDur, err := intervalDuration(interval)
	if err != nil {
		return nil, err
	}

	for _, row := range result.List {
		if len(row) < 5 {
			continue
		}
		startTS, err := strconv.ParseInt(row[0], 10, 64)
		if err != nil {
			continue
		}
		open, err := strconv.ParseFloat(row[1], 64)
		if err != nil {
			continue
		}
		high, err := strconv.ParseFloat(row[2], 64)
		if err != nil {
			continue
		}
		low, err := strconv.ParseFloat(row[3], 64)
		if err != nil {
			continue
		}
		closePrice, err := strconv.ParseFloat(row[4], 64)
		if err != nil {
			continue
		}
		openTime := time.UnixMilli(startTS).UTC()
		closeTime := openTime.Add(intervalDur).Add(-time.Millisecond)
		candles = append(candles, Candle{
			OpenTime:  openTime,
			CloseTime: closeTime,
			Open:      open,
			High:      high,
			Low:       low,
			Close:     closePrice,
		})
	}
	if len(candles) == 0 {
		return nil, errors.New("empty kline response")
	}
	sort.Slice(candles, func(i, j int) bool { return candles[i].OpenTime.Before(candles[j].OpenTime) })
	return candles, nil
}

func (c *BybitClient) fetchLatestOpen(ctx context.Context, symbol, interval string, now time.Time) (float64, error) {
	candles, err := c.fetchKlines(ctx, symbol, interval, 10)
	if err != nil {
		return 0, err
	}
	latest, ok := latestClosed(candles, now)
	if !ok {
		return 0, errors.New("no closed interval candle")
	}
	return latest.Open, nil
}

func (c *BybitClient) fetchYearlyOpen(ctx context.Context, symbol string, year int, now time.Time) (float64, error) {
	candles, err := c.fetchKlines(ctx, symbol, "D", 420)
	if err != nil {
		return 0, err
	}
	for _, cd := range candles {
		if cd.CloseTime.After(now.UTC()) {
			continue
		}
		if cd.OpenTime.Year() == year {
			return cd.Open, nil
		}
	}
	if len(candles) > 0 {
		return candles[len(candles)-1].Open, nil
	}
	return 0, errors.New("yearly open not found")
}

func (c *BybitClient) fetchFundingRate(ctx context.Context, symbol string) (float64, error) {
	q := url.Values{}
	q.Set("category", "linear")
	q.Set("symbol", symbol)
	q.Set("limit", "1")
	endpoint := fmt.Sprintf("/v5/market/funding/history?%s", q.Encode())
	body, err := c.get(ctx, endpoint)
	if err != nil {
		return 0, err
	}

	var env bybitEnvelope
	if err := json.Unmarshal(body, &env); err != nil {
		return 0, err
	}
	if env.RetCode != 0 {
		return 0, fmt.Errorf("bybit retCode=%d retMsg=%s", env.RetCode, env.RetMsg)
	}
	var result struct {
		List []struct {
			FundingRate string `json:"fundingRate"`
		} `json:"list"`
	}
	if err := json.Unmarshal(env.Result, &result); err != nil {
		return 0, err
	}
	if len(result.List) == 0 {
		return 0, errors.New("empty funding list")
	}
	return strconv.ParseFloat(result.List[0].FundingRate, 64)
}

func (c *BybitClient) fetchOIChange5m(ctx context.Context, symbol string) (float64, error) {
	q := url.Values{}
	q.Set("category", "linear")
	q.Set("symbol", symbol)
	q.Set("intervalTime", "5min")
	q.Set("limit", "2")
	endpoint := fmt.Sprintf("/v5/market/open-interest?%s", q.Encode())
	body, err := c.get(ctx, endpoint)
	if err != nil {
		return 0, err
	}

	var env bybitEnvelope
	if err := json.Unmarshal(body, &env); err != nil {
		return 0, err
	}
	if env.RetCode != 0 {
		return 0, fmt.Errorf("bybit retCode=%d retMsg=%s", env.RetCode, env.RetMsg)
	}

	var result struct {
		List []struct {
			OpenInterest string `json:"openInterest"`
			Timestamp    string `json:"timestamp"`
		} `json:"list"`
	}
	if err := json.Unmarshal(env.Result, &result); err != nil {
		return 0, err
	}
	if len(result.List) < 2 {
		return 0, errors.New("insufficient oi points")
	}
	type point struct {
		ts int64
		v  float64
	}
	pts := make([]point, 0, len(result.List))
	for _, item := range result.List {
		ts, err := strconv.ParseInt(item.Timestamp, 10, 64)
		if err != nil {
			continue
		}
		v, err := strconv.ParseFloat(item.OpenInterest, 64)
		if err != nil {
			continue
		}
		pts = append(pts, point{ts: ts, v: v})
	}
	if len(pts) < 2 {
		return 0, errors.New("invalid oi values")
	}
	sort.Slice(pts, func(i, j int) bool { return pts[i].ts < pts[j].ts })
	prev := pts[len(pts)-2].v
	last := pts[len(pts)-1].v
	if prev == 0 {
		return 0, nil
	}
	return (last - prev) / prev * 100.0, nil
}

func (c *BybitClient) get(ctx context.Context, endpointPath string) ([]byte, error) {
	var lastErr error
	for attempt := 0; attempt < 2; attempt++ {
		for _, base := range c.baseURLs {
			fullURL := strings.TrimRight(base, "/") + endpointPath
			body, err := c.singleGet(ctx, fullURL)
			if err == nil {
				return body, nil
			}
			lastErr = err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(time.Duration(attempt+1) * 500 * time.Millisecond):
		}
	}
	if lastErr == nil {
		lastErr = errors.New("request failed")
	}
	return nil, lastErr
}

func (c *BybitClient) singleGet(ctx context.Context, fullURL string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fullURL, nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		return nil, fmt.Errorf("url=%s status=%d body=%s", fullURL, resp.StatusCode, string(raw))
	}
	return io.ReadAll(resp.Body)
}

func intervalDuration(interval string) (time.Duration, error) {
	switch interval {
	case "1":
		return time.Minute, nil
	case "3":
		return 3 * time.Minute, nil
	case "5":
		return 5 * time.Minute, nil
	case "15":
		return 15 * time.Minute, nil
	case "30":
		return 30 * time.Minute, nil
	case "60":
		return time.Hour, nil
	case "120":
		return 2 * time.Hour, nil
	case "240":
		return 4 * time.Hour, nil
	case "360":
		return 6 * time.Hour, nil
	case "720":
		return 12 * time.Hour, nil
	case "D":
		return 24 * time.Hour, nil
	case "W":
		return 7 * 24 * time.Hour, nil
	default:
		return 0, fmt.Errorf("unsupported interval: %s", interval)
	}
}

func latestClosed(candles []Candle, now time.Time) (Candle, bool) {
	if len(candles) == 0 {
		return Candle{}, false
	}
	now = now.UTC()
	for i := len(candles) - 1; i >= 0; i-- {
		if candles[i].CloseTime.Before(now) || candles[i].CloseTime.Equal(now) {
			return candles[i], true
		}
	}
	return Candle{}, false
}

func closedCandles(candles []Candle, now time.Time) []Candle {
	now = now.UTC()
	out := make([]Candle, 0, len(candles))
	for _, cd := range candles {
		if cd.CloseTime.Before(now) || cd.CloseTime.Equal(now) {
			out = append(out, cd)
		}
	}
	return out
}

func closes(candles []Candle) []float64 {
	out := make([]float64, 0, len(candles))
	for _, c := range candles {
		out = append(out, c.Close)
	}
	return out
}

func calcRSI(values []float64, period int) float64 {
	if len(values) < period+1 {
		return 50
	}
	gain := 0.0
	loss := 0.0
	for i := len(values) - period; i < len(values); i++ {
		delta := values[i] - values[i-1]
		if delta >= 0 {
			gain += delta
		} else {
			loss += -delta
		}
	}
	avgGain := gain / float64(period)
	avgLoss := loss / float64(period)
	if avgLoss == 0 {
		return 100
	}
	rs := avgGain / avgLoss
	return 100 - (100 / (1 + rs))
}

func pctChange(candles []Candle, lookback int) float64 {
	if len(candles) <= lookback {
		return 0
	}
	last := candles[len(candles)-1].Close
	base := candles[len(candles)-1-lookback].Close
	if base == 0 {
		return 0
	}
	return (last - base) / base
}

func referenceLevels(candles []Candle, lookback int) (resistance, support float64) {
	if len(candles) == 0 {
		return 0, 0
	}
	if lookback > len(candles)-1 {
		lookback = len(candles) - 1
	}
	start := len(candles) - 1 - lookback
	if start < 0 {
		start = 0
	}
	resistance = candles[start].High
	support = candles[start].Low
	for i := start; i < len(candles)-1; i++ {
		if candles[i].High > resistance {
			resistance = candles[i].High
		}
		if candles[i].Low < support {
			support = candles[i].Low
		}
	}
	return resistance, support
}

func detectSweep(candles []Candle, lookback int) (bool, bool) {
	if len(candles) < lookback+2 {
		return false, false
	}
	latest := candles[len(candles)-1]
	start := len(candles) - 1 - lookback
	if start < 0 {
		start = 0
	}
	prevHigh := candles[start].High
	prevLow := candles[start].Low
	for i := start; i < len(candles)-1; i++ {
		if candles[i].High > prevHigh {
			prevHigh = candles[i].High
		}
		if candles[i].Low < prevLow {
			prevLow = candles[i].Low
		}
	}
	sweepHigh := latest.High > prevHigh && latest.Close < prevHigh
	sweepLow := latest.Low < prevLow && latest.Close > prevLow
	return sweepHigh, sweepLow
}

// calcFibLevels finds swing high/low in lookback period and returns golden pocket levels (0.618-0.65).
func calcFibLevels(candles []Candle, lookback int) (goldenHigh, goldenLow float64) {
	if len(candles) < lookback+1 {
		return 0, 0
	}
	start := len(candles) - 1 - lookback
	if start < 0 {
		start = 0
	}
	swingHigh := candles[start].High
	swingLow := candles[start].Low
	for i := start; i < len(candles)-1; i++ {
		if candles[i].High > swingHigh {
			swingHigh = candles[i].High
		}
		if candles[i].Low < swingLow {
			swingLow = candles[i].Low
		}
	}
	rng := swingHigh - swingLow
	if rng <= 0 {
		return 0, 0
	}
	// Golden pocket for bearish retracement (from high down)
	goldenHigh = swingHigh - rng*0.618
	// Golden pocket for bullish retracement (from low up)
	goldenLow = swingLow + rng*0.618
	return goldenHigh, goldenLow
}

func isNearLevel(price, level, thresholdPct float64) bool {
	if level == 0 {
		return false
	}
	return math.Abs(price-level)/level < thresholdPct
}

// detectOrderBlock finds the last consolidation zone before a strong move.
func detectOrderBlock(candles []Candle, lookback int) (obHigh, obLow float64) {
	if len(candles) < lookback+1 {
		return 0, 0
	}
	start := len(candles) - lookback
	if start < 0 {
		start = 0
	}
	avgBody := 0.0
	for i := start; i < len(candles); i++ {
		avgBody += math.Abs(candles[i].Close - candles[i].Open)
	}
	avgBody /= float64(len(candles) - start)
	if avgBody == 0 {
		return 0, 0
	}

	// Walk backwards to find a strong candle (body > 2x average)
	for i := len(candles) - 2; i >= start+1; i-- {
		body := math.Abs(candles[i].Close - candles[i].Open)
		if body > avgBody*2 {
			// The candle before the strong move is the order block
			ob := candles[i-1]
			if candles[i].Close > candles[i].Open {
				// Bullish strong move → bullish OB (demand)
				obLow = math.Min(ob.Open, ob.Close)
			} else {
				// Bearish strong move → bearish OB (supply)
				obHigh = math.Max(ob.Open, ob.Close)
			}
			return obHigh, obLow
		}
	}
	return 0, 0
}

// detectTrendlineBreak checks if price broke above recent lower-highs or below recent higher-lows.
func detectTrendlineBreak(candles []Candle, lookback int) string {
	if len(candles) < lookback+1 {
		return ""
	}
	start := len(candles) - 1 - lookback
	if start < 0 {
		start = 0
	}
	latest := candles[len(candles)-1]

	// Find two most recent swing highs and swing lows using simple 3-bar pivot
	var swingHighs, swingLows []float64
	for i := start + 1; i < len(candles)-2; i++ {
		if candles[i].High > candles[i-1].High && candles[i].High > candles[i+1].High {
			swingHighs = append(swingHighs, candles[i].High)
		}
		if candles[i].Low < candles[i-1].Low && candles[i].Low < candles[i+1].Low {
			swingLows = append(swingLows, candles[i].Low)
		}
	}

	// Check downtrend line break (descending highs broken upward)
	if len(swingHighs) >= 2 {
		last2 := swingHighs[len(swingHighs)-1]
		last1 := swingHighs[len(swingHighs)-2]
		if last1 > last2 && latest.Close > last2 {
			return "UP"
		}
	}
	// Check uptrend line break (ascending lows broken downward)
	if len(swingLows) >= 2 {
		last2 := swingLows[len(swingLows)-1]
		last1 := swingLows[len(swingLows)-2]
		if last1 < last2 && latest.Close < last2 {
			return "DOWN"
		}
	}
	return ""
}

func detectPinBar(c Candle) bool {
	body := math.Abs(c.Close - c.Open)
	upperWick := c.High - math.Max(c.Open, c.Close)
	lowerWick := math.Min(c.Open, c.Close) - c.Low
	if body == 0 {
		return false
	}
	return upperWick > body*2 || lowerWick > body*2
}

func detectEngulfing(prev, curr Candle) string {
	prevBody := math.Abs(prev.Close - prev.Open)
	currBody := math.Abs(curr.Close - curr.Open)
	if prevBody == 0 || currBody <= prevBody {
		return ""
	}
	if prev.Close < prev.Open && curr.Close > curr.Open &&
		curr.Open <= prev.Close && curr.Close >= prev.Open {
		return "BULL"
	}
	if prev.Close > prev.Open && curr.Close < curr.Open &&
		curr.Open >= prev.Close && curr.Close <= prev.Open {
		return "BEAR"
	}
	return ""
}
