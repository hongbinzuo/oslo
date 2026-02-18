package main

import (
	"context"
	"encoding/json"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"oslo/internal/app"
	"oslo/internal/engine"
	"oslo/internal/exchange"
	"oslo/internal/model"
)

func main() {
	logger := log.New(os.Stdout, "[oslo] ", log.LstdFlags)

	port := getenv("PORT", "8080")
	webDir := getenv("WEB_DIR", "web")
	dataDir := getenv("DATA_DIR", "data/runtime")
	profilePath := getenv("STYLE_PROFILE_PATH", "outputs/osho_system/style_profile.json")
	binanceURLs := parseURLs(getenv("BINANCE_BASE_URLS", "https://fapi.binance.com,https://dapi.binance.com"))
	symbols := parseSymbols(getenv("SYMBOLS", "BTCUSDT,ETHUSDT"))
	intervalMins := getenvInt("INTERVAL_MINUTES", 15)
	httpTimeoutSec := getenvInt("HTTP_TIMEOUT_SECONDS", 10)
	cycleTimeoutSec := getenvInt("CYCLE_TIMEOUT_SECONDS", 75)
	scalpIntervalMins := getenvInt("SCALP_INTERVAL_MINUTES", 3)
	statusIntervalSec := getenvInt("STATUS_INTERVAL_SECONDS", 60)
	scalpMinReasons := getenvInt("SCALP_MIN_REASONS", 2)
	scalpHourlyLimit := getenvInt("SCALP_MAX_PER_SYMBOL_PER_HOUR", 1)
	scalpSLCooldownMins := getenvInt("SCALP_SL_COOLDOWN_MINUTES", 25)
	scalpEnabled := getenv("SCALP_ENABLED", "true") == "true"
	timezoneName := getenv("SIGNAL_TIMEZONE", "Asia/Shanghai")
	timezoneLoc := loadLocation(timezoneName, logger)
	timezoneName = timezoneLoc.String()

	profile := loadProfile(profilePath, logger)
	eng := engine.NewCloneEngine(profile)

	var scalpEng *engine.ScalpEngine
	if scalpEnabled {
		scalpEng = engine.NewScalpEngine(profile, scalpMinReasons)
		logger.Printf("scalp engine enabled (interval=%dm min_reasons=%d)", scalpIntervalMins, scalpMinReasons)
	}

	timeout := time.Duration(httpTimeoutSec) * time.Second
	binanceClient := exchange.NewBinanceClient(binanceURLs, timeout)
	gateClient := exchange.NewGateClient(timeout)

	clients := []exchange.MarketDataClient{gateClient, binanceClient}
	names := []string{"Gate.io", "Binance"}
	ex := exchange.NewMultiExchangeClient(clients, names, logger)

	logger.Printf("multi-exchange mode: %v", names)
	svc := app.NewService(app.ServiceConfig{
		Symbols:               symbols,
		Interval:              time.Duration(intervalMins) * time.Minute,
		ScalpInterval:         time.Duration(scalpIntervalMins) * time.Minute,
		StatusInterval:        time.Duration(statusIntervalSec) * time.Second,
		DataDir:               dataDir,
		HistoryLimit:          500,
		CycleTimeout:          time.Duration(cycleTimeoutSec) * time.Second,
		TimeLocation:          timezoneLoc,
		TimezoneName:          timezoneName,
		ScalpPerSymbolPerHour: scalpHourlyLimit,
		ScalpSLCooldown:       time.Duration(scalpSLCooldownMins) * time.Minute,
	}, ex, eng, scalpEng, logger)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	svc.Start(ctx)

	handler := app.NewHTTPHandler(svc, webDir)
	httpServer := &http.Server{
		Addr:              ":" + port,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
	}

	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		_ = httpServer.Shutdown(shutdownCtx)
	}()

	logger.Printf("server started on http://127.0.0.1:%s (symbols=%v)", port, symbols)
	if err := httpServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		logger.Fatalf("server error: %v", err)
	}
}

func loadProfile(path string, logger *log.Logger) model.StyleProfile {
	defaultProfile := model.StyleProfile{
		Version:           "v1",
		SampleSize:        0,
		ShortBias:         0.5,
		SLRatio:           0.3,
		TargetRatio:       0.3,
		PreferredLeverage: 20,
		PreferredRiskPct:  7,
		DefaultRR:         2,
		DirectionCount:    map[string]int{"LONG": 0, "SHORT": 0, "BOTH": 0},
	}

	raw, err := os.ReadFile(path)
	if err != nil {
		logger.Printf("profile not found (%s), using defaults", path)
		return defaultProfile
	}
	var profile model.StyleProfile
	if err := json.Unmarshal(raw, &profile); err != nil {
		logger.Printf("profile parse error (%s), using defaults: %v", path, err)
		return defaultProfile
	}
	if profile.DirectionCount == nil {
		profile.DirectionCount = map[string]int{"LONG": 0, "SHORT": 0, "BOTH": 0}
	}
	if profile.PreferredLeverage <= 0 {
		profile.PreferredLeverage = defaultProfile.PreferredLeverage
	}
	if profile.PreferredRiskPct <= 0 {
		profile.PreferredRiskPct = defaultProfile.PreferredRiskPct
	}
	if profile.DefaultRR <= 0 {
		profile.DefaultRR = defaultProfile.DefaultRR
	}
	return profile
}

func parseSymbols(v string) []string {
	parts := strings.Split(v, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		s := strings.ToUpper(strings.TrimSpace(p))
		if s != "" {
			out = append(out, s)
		}
	}
	if len(out) == 0 {
		return []string{"BTCUSDT", "ETHUSDT"}
	}
	return out
}

func parseURLs(v string) []string {
	parts := strings.Split(v, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		s := strings.TrimSpace(p)
		if s != "" {
			out = append(out, s)
		}
	}
	return out
}

func getenv(k, fallback string) string {
	v := strings.TrimSpace(os.Getenv(k))
	if v == "" {
		return fallback
	}
	return v
}

func getenvInt(k string, fallback int) int {
	v := strings.TrimSpace(os.Getenv(k))
	if v == "" {
		return fallback
	}
	n, err := strconv.Atoi(v)
	if err != nil || n <= 0 {
		return fallback
	}
	return n
}

func loadLocation(name string, logger *log.Logger) *time.Location {
	loc, err := time.LoadLocation(name)
	if err == nil {
		return loc
	}
	logger.Printf("invalid timezone %q, fallback UTC: %v", name, err)
	return time.UTC
}
