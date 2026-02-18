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

type OKXClient struct {
	baseURLs   []string
	httpClient *http.Client
}

type okxResponse struct {
	Code string          `json:"code"`
	Msg  string          `json:"msg"`
	Data json.RawMessage `json:"data"`
}

func NewOKXClient(baseURLs []string, timeout time.Duration) *OKXClient {
	if len(baseURLs) == 0 {
		baseURLs = []string{
			"https://www.okx.com",
			"https://okx.com",
			"https://aws.okx.com",
		}
	}
	return &OKXClient{
		baseURLs: baseURLs,
		httpClient: &http.Client{
			Timeout: timeout,
		},
	}
}

func (c *OKXClient) BuildFeature(ctx context.Context, symbol string, now time.Time) (model.FeatureSnapshot, error) {
	instId := convertSymbol(symbol)

	candles5m, err := c.fetchKlines(ctx, instId, "5m", 200)
	if err != nil {
		return model.FeatureSnapshot{}, fmt.Errorf("fetch 5m klines: %w", err)
	}
	candles15m, err := c.fetchKlines(ctx, instId, "15m", 200)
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

	weeklyOpen, err := c.fetchLatestOpen(ctx, instId, "1W", now)
	if err != nil {
		weeklyOpen = latest5m.Open
	}
	yearlyOpen, err := c.fetchYearlyOpen(ctx, instId, now.UTC().Year(), now)
	if err != nil {
		yearlyOpen = weeklyOpen
	}

	oiChange, err := c.fetchOIChange5m(ctx, instId)
	if err != nil {
		oiChange = 0
	}
	funding, err := c.fetchFundingRate(ctx, instId)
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

func (c *OKXClient) FetchKlines(ctx context.Context, symbol string, interval string, limit int) ([]Candle, error) {
	return c.fetchKlines(ctx, convertSymbol(symbol), interval, limit)
}

func (c *OKXClient) fetchKlines(ctx context.Context, instId, bar string, limit int) ([]Candle, error) {
	q := url.Values{}
	q.Set("instId", instId)
	q.Set("bar", bar)
	q.Set("limit", strconv.Itoa(limit))

	endpoint := fmt.Sprintf("/api/v5/market/candles?%s", q.Encode())
	body, err := c.get(ctx, endpoint)
	if err != nil {
		return nil, err
	}

	var resp okxResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, fmt.Errorf("decode okx response: %w", err)
	}
	if resp.Code != "0" {
		return nil, fmt.Errorf("okx code=%s msg=%s", resp.Code, resp.Msg)
	}

	var data [][]string
	if err := json.Unmarshal(resp.Data, &data); err != nil {
		return nil, fmt.Errorf("decode candles data: %w", err)
	}

	candles := make([]Candle, 0, len(data))
	barDur, err := okxBarDuration(bar)
	if err != nil {
		return nil, err
	}

	for _, row := range data {
		if len(row) < 5 {
			continue
		}
		ts, err := strconv.ParseInt(row[0], 10, 64)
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
		openTime := time.UnixMilli(ts).UTC()
		closeTime := openTime.Add(barDur).Add(-time.Millisecond)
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

func (c *OKXClient) fetchLatestOpen(ctx context.Context, instId, bar string, now time.Time) (float64, error) {
	candles, err := c.fetchKlines(ctx, instId, bar, 10)
	if err != nil {
		return 0, err
	}
	latest, ok := latestClosed(candles, now)
	if !ok {
		return 0, errors.New("no closed interval candle")
	}
	return latest.Open, nil
}

func (c *OKXClient) fetchYearlyOpen(ctx context.Context, instId string, year int, now time.Time) (float64, error) {
	candles, err := c.fetchKlines(ctx, instId, "1D", 420)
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

func (c *OKXClient) fetchFundingRate(ctx context.Context, instId string) (float64, error) {
	q := url.Values{}
	q.Set("instId", instId)
	endpoint := fmt.Sprintf("/api/v5/public/funding-rate?%s", q.Encode())
	body, err := c.get(ctx, endpoint)
	if err != nil {
		return 0, err
	}

	var resp okxResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		return 0, err
	}
	if resp.Code != "0" {
		return 0, fmt.Errorf("okx code=%s msg=%s", resp.Code, resp.Msg)
	}

	var data []struct {
		FundingRate string `json:"fundingRate"`
	}
	if err := json.Unmarshal(resp.Data, &data); err != nil {
		return 0, err
	}
	if len(data) == 0 {
		return 0, errors.New("empty funding rate")
	}
	return strconv.ParseFloat(data[0].FundingRate, 64)
}

func (c *OKXClient) fetchOIChange5m(ctx context.Context, instId string) (float64, error) {
	q := url.Values{}
	q.Set("instId", instId)
	q.Set("period", "5m")
	endpoint := fmt.Sprintf("/api/v5/public/open-interest?%s", q.Encode())
	body, err := c.get(ctx, endpoint)
	if err != nil {
		return 0, err
	}

	var resp okxResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		return 0, err
	}
	if resp.Code != "0" {
		return 0, fmt.Errorf("okx code=%s msg=%s", resp.Code, resp.Msg)
	}

	var data []struct {
		OI string `json:"oi"`
		TS string `json:"ts"`
	}
	if err := json.Unmarshal(resp.Data, &data); err != nil {
		return 0, err
	}
	if len(data) < 2 {
		return 0, errors.New("insufficient oi data")
	}

	type point struct {
		ts int64
		v  float64
	}
	pts := make([]point, 0, len(data))
	for _, item := range data {
		ts, err := strconv.ParseInt(item.TS, 10, 64)
		if err != nil {
			continue
		}
		v, err := strconv.ParseFloat(item.OI, 64)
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

func (c *OKXClient) get(ctx context.Context, endpointPath string) ([]byte, error) {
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

func (c *OKXClient) singleGet(ctx context.Context, fullURL string) ([]byte, error) {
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

func convertSymbol(symbol string) string {
	symbol = strings.ToUpper(strings.TrimSpace(symbol))
	if strings.HasSuffix(symbol, "USDT") {
		base := strings.TrimSuffix(symbol, "USDT")
		return base + "-USDT-SWAP"
	}
	return symbol + "-SWAP"
}

func okxBarDuration(bar string) (time.Duration, error) {
	switch bar {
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
	case "1H":
		return time.Hour, nil
	case "2H":
		return 2 * time.Hour, nil
	case "4H":
		return 4 * time.Hour, nil
	case "6H":
		return 6 * time.Hour, nil
	case "12H":
		return 12 * time.Hour, nil
	case "1D":
		return 24 * time.Hour, nil
	case "1W":
		return 7 * 24 * time.Hour, nil
	default:
		return 0, fmt.Errorf("unsupported bar: %s", bar)
	}
}
