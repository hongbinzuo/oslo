@echo off
set PORT=8080
set SYMBOLS=BTCUSDT,ETHUSDT
set INTERVAL_MINUTES=15
set BYBIT_BASE_URLS=https://api.bybit.com,https://api.bytick.com
set HTTP_TIMEOUT_SECONDS=10
set CYCLE_TIMEOUT_SECONDS=75
go run ./cmd/oslo-signal
