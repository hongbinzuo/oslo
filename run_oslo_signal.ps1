$env:PORT = "8080"
$env:SYMBOLS = "BTCUSDT,ETHUSDT"
$env:INTERVAL_MINUTES = "15"
$env:BYBIT_BASE_URLS = "https://api.bybit.com,https://api.bytick.com"
$env:HTTP_TIMEOUT_SECONDS = "10"
$env:CYCLE_TIMEOUT_SECONDS = "75"
go run ./cmd/oslo-signal
