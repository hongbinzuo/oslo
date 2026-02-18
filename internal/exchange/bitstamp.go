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

type BitstampClient struct {
	baseURLs   []string
	httpClient *http.Client
}

func NewBitstampClient(baseURLs []string, timeout time.Duration) *BitstampClient {
	if len(baseURLs) == 0 {
		baseURLs = []string{"https://www.bitstamp.net", "https://bitstamp.net"}
	}
	return &BitstampClient{
		baseURLs: baseURLs,
		httpClient: &http.Client{
			Timeout: timeout,
		},
	}
}

func (c *BitstampClient) BuildFeature(ctx context.Context, symbol string, now time.Time) (model.FeatureSnapshot, error) {
	pair, err := normalizeBitstampPair(symbol)
	if err != nil {
		return model.FeatureSnapshot{}, err
	}

	candles5m, err := c.fetchOHLC(ctx, pair, 300, 220)
	if err != nil {
		return model.FeatureSnapshot{}, fmt.Errorf("fetch 5m ohlc: %w", err)
	}
	candles15m, err := c.fetchOHLC(ctx, pair, 900, 220)
	if err != nil {
		return model.FeatureSnapshot{}, fmt.Errorf("fetch 15m ohlc: %w", err)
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

	weeklyOpen := latest5m.Open
	if weekly, err := c.fetchOHLC(ctx, pair, int((7 * 24 * time.Hour).Seconds()), 4); err == nil {
		if wk, ok := latestClosed(weekly, now); ok {
			weeklyOpen = wk.Open
		}
	}

	yearlyOpen := weeklyOpen
	if daily, err := c.fetchOHLC(ctx, pair, int((24 * time.Hour).Seconds()), 420); err == nil {
		for _, cd := range daily {
			if cd.CloseTime.After(now.UTC()) {
				continue
			}
			if cd.OpenTime.Year() == now.UTC().Year() {
				yearlyOpen = cd.Open
				break
			}
		}
	}

	rsi15 := calcRSI(closes(closed15m), 14)
	trend15m := pctChange(closed5m, 3)
	trend1h := pctChange(closed5m, 12)
	trend4h := pctChange(closed5m, 48)
	resistance, support := referenceLevels(closed5m, 48)
	distToRes := math.Max(resistance-latest5m.Close, latest5m.Close*0.002)
	distToSup := math.Max(latest5m.Close-support, latest5m.Close*0.002)
	sweepHigh, sweepLow := detectSweep(closed5m, 20)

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
		Symbol:               strings.ToUpper(symbol),
		Price:                latest5m.Close,
		WeeklyOpen:           weeklyOpen,
		YearlyOpen:           yearlyOpen,
		OIChange5mPct:        0,
		FundingRate:          0,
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

func (c *BitstampClient) FetchKlines(ctx context.Context, symbol string, interval string, limit int) ([]Candle, error) {
	pair, err := normalizeBitstampPair(symbol)
	if err != nil {
		return nil, err
	}
	stepMap := map[string]int{"5m": 300, "15m": 900, "1h": 3600, "1d": 86400}
	step, ok := stepMap[interval]
	if !ok {
		return nil, fmt.Errorf("unsupported interval: %s", interval)
	}
	return c.fetchOHLC(ctx, pair, step, limit)
}

func (c *BitstampClient) fetchOHLC(ctx context.Context, pair string, stepSeconds int, limit int) ([]Candle, error) {
	q := url.Values{}
	q.Set("step", strconv.Itoa(stepSeconds))
	q.Set("limit", strconv.Itoa(limit))
	path := fmt.Sprintf("/api/v2/ohlc/%s/?%s", pair, q.Encode())
	body, err := c.get(ctx, path)
	if err != nil {
		return nil, err
	}

	var resp struct {
		Data struct {
			OHLC []struct {
				Open      string `json:"open"`
				High      string `json:"high"`
				Low       string `json:"low"`
				Close     string `json:"close"`
				Timestamp string `json:"timestamp"`
			} `json:"ohlc"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, fmt.Errorf("decode bitstamp ohlc: %w", err)
	}
	if len(resp.Data.OHLC) == 0 {
		return nil, errors.New("empty bitstamp ohlc")
	}

	candles := make([]Candle, 0, len(resp.Data.OHLC))
	dur := time.Duration(stepSeconds) * time.Second
	for _, row := range resp.Data.OHLC {
		ts, err := strconv.ParseInt(row.Timestamp, 10, 64)
		if err != nil {
			continue
		}
		open, err := strconv.ParseFloat(row.Open, 64)
		if err != nil {
			continue
		}
		high, err := strconv.ParseFloat(row.High, 64)
		if err != nil {
			continue
		}
		low, err := strconv.ParseFloat(row.Low, 64)
		if err != nil {
			continue
		}
		closePrice, err := strconv.ParseFloat(row.Close, 64)
		if err != nil {
			continue
		}
		openTime := time.Unix(ts, 0).UTC()
		closeTime := openTime.Add(dur).Add(-time.Millisecond)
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
		return nil, errors.New("invalid bitstamp ohlc")
	}
	sort.Slice(candles, func(i, j int) bool { return candles[i].OpenTime.Before(candles[j].OpenTime) })
	return candles, nil
}

func (c *BitstampClient) get(ctx context.Context, endpointPath string) ([]byte, error) {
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

func (c *BitstampClient) singleGet(ctx context.Context, fullURL string) ([]byte, error) {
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

func normalizeBitstampPair(symbol string) (string, error) {
	s := strings.ToLower(strings.TrimSpace(symbol))
	s = strings.ReplaceAll(s, "-", "")
	s = strings.ReplaceAll(s, "_", "")
	s = strings.ReplaceAll(s, "/", "")

	switch s {
	case "btcusdt", "btcusd":
		return "btcusd", nil
	case "ethusdt", "ethusd":
		return "ethusd", nil
	default:
		return "", fmt.Errorf("unsupported bitstamp pair for symbol %s", symbol)
	}
}
