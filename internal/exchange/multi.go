package exchange

import (
	"context"
	"fmt"
	"log"
	"sync"
	"time"

	"oslo/internal/model"
)

type MultiExchangeClient struct {
	clients       []MarketDataClient
	clientNames   []string
	currentIndex  int
	failureCounts []int
	mu            sync.RWMutex
	logger        *log.Logger
}

type MarketDataClient interface {
	BuildFeature(ctx context.Context, symbol string, now time.Time) (model.FeatureSnapshot, error)
	FetchKlines(ctx context.Context, symbol string, interval string, limit int) ([]Candle, error)
}

func NewMultiExchangeClient(clients []MarketDataClient, names []string, logger *log.Logger) *MultiExchangeClient {
	if len(clients) == 0 {
		panic("at least one exchange client required")
	}
	if len(names) != len(clients) {
		panic("clients and names length mismatch")
	}
	return &MultiExchangeClient{
		clients:       clients,
		clientNames:   names,
		currentIndex:  0,
		failureCounts: make([]int, len(clients)),
		logger:        logger,
	}
}

func (m *MultiExchangeClient) BuildFeature(ctx context.Context, symbol string, now time.Time) (model.FeatureSnapshot, error) {
	m.mu.RLock()
	startIndex := m.currentIndex
	m.mu.RUnlock()

	var lastErr error
	for attempt := 0; attempt < len(m.clients); attempt++ {
		idx := (startIndex + attempt) % len(m.clients)
		client := m.clients[idx]
		name := m.clientNames[idx]

		feature, err := client.BuildFeature(ctx, symbol, now)
		if err == nil {
			m.mu.Lock()
			m.failureCounts[idx] = 0
			if idx != m.currentIndex {
				m.logger.Printf("switched to exchange: %s", name)
				m.currentIndex = idx
			}
			m.mu.Unlock()
			return feature, nil
		}

		lastErr = err
		m.mu.Lock()
		m.failureCounts[idx]++
		failCount := m.failureCounts[idx]
		m.mu.Unlock()

		m.logger.Printf("exchange %s failed (count=%d): %v", name, failCount, err)

		if m.shouldSwitchExchange(idx) {
			m.mu.Lock()
			nextIdx := (idx + 1) % len(m.clients)
			m.currentIndex = nextIdx
			m.logger.Printf("auto-switching to exchange: %s", m.clientNames[nextIdx])
			m.mu.Unlock()
		}
	}

	return model.FeatureSnapshot{}, fmt.Errorf("all exchanges failed, last error: %w", lastErr)
}

func (m *MultiExchangeClient) shouldSwitchExchange(idx int) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.failureCounts[idx] >= 3
}

func (m *MultiExchangeClient) FetchKlines(ctx context.Context, symbol string, interval string, limit int) ([]Candle, error) {
	m.mu.RLock()
	idx := m.currentIndex
	m.mu.RUnlock()
	return m.clients[idx].FetchKlines(ctx, symbol, interval, limit)
}

func (m *MultiExchangeClient) GetCurrentExchange() string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.clientNames[m.currentIndex]
}

func (m *MultiExchangeClient) GetStats() map[string]int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	stats := make(map[string]int)
	for i, name := range m.clientNames {
		stats[name] = m.failureCounts[i]
	}
	return stats
}
