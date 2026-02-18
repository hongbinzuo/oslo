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

type GateClient struct {
	baseURL    string
	httpClient *http.Client
}

func NewGateClient(timeout time.Duration) *GateClient {
	return &GateClient{
		baseURL: "https://api.gateio.ws",
		httpClient: &http.Client{
			Timeout: timeout,
		},
	}
}

func (c *GateClient) BuildFeature(ctx context.Context, symbol string, now time.Time) (model.FeatureSnapshot, error) {
	contract := convertToGateContract(symbol)

	candles5m, err := c.fetchKlines(ctx, contract, "5m", 200)
	if err != nil {
		return model.FeatureSnapshot{}, fmt.Errorf("fetch 5m klines: %w", err)
	}
	candles15m, err := c.fetchKlines(ctx, contract, "15m", 200)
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

	weeklyOpen, err := c.fetchLatestOpen(ctx, contract, "1w", now)
	if err != nil {
		weeklyOpen = latest5m.Open
	}
	yearlyOpen, err := c.fetchYearlyOpen(ctx, contract, now.UTC().Year(), now)
	if err != nil {
		yearlyOpen = weeklyOpen
	}

	oiChange := 0.0
	funding, err := c.fetchFundingRate(ctx, contract)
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

func (c *GateClient) FetchKlines(ctx context.Context, symbol string, interval string, limit int) ([]Candle, error) {
	return c.fetchKlines(ctx, convertToGateContract(symbol), interval, limit)
}

func (c *GateClient) fetchKlines(ctx context.Context, contract, interval string, limit int) ([]Candle, error) {
	q := url.Values{}
	q.Set("contract", contract)
	q.Set("interval", interval)
	q.Set("limit", strconv.Itoa(limit))

	endpoint := fmt.Sprintf("/api/v4/futures/usdt/candlesticks?%s", q.Encode())
	body, err := c.get(ctx, endpoint)
	if err != nil {
		return nil, err
	}

	var data []struct {
		T int64  `json:"t"`
		O string `json:"o"`
		H string `json:"h"`
		L string `json:"l"`
		C string `json:"c"`
	}
	if err := json.Unmarshal(body, &data); err != nil {
		return nil, fmt.Errorf("decode klines: %w", err)
	}

	candles := make([]Candle, 0, len(data))
	intervalDur, err := gateIntervalDuration(interval)
	if err != nil {
		return nil, err
	}

	for _, row := range data {
		ts := row.T
		open, _ := strconv.ParseFloat(row.O, 64)
		high, _ := strconv.ParseFloat(row.H, 64)
		low, _ := strconv.ParseFloat(row.L, 64)
		closePrice, _ := strconv.ParseFloat(row.C, 64)

		openTime := time.Unix(ts, 0).UTC()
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

func (c *GateClient) fetchLatestOpen(ctx context.Context, contract, interval string, now time.Time) (float64, error) {
	candles, err := c.fetchKlines(ctx, contract, interval, 10)
	if err != nil {
		return 0, err
	}
	latest, ok := latestClosed(candles, now)
	if !ok {
		return 0, errors.New("no closed interval candle")
	}
	return latest.Open, nil
}

func (c *GateClient) fetchYearlyOpen(ctx context.Context, contract string, year int, now time.Time) (float64, error) {
	candles, err := c.fetchKlines(ctx, contract, "1d", 420)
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

func (c *GateClient) fetchFundingRate(ctx context.Context, contract string) (float64, error) {
	endpoint := fmt.Sprintf("/api/v4/futures/usdt/contracts/%s", contract)
	body, err := c.get(ctx, endpoint)
	if err != nil {
		return 0, err
	}

	var data struct {
		FundingRate string `json:"funding_rate"`
	}
	if err := json.Unmarshal(body, &data); err != nil {
		return 0, err
	}
	return strconv.ParseFloat(data.FundingRate, 64)
}

func (c *GateClient) get(ctx context.Context, endpointPath string) ([]byte, error) {
	fullURL := strings.TrimRight(c.baseURL, "/") + endpointPath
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

func convertToGateContract(symbol string) string {
	symbol = strings.ToUpper(strings.TrimSpace(symbol))
	if strings.HasSuffix(symbol, "USDT") {
		base := strings.TrimSuffix(symbol, "USDT")
		return base + "_USDT"
	}
	return symbol + "_USDT"
}

func gateIntervalDuration(interval string) (time.Duration, error) {
	switch interval {
	case "10s":
		return 10 * time.Second, nil
	case "1m":
		return time.Minute, nil
	case "5m":
		return 5 * time.Minute, nil
	case "15m":
		return 15 * time.Minute, nil
	case "30m":
		return 30 * time.Minute, nil
	case "1h":
		return time.Hour, nil
	case "4h":
		return 4 * time.Hour, nil
	case "8h":
		return 8 * time.Hour, nil
	case "1d":
		return 24 * time.Hour, nil
	case "7d", "1w":
		return 7 * 24 * time.Hour, nil
	default:
		return 0, fmt.Errorf("unsupported interval: %s", interval)
	}
}
