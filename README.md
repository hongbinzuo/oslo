# OSLO Local Signal System (Go + Web)

本项目现在是一个本地 Go 系统：
- 接 Binance + Gate.io 实时数据（多交易所自动切换）
- 每 15 分钟自动计算 BTC/ETH 信号
- 自动去重（避免重复信号持续刷屏）
- Web 页面实时查看信号和特征

## 1) 先安装 Go（Windows 原生）

推荐安装 Go 1.22+。
安装后在 PowerShell 验证：

```powershell
go version
```

## 2) 运行

在项目根目录执行：

```powershell
go run ./cmd/oslo-signal
```

默认访问：

- `http://127.0.0.1:8080`

## 3) 可配置环境变量

- `PORT`：默认 `8080`
- `SYMBOLS`：默认 `BTCUSDT,ETHUSDT`
- `INTERVAL_MINUTES`：默认 `15`
- `BINANCE_BASE_URLS`：默认 `https://fapi.binance.com,https://dapi.binance.com`
- `HTTP_TIMEOUT_SECONDS`：默认 `10`（单次HTTP超时）
- `CYCLE_TIMEOUT_SECONDS`：默认 `75`（单轮15分钟任务总超时）
- `SIGNAL_TIMEZONE`：默认 `Asia/Shanghai`（前端时间展示时区）
- `STATUS_INTERVAL_SECONDS`：默认 `60`（止盈止损状态刷新频率）
- `SCALP_MIN_REASONS`：默认 `2`（scalp 至少满足多少触发理由）
- `SCALP_MAX_PER_SYMBOL_PER_HOUR`：默认 `1`（每个标的一小时最多多少条 scalp）
- `SCALP_SL_COOLDOWN_MINUTES`：默认 `25`（同标的 scalp 止损后冷却时间）
- `STYLE_PROFILE_PATH`：默认 `outputs/osho_system/style_profile.json`
- `DATA_DIR`：默认 `data/runtime`
- `WEB_DIR`：默认 `web`

PowerShell 示例：

```powershell
$env:PORT="8080"
$env:SYMBOLS="BTCUSDT,ETHUSDT"
$env:INTERVAL_MINUTES="15"
go run ./cmd/oslo-signal
```

## 4) 去重规则（已实现）

对同一标的，如果新信号满足以下条件之一则不重复推送：
- 同方向且同一根 K 线 (`CandleOpen` 相同)
- 同方向且 `Entry/SL/TP` 变化极小（近似同信号）
- 10 分钟内方向相同且 entry 差异很小

去重计数可在 Web 端 `Deduped` 指标看到。

## 5) API

- `GET /healthz`
- `GET /api/state`：完整运行状态、最新特征、最新信号、历史信号
- `GET /api/signals`：信号列表和历史

## 6) 数据落盘

运行后会持续写入：
- `data/runtime/features.jsonl`
- `data/runtime/signals.jsonl`

## 7) 说明

- 当前策略为“风格克隆规则引擎”，不依赖重型机器学习库。
- 已实现多交易所自动切换机制（Binance 主力 + Gate.io 备选）。
- 当主交易所连续失败 3 次时，自动切换到备用交易所。
- 可在后续版本再接入实盘下单、风控熔断、K 线级回测。
