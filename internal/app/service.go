package app

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"oslo/internal/engine"
	"oslo/internal/exchange"
	"oslo/internal/model"
)

type ServiceConfig struct {
	Symbols               []string
	Interval              time.Duration
	ScalpInterval         time.Duration
	StatusInterval        time.Duration
	ScalpPerSymbolPerHour int
	ScalpSLCooldown       time.Duration
	DataDir               string
	HistoryLimit          int
	CycleTimeout          time.Duration
	TimeLocation          *time.Location
	TimezoneName          string
}

type MarketDataClient interface {
	BuildFeature(ctx context.Context, symbol string, now time.Time) (model.FeatureSnapshot, error)
	FetchKlines(ctx context.Context, symbol string, interval string, limit int) ([]exchange.Candle, error)
}

type Snapshot struct {
	StartedAt    time.Time               `json:"started_at"`
	LastRunAt    time.Time               `json:"last_run_at"`
	NextRunAt    time.Time               `json:"next_run_at"`
	LastError    string                  `json:"last_error"`
	CycleCount   int                     `json:"cycle_count"`
	DedupedCount int                     `json:"deduped_count"`
	Features     []model.FeatureSnapshot `json:"features"`
	Signals      []model.Signal          `json:"signals"`
	History      []model.Signal          `json:"history"`
	Profile      model.StyleProfile      `json:"profile"`
	Timezone     string                  `json:"timezone"`
}

type Service struct {
	cfg         ServiceConfig
	exchange    MarketDataClient
	engine      *engine.CloneEngine
	scalpEngine *engine.ScalpEngine
	logger      *log.Logger

	mu       sync.RWMutex
	statusMu sync.Mutex

	startedAt    time.Time
	lastRunAt    time.Time
	nextRunAt    time.Time
	lastError    string
	cycleCount   int
	dedupedCount int

	features map[string]model.FeatureSnapshot
	signals  map[string]model.Signal
	history  []model.Signal
	loc      *time.Location
	timezone string
}

func NewService(cfg ServiceConfig, ex MarketDataClient, eng *engine.CloneEngine, scalpEng *engine.ScalpEngine, logger *log.Logger) *Service {
	if cfg.Interval <= 0 {
		cfg.Interval = 5 * time.Minute
	}
	if cfg.HistoryLimit <= 0 {
		cfg.HistoryLimit = 300
	}
	if cfg.CycleTimeout <= 0 {
		cfg.CycleTimeout = 75 * time.Second
	}
	if cfg.ScalpInterval <= 0 {
		cfg.ScalpInterval = 3 * time.Minute
	}
	if cfg.StatusInterval <= 0 {
		cfg.StatusInterval = time.Minute
	}
	if cfg.ScalpPerSymbolPerHour <= 0 {
		cfg.ScalpPerSymbolPerHour = 1
	}
	if cfg.ScalpSLCooldown <= 0 {
		cfg.ScalpSLCooldown = 25 * time.Minute
	}
	if cfg.TimeLocation == nil {
		cfg.TimeLocation = time.UTC
	}
	if strings.TrimSpace(cfg.TimezoneName) == "" {
		cfg.TimezoneName = cfg.TimeLocation.String()
	}
	if logger == nil {
		logger = log.New(os.Stdout, "", log.LstdFlags)
	}
	s := &Service{
		cfg:         cfg,
		exchange:    ex,
		engine:      eng,
		scalpEngine: scalpEng,
		logger:      logger,
		startedAt:   time.Now().UTC(),
		features:    make(map[string]model.FeatureSnapshot),
		signals:     make(map[string]model.Signal),
		history:     make([]model.Signal, 0, cfg.HistoryLimit),
		loc:         cfg.TimeLocation,
		timezone:    cfg.TimezoneName,
	}
	s.loadHistory()
	bootCtx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	if changed, err := s.refreshSignalStatuses(bootCtx, false); err != nil {
		s.logger.Printf("initial status backfill failed: %v", err)
	} else if changed {
		if err := s.persistHistory(); err != nil {
			s.logger.Printf("initial status persist failed: %v", err)
		} else {
			s.logger.Printf("historical signal status backfill applied")
		}
	}
	return s
}

func (s *Service) Start(ctx context.Context) {
	go s.loop(ctx)
	go s.loopStatus(ctx)
	if s.scalpEngine != nil {
		go s.loopScalp(ctx)
	}
}

func (s *Service) loop(ctx context.Context) {
	for {
		s.runCycle(ctx)
		next := engine.NextRunTime(time.Now().UTC(), s.cfg.Interval)
		s.mu.Lock()
		s.nextRunAt = next
		s.mu.Unlock()

		wait := time.Until(next)
		if wait < 0 {
			wait = 5 * time.Second
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

func (s *Service) loopStatus(ctx context.Context) {
	for {
		s.runStatusCycle(ctx)

		timer := time.NewTimer(s.cfg.StatusInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

func (s *Service) runCycle(ctx context.Context) {
	cycleCtx, cancel := context.WithTimeout(ctx, s.cfg.CycleTimeout)
	defer cancel()

	now := time.Now().UTC()
	localFeatures := make(map[string]model.FeatureSnapshot, len(s.cfg.Symbols))
	newSignals := make([]model.Signal, 0, len(s.cfg.Symbols))
	cycleErrors := make([]string, 0)
	dedupedInCycle := 0

	type fetchResult struct {
		symbol  string
		feature model.FeatureSnapshot
		signal  *model.Signal
		err     error
		deduped bool
	}
	results := make(chan fetchResult, len(s.cfg.Symbols))
	var wg sync.WaitGroup

	for _, symbol := range s.cfg.Symbols {
		wg.Add(1)
		go func(sym string) {
			defer wg.Done()

			feature, err := s.exchange.BuildFeature(cycleCtx, sym, now)
			if err != nil {
				results <- fetchResult{symbol: sym, err: err}
				return
			}
			signal := s.engine.Generate(feature)
			if signal != nil && s.isDuplicate(*signal) {
				results <- fetchResult{symbol: sym, feature: feature, deduped: true}
				return
			}
			results <- fetchResult{symbol: sym, feature: feature, signal: signal}
		}(symbol)
	}
	wg.Wait()
	close(results)

	for res := range results {
		if res.err != nil {
			cycleErrors = append(cycleErrors, fmt.Sprintf("%s: %v", res.symbol, res.err))
			continue
		}
		localFeatures[res.symbol] = res.feature
		if res.deduped {
			dedupedInCycle++
			continue
		}
		if res.signal != nil {
			newSignals = append(newSignals, *res.signal)
		}
	}

	s.mu.Lock()
	s.lastRunAt = now
	s.cycleCount++
	s.dedupedCount += dedupedInCycle
	for k, v := range localFeatures {
		s.features[k] = v
	}
	for _, sig := range newSignals {
		s.signals[sig.Symbol] = sig
		s.history = append(s.history, sig)
	}
	if len(s.history) > s.cfg.HistoryLimit {
		s.history = s.history[len(s.history)-s.cfg.HistoryLimit:]
	}
	if len(cycleErrors) > 0 {
		s.lastError = strings.Join(cycleErrors, " | ")
	} else {
		s.lastError = ""
	}
	s.mu.Unlock()

	for _, feature := range localFeatures {
		_ = s.appendJSONL(filepath.Join(s.cfg.DataDir, "features.jsonl"), feature)
	}

	statusChanged, err := s.refreshSignalStatuses(cycleCtx, false)
	if err != nil {
		s.logger.Printf("status refresh failed: %v", err)
	}
	if len(newSignals) > 0 || statusChanged {
		if err := s.persistHistory(); err != nil {
			s.logger.Printf("persist signal history failed: %v", err)
		}
	}

	if len(cycleErrors) > 0 {
		s.logger.Printf("cycle finished with warnings: %s", strings.Join(cycleErrors, " | "))
	} else {
		s.logger.Printf("cycle finished: features=%d new_signals=%d", len(localFeatures), len(newSignals))
	}
}

func (s *Service) loopScalp(ctx context.Context) {
	for {
		s.runScalpCycle(ctx)
		next := engine.NextRunTime(time.Now().UTC(), s.cfg.ScalpInterval)
		wait := time.Until(next)
		if wait < 0 {
			wait = 3 * time.Second
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

func (s *Service) runScalpCycle(ctx context.Context) {
	cycleCtx, cancel := context.WithTimeout(ctx, s.cfg.CycleTimeout)
	defer cancel()

	now := time.Now().UTC()
	var newSignals []model.Signal
	dedupedInCycle := 0

	type result struct {
		symbol  string
		feature model.FeatureSnapshot
		signal  *model.Signal
		err     error
		deduped bool
	}
	ch := make(chan result, len(s.cfg.Symbols))
	var wg sync.WaitGroup

	for _, sym := range s.cfg.Symbols {
		wg.Add(1)
		go func(symbol string) {
			defer wg.Done()
			feat, err := s.exchange.BuildFeature(cycleCtx, symbol, now)
			if err != nil {
				ch <- result{symbol: symbol, err: err}
				return
			}
			sig := s.scalpEngine.Generate(feat)
			if sig != nil && s.isDuplicate(*sig) {
				ch <- result{symbol: symbol, feature: feat, deduped: true}
				return
			}
			ch <- result{symbol: symbol, feature: feat, signal: sig}
		}(sym)
	}
	wg.Wait()
	close(ch)

	for res := range ch {
		if res.err != nil || res.deduped {
			if res.deduped {
				dedupedInCycle++
			}
			continue
		}
		if res.signal != nil {
			if !s.allowScalpSignal(*res.signal) {
				continue
			}
			newSignals = append(newSignals, *res.signal)
		}
	}

	s.mu.Lock()
	s.dedupedCount += dedupedInCycle
	for _, sig := range newSignals {
		s.signals[sig.Symbol+"_scalp"] = sig
		s.history = append(s.history, sig)
	}
	if len(s.history) > s.cfg.HistoryLimit {
		s.history = s.history[len(s.history)-s.cfg.HistoryLimit:]
	}
	s.mu.Unlock()

	statusChanged, err := s.refreshSignalStatuses(cycleCtx, false)
	if err != nil {
		s.logger.Printf("status refresh failed (scalp): %v", err)
	}
	if len(newSignals) > 0 || statusChanged {
		if err := s.persistHistory(); err != nil {
			s.logger.Printf("persist signal history failed (scalp): %v", err)
		}
	}
	if len(newSignals) > 0 {
		s.logger.Printf("scalp cycle: new_signals=%d", len(newSignals))
	}
}

func (s *Service) runStatusCycle(ctx context.Context) {
	statusCtx, cancel := context.WithTimeout(ctx, minDuration(s.cfg.CycleTimeout, 35*time.Second))
	defer cancel()

	changed, err := s.refreshSignalStatuses(statusCtx, false)
	if err != nil {
		s.logger.Printf("status cycle failed: %v", err)
		return
	}
	if !changed {
		return
	}
	if err := s.persistHistory(); err != nil {
		s.logger.Printf("status cycle persist failed: %v", err)
	}
}

func (s *Service) signalKey(sig model.Signal) string {
	if sig.Mode == "scalp" {
		return sig.Symbol + "_scalp"
	}
	return sig.Symbol
}

func (s *Service) allowScalpSignal(next model.Signal) bool {
	if next.Mode != "scalp" {
		return true
	}

	s.mu.RLock()
	defer s.mu.RUnlock()

	oneHourAgo := next.GeneratedAt.Add(-time.Hour)
	recentCount := 0
	for i := len(s.history) - 1; i >= 0; i-- {
		prev := s.history[i]
		if prev.Mode != "scalp" || prev.Symbol != next.Symbol {
			continue
		}
		if prev.GeneratedAt.After(next.GeneratedAt) {
			continue
		}
		if prev.GeneratedAt.Before(oneHourAgo) {
			break
		}
		recentCount++
	}
	if recentCount >= s.cfg.ScalpPerSymbolPerHour {
		return false
	}

	cooldownStart := next.GeneratedAt.Add(-s.cfg.ScalpSLCooldown)
	for i := len(s.history) - 1; i >= 0; i-- {
		prev := s.history[i]
		if prev.Mode != "scalp" || prev.Symbol != next.Symbol || prev.Status != "SL" {
			continue
		}

		refTime := prev.ClosedAt
		if refTime.IsZero() {
			refTime = prev.GeneratedAt
		}
		if refTime.After(next.GeneratedAt) {
			continue
		}
		if refTime.Before(cooldownStart) {
			break
		}
		return false
	}
	return true
}

func (s *Service) isDuplicate(next model.Signal) bool {
	key := s.signalKey(next)
	s.mu.RLock()
	prev, ok := s.signals[key]
	s.mu.RUnlock()
	if !ok {
		return false
	}
	if prev.Direction != next.Direction {
		return false
	}
	// Different modes are never duplicates of each other
	if prev.Mode != next.Mode {
		return false
	}
	if prev.CandleOpen.Equal(next.CandleOpen) {
		return true
	}
	entryGap := relDiff(prev.Entry, next.Entry)
	slGap := relDiff(prev.StopLoss, next.StopLoss)
	tpGap := relDiff(prev.Target1, next.Target1)
	if entryGap < 0.0015 && slGap < 0.002 && tpGap < 0.003 {
		return true
	}
	// Scalp signals use shorter dedup window
	dedupWindow := 10 * time.Minute
	if next.Mode == "scalp" {
		dedupWindow = 3 * time.Minute
	}
	if next.GeneratedAt.Sub(prev.GeneratedAt) <= dedupWindow && entryGap < 0.003 {
		return true
	}
	return false
}

func relDiff(a, b float64) float64 {
	base := math.Max(math.Abs(a), 1)
	return math.Abs(a-b) / base
}

func (s *Service) appendJSONL(path string, v interface{}) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	_, err = f.Write(append(b, '\n'))
	return err
}

func (s *Service) loadHistory() {
	path := filepath.Join(s.cfg.DataDir, "signals.jsonl")
	raw, err := os.ReadFile(path)
	if err != nil {
		s.logger.Printf("no history to load: %v", err)
		return
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var sig model.Signal
		if err := json.Unmarshal([]byte(line), &sig); err != nil {
			continue
		}
		if sig.Mode == "" {
			sig.Mode = "swing"
		}
		s.history = append(s.history, sig)
		s.signals[s.signalKey(sig)] = sig
	}
	if len(s.history) > s.cfg.HistoryLimit {
		s.history = s.history[len(s.history)-s.cfg.HistoryLimit:]
	}
	s.logger.Printf("loaded %d historical signals", len(s.history))
}

func (s *Service) refreshSignalStatuses(ctx context.Context, persist bool) (bool, error) {
	s.statusMu.Lock()
	defer s.statusMu.Unlock()

	type openSig struct {
		idx    int
		symbol string
		since  time.Time
	}

	s.mu.RLock()
	open := make([]openSig, 0, len(s.history))
	for i := range s.history {
		sig := &s.history[i]
		if sig.Status == "TP" || sig.Status == "SL" {
			continue
		}
		open = append(open, openSig{idx: i, symbol: sig.Symbol, since: sig.GeneratedAt.UTC()})
	}
	s.mu.RUnlock()

	if len(open) == 0 {
		return false, nil
	}

	now := time.Now().UTC()
	symbols := make(map[string]time.Time, len(open))
	for _, o := range open {
		if prev, ok := symbols[o.symbol]; !ok || o.since.Before(prev) {
			symbols[o.symbol] = o.since
		}
	}

	klines := make(map[string][]exchange.Candle, len(symbols))
	for sym, since := range symbols {
		limit := replayKlineLimit(now, since)
		candles, err := s.exchange.FetchKlines(ctx, sym, "5m", limit)
		if err != nil {
			s.logger.Printf("kline replay fetch failed for %s: %v", sym, err)
			continue
		}
		klines[sym] = candles
	}

	changed := false
	s.mu.Lock()
	for _, o := range open {
		sig := &s.history[o.idx]
		if sig.Status == "TP" || sig.Status == "SL" {
			continue
		}
		beforeStatus := sig.Status
		beforeClosePrice := sig.ClosePrice
		beforeClosedAt := sig.ClosedAt

		candles, ok := klines[sig.Symbol]
		if !ok {
			sig.Status = "OPEN"
			sig.ClosePrice = 0
			sig.ClosedAt = time.Time{}
		} else {
			s.replayCandles(sig, candles)
		}

		if sig.Status != beforeStatus || sig.ClosePrice != beforeClosePrice || !sig.ClosedAt.Equal(beforeClosedAt) {
			changed = true
		}
		s.syncLatestSignalLocked(*sig)
	}
	s.mu.Unlock()

	if changed && persist {
		if err := s.persistHistory(); err != nil {
			return changed, err
		}
	}
	return changed, nil
}

func (s *Service) replayCandles(sig *model.Signal, candles []exchange.Candle) {
	for _, c := range candles {
		if c.CloseTime.Before(sig.GeneratedAt) {
			continue
		}
		if sig.Direction == "LONG" {
			if c.Low <= sig.StopLoss {
				sig.Status = "SL"
				sig.ClosePrice = sig.StopLoss
				sig.ClosedAt = c.CloseTime
				return
			}
			if c.High >= sig.Target1 {
				sig.Status = "TP"
				sig.ClosePrice = sig.Target1
				sig.ClosedAt = c.CloseTime
				return
			}
		} else {
			if c.High >= sig.StopLoss {
				sig.Status = "SL"
				sig.ClosePrice = sig.StopLoss
				sig.ClosedAt = c.CloseTime
				return
			}
			if c.Low <= sig.Target1 {
				sig.Status = "TP"
				sig.ClosePrice = sig.Target1
				sig.ClosedAt = c.CloseTime
				return
			}
		}
	}
	sig.Status = "OPEN"
	sig.ClosePrice = 0
	sig.ClosedAt = time.Time{}
}

func replayKlineLimit(now, since time.Time) int {
	const (
		minLimit = 200
		maxLimit = 1000
	)
	if since.IsZero() || since.After(now) {
		return minLimit
	}
	need := int(now.Sub(since)/(5*time.Minute)) + 12
	if need < minLimit {
		return minLimit
	}
	if need > maxLimit {
		return maxLimit
	}
	return need
}

func minDuration(a, b time.Duration) time.Duration {
	if a <= 0 {
		return b
	}
	if b <= 0 {
		return a
	}
	if a < b {
		return a
	}
	return b
}

func (s *Service) syncLatestSignalLocked(sig model.Signal) {
	key := s.signalKey(sig)
	current, ok := s.signals[key]
	if !ok {
		return
	}
	if current.GeneratedAt.Equal(sig.GeneratedAt) && current.Mode == sig.Mode && current.Symbol == sig.Symbol {
		current.Status = sig.Status
		current.ClosePrice = sig.ClosePrice
		current.ClosedAt = sig.ClosedAt
		s.signals[key] = current
	}
}

func (s *Service) persistHistory() error {
	s.mu.RLock()
	history := make([]model.Signal, len(s.history))
	copy(history, s.history)
	s.mu.RUnlock()

	path := filepath.Join(s.cfg.DataDir, "signals.jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}

	tmpPath := path + ".tmp"
	f, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	enc := json.NewEncoder(f)
	for _, sig := range history {
		if err := enc.Encode(sig); err != nil {
			_ = f.Close()
			_ = os.Remove(tmpPath)
			return err
		}
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		_ = os.Remove(tmpPath)
		return err
	}
	return os.Rename(tmpPath, path)
}

func (s *Service) Snapshot() Snapshot {
	s.mu.RLock()
	defer s.mu.RUnlock()

	features := make([]model.FeatureSnapshot, 0, len(s.features))
	for _, f := range s.features {
		features = append(features, f)
	}
	sort.Slice(features, func(i, j int) bool { return features[i].Symbol < features[j].Symbol })

	signals := make([]model.Signal, 0, len(s.signals))
	for _, sig := range s.signals {
		signals = append(signals, sig)
	}
	sort.Slice(signals, func(i, j int) bool { return signals[i].Symbol < signals[j].Symbol })

	history := make([]model.Signal, len(s.history))
	copy(history, s.history)
	if len(history) > 120 {
		history = history[len(history)-120:]
	}

	return Snapshot{
		StartedAt:    s.startedAt,
		LastRunAt:    s.lastRunAt,
		NextRunAt:    s.nextRunAt,
		LastError:    s.lastError,
		CycleCount:   s.cycleCount,
		DedupedCount: s.dedupedCount,
		Features:     features,
		Signals:      signals,
		History:      history,
		Profile:      s.engine.Profile(),
		Timezone:     s.timezone,
	}
}
