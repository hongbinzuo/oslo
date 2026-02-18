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

type BinanceClient struct {
	baseURLs   []string
	httpClient *http.Client
}

func NewBinanceClient(baseURLs []string, timeout time.Duration) *BinanceClient {
	if len(baseURLs) == 0 {
		baseURLs = []string{
			"https://fapi.binance.com",
			"https://dapi.binance.com",
		}
	}
	return &BinanceClient{
		baseURLs: baseURLs,
		httpClient: &http.Client{
			Timeout: timeout,
		},
	}
}

func (c *BinanceClient) BuildFeature(ctx context.Context, symbol string, now time.Time) (model.FeatureSnapshot, error) {
	symbol = strings.ToUpper(strings.TrimSpace(symbol))

	candles5m, err := c.fetchKlines(ctx, symbol, "5m", 200)
	if err != nil {
		return model.FeatureSnapshot{}, fmt.Errorf("fetch 5m klines: %w", err)
	}
	candles15m, err := c.fetchKlines(ctx, symbol, "15m", 200)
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

	weeklyOpen, err := c.fetchLatestOpen(ctx, symbol, "1w", now)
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

func (c *BinanceClient) FetchKlines(ctx context.Context, symbol string, interval string, limit int) ([]Candle, error) {
	return c.fetchKlines(ctx, strings.ToUpper(strings.TrimSpace(symbol)), interval, limit)
}

func (c *BinanceClient) fetchKlines(ctx context.Context, symbol, interval string, limit int) ([]Candle, error) {
	q := url.Values{}
	q.Set("symbol", symbol)
	q.Set("interval", interval)
	q.Set("limit", strconv.Itoa(limit))

	endpoint := fmt.Sprintf("/fapi/v1/klines?%s", q.Encode())
	body, err := c.get(ctx, endpoint)
	if err != nil {
		return nil, err
	}

	var data [][]interface{}
	if err := json.Unmarshal(body, &data); err != nil {
		return nil, fmt.Errorf("decode klines: %w", err)
	}

	candles := make([]Candle, 0, len(data))
	intervalDur, err := binanceIntervalDuration(interval)
	if err != nil {
		return nil, err
	}

	for _, row := range data {
		if len(row) < 5 {
			continue
		}
		openTime := time.UnixMilli(int64(row[0].(float64))).UTC()
		open, _ := strconv.ParseFloat(row[1].(string), 64)
		high, _ := strconv.ParseFloat(row[2].(string), 64)
		low, _ := strconv.ParseFloat(row[3].(string), 64)
		closePrice, _ := strconv.ParseFloat(row[4].(string), 64)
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

func (c *BinanceClient) fetchLatestOpen(ctx context.Context, symbol, interval string, now time.Time) (float64, error) {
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

func (c *BinanceClient) fetchYearlyOpen(ctx context.Context, symbol string, year int, now time.Time) (float64, error) {
	candles, err := c.fetchKlines(ctx, symbol, "1d", 420)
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

func (c *BinanceClient) fetchFundingRate(ctx context.Context, symbol string) (float64, error) {
	q := url.Values{}
	q.Set("symbol", symbol)
	q.Set("limit", "1")
	endpoint := fmt.Sprintf("/fapi/v1/fundingRate?%s", q.Encode())
	body, err := c.get(ctx, endpoint)
	if err != nil {
		return 0, err
	}

	var data []struct {
		FundingRate string `json:"fundingRate"`
	}
	if err := json.Unmarshal(body, &data); err != nil {
		return 0, err
	}
	if len(data) == 0 {
		return 0, errors.New("empty funding rate")
	}
	return strconv.ParseFloat(data[0].FundingRate, 64)
}

func (c *BinanceClient) fetchOIChange5m(ctx context.Context, symbol string) (float64, error) {
	q := url.Values{}
	q.Set("symbol", symbol)
	q.Set("period", "5m")
	q.Set("limit", "2")
	endpoint := fmt.Sprintf("/fapi/v1/openInterest?%s", q.Encode())
	body, err := c.get(ctx, endpoint)
	if err != nil {
		return 0, err
	}

	var data struct {
		OpenInterest string `json:"openInterest"`
	}
	if err := json.Unmarshal(body, &data); err != nil {
		return 0, err
	}

	current, err := strconv.ParseFloat(data.OpenInterest, 64)
	if err != nil {
		return 0, err
	}

	time.Sleep(100 * time.Millisecond)
	body2, err := c.get(ctx, endpoint)
	if err != nil {
		return 0, err
	}
	var data2 struct {
		OpenInterest string `json:"openInterest"`
	}
	if err := json.Unmarshal(body2, &data2); err != nil {
		return 0, err
	}
	prev, err := strconv.ParseFloat(data2.OpenInterest, 64)
	if err != nil || prev == 0 {
		return 0, nil
	}
	return (current - prev) / prev * 100.0, nil
}

func (c *BinanceClient) get(ctx context.Context, endpointPath string) ([]byte, error) {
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

func (c *BinanceClient) singleGet(ctx context.Context, fullURL string) ([]byte, error) {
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

func binanceIntervalDuration(interval string) (time.Duration, error) {
	switch interval {
	case "1m":
		return time.Minute, nil
	case "3m":
		return 3 * time.Minute, nil
	case "5m":
		return 5 * time.Minute, nil
	case "15m":
		return 15 * time.Minute, nil
	case "30m":
		return 30 * time.Minute, nil
	case "1h":
		return time.Hour, nil
	case "2h":
		return 2 * time.Hour, nil
	case "4h":
		return 4 * time.Hour, nil
	case "6h":
		return 6 * time.Hour, nil
	case "12h":
		return 12 * time.Hour, nil
	case "1d":
		return 24 * time.Hour, nil
	case "1w":
		return 7 * 24 * time.Hour, nil
	default:
		return 0, fmt.Errorf("unsupported interval: %s", interval)
	}
}
