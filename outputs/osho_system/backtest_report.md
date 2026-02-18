# Osho Signal Clone Report

## Style Profile
- sample_size: 112
- short_bias: 0.7009
- sl_ratio: 0.1071
- target_ratio: 0.0982
- preferred_leverage: 50.0
- preferred_risk_pct: 8.5
- default_rr: 3.38

## Lightweight Backtest
- total_entries: 65
- resolved_entries: 62
- wins: 30
- losses: 32
- win_rate: 0.4839
- expectancy_r: 1.1194
- avg_hold_hours: 62.09

## Notes
- Backtest is text-outcome based (target done / SL triggered), not exchange-level tick fill simulation.
- Use this as a calibration layer, then validate on candle-level historical data before live deployment.
