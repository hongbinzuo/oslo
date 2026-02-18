#!/usr/bin/env python3
"""Build a Telegram-based signal cloning system for BTC/ETH.

This script provides two workflows:
1) build: parse Telegram HTML export, extract structured signals, build style profile,
   and run a lightweight text-outcome backtest.
2) generate: read live feature rows and emit cloned signals using profile-based rules.
"""

from __future__ import annotations

import argparse
import csv
import json
import math
import re
from dataclasses import asdict, dataclass
from datetime import datetime, timedelta
from html import unescape
from pathlib import Path
from statistics import median
from typing import Iterable, Optional


NUM_TOKEN = r"\$?\d+(?:,\d{3})*(?:\.\d+)?\s*[kKmMbBtT]?"
TIMESTAMP_FMT = "%d.%m.%Y %H:%M:%S UTC+08:00"

ASSET_PATTERNS = {
    "BTC": re.compile(r"\b\$?BTC\b|\bbitcoin\b", re.IGNORECASE),
    "ETH": re.compile(r"\b\$?ETH\b|\bethereum\b", re.IGNORECASE),
}

OUTCOME_WIN = re.compile(
    r"target\s*(done|hit|achieved)|whole\s*target\s*done|tp\s*hit|book(ed)?\s*profit|captured",
    re.IGNORECASE,
)
OUTCOME_LOSS = re.compile(
    r"sl\s*(got\s*)?(hit|triggered)|stopped\s*out|cut\s*trade\s*in\s*loss|loss",
    re.IGNORECASE,
)


@dataclass
class Message:
    timestamp: datetime
    text: str
    source_file: str


@dataclass
class SignalRow:
    timestamp: str
    asset: str
    direction: str
    action: str
    entry: Optional[float]
    entry_low: Optional[float]
    entry_high: Optional[float]
    stop_loss: Optional[float]
    target_1: Optional[float]
    target_2: Optional[float]
    leverage: Optional[float]
    fund_pct: Optional[float]
    has_sl: int
    has_target: int
    raw_text: str


def parse_numeric_token(token: str) -> Optional[float]:
    if not token:
        return None
    clean = token.strip().lower().replace("$", "").replace(",", "")
    m = re.match(r"^(\d+(?:\.\d+)?)([kmbt]?)$", clean)
    if not m:
        return None
    value = float(m.group(1))
    suffix = m.group(2)
    multiplier = {"": 1.0, "k": 1e3, "m": 1e6, "b": 1e9, "t": 1e12}[suffix]
    return value * multiplier


def text_from_html_fragment(fragment: str) -> str:
    content = re.sub(r"<br\s*/?>", "\n", fragment, flags=re.IGNORECASE)
    content = re.sub(r"<[^>]+>", " ", content)
    content = unescape(content)
    content = re.sub(r"\s+", " ", content).strip()
    return content


def parse_messages_from_file(path: Path) -> list[Message]:
    html = path.read_text(encoding="utf-8", errors="ignore")
    marker = '<div class="message default clearfix"'
    next_marker = '<div class="message '
    messages: list[Message] = []

    pos = 0
    while True:
        i = html.find(marker, pos)
        if i == -1:
            break
        j = html.find(next_marker, i + len(marker))
        block = html[i : (j if j != -1 else None)]
        pos = j if j != -1 else len(html)

        dt_match = re.search(r'<div class="pull_right date details" title="([^"]+)"', block)
        if not dt_match:
            continue
        timestamp = datetime.strptime(dt_match.group(1), TIMESTAMP_FMT)

        text_parts = [
            text_from_html_fragment(m.group(1))
            for m in re.finditer(r'<div class="text">(.*?)</div>', block, flags=re.DOTALL)
        ]
        text = "\n".join([t for t in text_parts if t])

        messages.append(Message(timestamp=timestamp, text=text, source_file=path.name))

    return messages


def parse_export(export_dir: Path) -> list[Message]:
    files = sorted(export_dir.glob("messages*.html"), key=lambda p: p.name)
    all_messages: list[Message] = []
    for file in files:
        all_messages.extend(parse_messages_from_file(file))
    all_messages.sort(key=lambda m: m.timestamp)
    return all_messages


def detect_assets(text: str) -> list[str]:
    hits = [asset for asset, pattern in ASSET_PATTERNS.items() if pattern.search(text)]
    return hits


def detect_direction(text: str) -> str:
    low = text.lower()
    has_long = bool(re.search(r"\blong\b", low))
    has_short = bool(re.search(r"\bshort\b", low))
    if has_long and not has_short:
        return "LONG"
    if has_short and not has_long:
        return "SHORT"
    if has_long and has_short:
        return "BOTH"
    return ""


def detect_action(text: str) -> str:
    low = text.lower()
    if re.search(r"\b(closing|closed|exit|exited|book|booked)\b", low):
        return "CLOSE"
    if re.search(r"\b(add|added|build|building|start|starting)\b", low):
        return "ADD"
    if re.search(r"\b(taking|took|entry|scalp|buy|sell|opportunity)\b", low):
        return "ENTRY"
    if re.search(r"\b(update|holding|hold|trail|move\s+your\s+sl)\b", low):
        return "UPDATE"
    return "NOTE"


def extract_first_number(text: str) -> Optional[float]:
    m = re.search(NUM_TOKEN, text, flags=re.IGNORECASE)
    if not m:
        return None
    return parse_numeric_token(m.group(0))


def extract_numbers(text: str, limit: int = 4) -> list[float]:
    out: list[float] = []
    for token in re.findall(NUM_TOKEN, text, flags=re.IGNORECASE):
        value = parse_numeric_token(token)
        if value is not None:
            out.append(value)
        if len(out) >= limit:
            break
    return out


def extract_entry_prices(text: str) -> tuple[Optional[float], Optional[float], Optional[float]]:
    patterns = [
        rf"(?:between|from|range|zone)\s*[:]?\s*({NUM_TOKEN})\s*(?:to|-|and)\s*({NUM_TOKEN})",
        rf"(?:long|short|buy|sell)\s*(?:at|around|from)?\s*[:]?\s*({NUM_TOKEN})\s*(?:to|-|and)\s*({NUM_TOKEN})",
        rf"(?:at|around|entry|buy|sell)\s*[:]?\s*({NUM_TOKEN})",
    ]

    for idx, pattern in enumerate(patterns):
        m = re.search(pattern, text, flags=re.IGNORECASE)
        if not m:
            continue
        if idx < 2:
            a = parse_numeric_token(m.group(1))
            b = parse_numeric_token(m.group(2))
            if a is None or b is None:
                continue
            low, high = sorted((a, b))
            return ((low + high) / 2.0, low, high)
        value = parse_numeric_token(m.group(1))
        if value is not None:
            return (value, value, value)

    return (None, None, None)


def extract_stop_loss(text: str) -> Optional[float]:
    sl_patterns = [
        rf"\bsl\b\s*(?:at|:|is|will\s*be)?\s*({NUM_TOKEN})(?:\s*(?:to|-|and)\s*({NUM_TOKEN}))?",
        rf"({NUM_TOKEN})\s*\bsl\b",
        rf"stop\s*loss\s*(?:at|:)?\s*({NUM_TOKEN})",
    ]
    for pattern in sl_patterns:
        m = re.search(pattern, text, flags=re.IGNORECASE)
        if not m:
            continue
        a = parse_numeric_token(m.group(1))
        b = parse_numeric_token(m.group(2)) if m.lastindex and m.lastindex >= 2 and m.group(2) else None
        if a is None:
            continue
        if b is None:
            return a
        low, high = sorted((a, b))
        return (low + high) / 2.0
    return None


def extract_targets(text: str) -> tuple[Optional[float], Optional[float]]:
    target_patterns = [
        rf"target(?:s)?\s*(?:at|:|will\s*be|is)?\s*({NUM_TOKEN}(?:\s*(?:and|,|to|-)\s*{NUM_TOKEN}){{0,3}})",
        rf"\btp\b\s*(?:at|:)?\s*({NUM_TOKEN})",
    ]
    for pattern in target_patterns:
        m = re.search(pattern, text, flags=re.IGNORECASE)
        if not m:
            continue
        nums = extract_numbers(m.group(1), limit=4)
        if not nums:
            continue
        t1 = nums[0]
        t2 = nums[1] if len(nums) > 1 else None
        return (t1, t2)
    return (None, None)


def extract_leverage(text: str) -> Optional[float]:
    matches = re.findall(r"\b(\d{1,3})\s*x\b", text, flags=re.IGNORECASE)
    values = [float(x) for x in matches if 1 <= int(x) <= 125]
    if values:
        return values[0]
    m = re.search(r"leverage\s*(?:used)?\s*[:]?\s*(\d{1,3})", text, flags=re.IGNORECASE)
    if m:
        value = float(m.group(1))
        if 1 <= value <= 125:
            return value
    return None


def extract_fund_pct(text: str) -> Optional[float]:
    m = re.search(
        r"\b(\d{1,3}(?:\.\d+)?)\s*%\s*(?:folio|fund|capital|order|each|position|funds)",
        text,
        flags=re.IGNORECASE,
    )
    if m:
        return float(m.group(1))
    m = re.search(r"\buse\s*(\d{1,3}(?:\.\d+)?)\s*%", text, flags=re.IGNORECASE)
    if m:
        return float(m.group(1))
    return None


def should_keep_trade_message(text: str, direction: str, assets: list[str]) -> bool:
    if not text:
        return False
    if direction not in {"LONG", "SHORT", "BOTH"}:
        return False
    if not assets:
        return False
    low = text.lower()
    key = re.search(
        r"\b(taking|took|build|building|entry|scalp|add|added|holding|hold|close|closed|sl|target|tp)\b",
        low,
    )
    return bool(key)


def build_structured_signals(messages: Iterable[Message]) -> list[SignalRow]:
    rows: list[SignalRow] = []
    for msg in messages:
        text = msg.text
        assets = detect_assets(text)
        direction = detect_direction(text)
        if not should_keep_trade_message(text, direction, assets):
            continue

        entry, entry_low, entry_high = extract_entry_prices(text)
        stop_loss = extract_stop_loss(text)
        target_1, target_2 = extract_targets(text)
        leverage = extract_leverage(text)
        fund_pct = extract_fund_pct(text)
        action = detect_action(text)

        for asset in assets:
            rows.append(
                SignalRow(
                    timestamp=msg.timestamp.isoformat(sep=" "),
                    asset=asset,
                    direction=direction,
                    action=action,
                    entry=entry,
                    entry_low=entry_low,
                    entry_high=entry_high,
                    stop_loss=stop_loss,
                    target_1=target_1,
                    target_2=target_2,
                    leverage=leverage,
                    fund_pct=fund_pct,
                    has_sl=int(stop_loss is not None),
                    has_target=int(target_1 is not None),
                    raw_text=text,
                )
            )
    return rows


def to_csv(path: Path, rows: list[dict]) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    if not rows:
        path.write_text("", encoding="utf-8")
        return
    with path.open("w", newline="", encoding="utf-8") as f:
        writer = csv.DictWriter(f, fieldnames=list(rows[0].keys()))
        writer.writeheader()
        writer.writerows(rows)


def build_style_profile(rows: list[SignalRow]) -> dict:
    if not rows:
        return {
            "version": "v1",
            "preferred_risk_pct": 7.0,
            "preferred_leverage": 20.0,
            "default_rr": 2.0,
            "short_bias": 0.5,
            "sl_ratio": 0.0,
            "target_ratio": 0.0,
            "sample_size": 0,
        }

    direction_count = {"LONG": 0, "SHORT": 0, "BOTH": 0}
    leverages = [r.leverage for r in rows if r.leverage is not None]
    fund_pct = [r.fund_pct for r in rows if r.fund_pct is not None]

    rr_values = []
    for r in rows:
        if r.entry is None or r.stop_loss is None or r.target_1 is None:
            continue
        risk = abs(r.entry - r.stop_loss)
        reward = abs(r.target_1 - r.entry)
        if risk > 0 and reward > 0:
            rr = reward / risk
            if 0.2 <= rr <= 10:
                rr_values.append(rr)

    for r in rows:
        direction_count[r.direction] = direction_count.get(r.direction, 0) + 1

    total = len(rows)
    short_bias = (direction_count.get("SHORT", 0) + 0.5 * direction_count.get("BOTH", 0)) / total
    profile = {
        "version": "v1",
        "sample_size": total,
        "short_bias": round(short_bias, 4),
        "sl_ratio": round(sum(r.has_sl for r in rows) / total, 4),
        "target_ratio": round(sum(r.has_target for r in rows) / total, 4),
        "preferred_leverage": round(float(median(leverages)) if leverages else 20.0, 2),
        "preferred_risk_pct": round(float(median(fund_pct)) if fund_pct else 7.0, 2),
        "default_rr": round(float(median(rr_values)) if rr_values else 2.0, 2),
        "direction_count": direction_count,
    }
    return profile


def message_outcome(message: Message) -> Optional[str]:
    text = message.text
    if not text:
        return None
    if OUTCOME_LOSS.search(text):
        return "LOSS"
    if OUTCOME_WIN.search(text):
        return "WIN"
    return None


def build_backtest(messages: list[Message], rows: list[SignalRow], profile: dict) -> dict:
    entries = [r for r in rows if r.action in {"ENTRY", "ADD"} and r.direction in {"LONG", "SHORT"}]
    if not entries:
        return {
            "total_entries": 0,
            "resolved_entries": 0,
            "wins": 0,
            "losses": 0,
            "win_rate": 0.0,
            "expectancy_r": 0.0,
            "avg_hold_hours": 0.0,
        }

    msg_index = sorted(messages, key=lambda m: m.timestamp)
    default_rr = float(profile.get("default_rr", 2.0))

    resolved = 0
    wins = 0
    losses = 0
    hold_hours: list[float] = []
    returns_r: list[float] = []

    for entry in entries:
        entry_dt = datetime.fromisoformat(entry.timestamp)
        window_end = entry_dt + timedelta(days=10)

        hit: Optional[tuple[Message, str]] = None
        for msg in msg_index:
            if msg.timestamp <= entry_dt:
                continue
            if msg.timestamp > window_end:
                break

            outcome = message_outcome(msg)
            if not outcome:
                continue

            msg_assets = detect_assets(msg.text)
            if msg_assets and entry.asset not in msg_assets:
                continue

            msg_dir = detect_direction(msg.text)
            if msg_dir in {"LONG", "SHORT"} and msg_dir != entry.direction:
                continue

            hit = (msg, outcome)
            break

        if not hit:
            continue

        resolved += 1
        msg, outcome = hit
        hold_hours.append((msg.timestamp - entry_dt).total_seconds() / 3600.0)

        if outcome == "WIN":
            wins += 1
            if entry.entry and entry.stop_loss and entry.target_1:
                risk = abs(entry.entry - entry.stop_loss)
                reward = abs(entry.target_1 - entry.entry)
                rr = reward / risk if risk > 0 else default_rr
                rr = max(0.2, min(rr, 10.0))
                returns_r.append(rr)
            else:
                returns_r.append(default_rr)
        else:
            losses += 1
            returns_r.append(-1.0)

    win_rate = (wins / resolved) if resolved else 0.0
    expectancy = (sum(returns_r) / len(returns_r)) if returns_r else 0.0
    avg_hold = (sum(hold_hours) / len(hold_hours)) if hold_hours else 0.0

    return {
        "total_entries": len(entries),
        "resolved_entries": resolved,
        "wins": wins,
        "losses": losses,
        "win_rate": round(win_rate, 4),
        "expectancy_r": round(expectancy, 4),
        "avg_hold_hours": round(avg_hold, 2),
    }


def build_markdown_report(profile: dict, backtest: dict, out_path: Path) -> None:
    text = "\n".join(
        [
            "# Osho Signal Clone Report",
            "",
            "## Style Profile",
            f"- sample_size: {profile.get('sample_size', 0)}",
            f"- short_bias: {profile.get('short_bias', 0)}",
            f"- sl_ratio: {profile.get('sl_ratio', 0)}",
            f"- target_ratio: {profile.get('target_ratio', 0)}",
            f"- preferred_leverage: {profile.get('preferred_leverage', 20)}",
            f"- preferred_risk_pct: {profile.get('preferred_risk_pct', 7)}",
            f"- default_rr: {profile.get('default_rr', 2)}",
            "",
            "## Lightweight Backtest",
            f"- total_entries: {backtest.get('total_entries', 0)}",
            f"- resolved_entries: {backtest.get('resolved_entries', 0)}",
            f"- wins: {backtest.get('wins', 0)}",
            f"- losses: {backtest.get('losses', 0)}",
            f"- win_rate: {backtest.get('win_rate', 0)}",
            f"- expectancy_r: {backtest.get('expectancy_r', 0)}",
            f"- avg_hold_hours: {backtest.get('avg_hold_hours', 0)}",
            "",
            "## Notes",
            "- Backtest is text-outcome based (target done / SL triggered), not exchange-level tick fill simulation.",
            "- Use this as a calibration layer, then validate on candle-level historical data before live deployment.",
        ]
    )
    out_path.write_text(text + "\n", encoding="utf-8")


@dataclass
class LiveFeature:
    timestamp: str
    asset: str
    price: float
    weekly_open: float
    yearly_open: float
    oi_change_1h: float
    funding_rate: float
    rsi_15m: float
    trend_1h: float
    trend_4h: float
    sweep_high: int
    sweep_low: int
    distance_to_resistance: float
    distance_to_support: float


def load_live_features(path: Path) -> list[LiveFeature]:
    rows: list[LiveFeature] = []
    with path.open("r", encoding="utf-8") as f:
        reader = csv.DictReader(f)
        for row in reader:
            rows.append(
                LiveFeature(
                    timestamp=row["timestamp"],
                    asset=row["asset"].upper(),
                    price=float(row["price"]),
                    weekly_open=float(row["weekly_open"]),
                    yearly_open=float(row["yearly_open"]),
                    oi_change_1h=float(row["oi_change_1h"]),
                    funding_rate=float(row["funding_rate"]),
                    rsi_15m=float(row["rsi_15m"]),
                    trend_1h=float(row["trend_1h"]),
                    trend_4h=float(row["trend_4h"]),
                    sweep_high=int(row["sweep_high"]),
                    sweep_low=int(row["sweep_low"]),
                    distance_to_resistance=float(row["distance_to_resistance"]),
                    distance_to_support=float(row["distance_to_support"]),
                )
            )
    return rows


def clamp(value: float, lo: float, hi: float) -> float:
    return max(lo, min(hi, value))


def generate_signal(feature: LiveFeature, profile: dict) -> Optional[dict]:
    if feature.asset not in {"BTC", "ETH"}:
        return None

    long_score = 0.0
    short_score = 0.0
    long_reasons: list[str] = []
    short_reasons: list[str] = []

    if feature.trend_4h >= 0:
        long_score += 20
        long_reasons.append("4h trend non-negative")
    if feature.trend_4h <= 0:
        short_score += 20
        short_reasons.append("4h trend non-positive")

    if feature.sweep_low:
        long_score += 30
        long_reasons.append("liquidity sweep low")
    if feature.sweep_high:
        short_score += 30
        short_reasons.append("liquidity sweep high")

    if feature.oi_change_1h >= 2:
        long_score += 15
        short_score += 15
    if feature.oi_change_1h >= 4:
        long_score += 10
        short_score += 10

    if feature.rsi_15m <= 35:
        long_score += 20
        long_reasons.append("15m RSI oversold")
    if feature.rsi_15m >= 65:
        short_score += 20
        short_reasons.append("15m RSI overbought")

    if feature.price < feature.weekly_open and feature.price < feature.yearly_open:
        long_score += 10
        long_reasons.append("below key opens")
    if feature.price > feature.weekly_open and feature.price > feature.yearly_open:
        short_score += 10
        short_reasons.append("above key opens")

    # Funding proxy: positive funding can favor shorts, negative funding can favor longs.
    if feature.funding_rate >= 0.02:
        short_score += 10
        short_reasons.append("funding crowded long")
    if feature.funding_rate <= -0.02:
        long_score += 10
        long_reasons.append("funding crowded short")

    if max(long_score, short_score) < 60:
        return None

    direction = "LONG" if long_score >= short_score else "SHORT"
    score = long_score if direction == "LONG" else short_score
    score = clamp(score, 0.0, 100.0)
    reasons = long_reasons if direction == "LONG" else short_reasons

    entry = feature.price
    rr = max(1.5, float(profile.get("default_rr", 2.0)))
    rr = min(rr, 3.0)

    if direction == "LONG":
        sl_distance = max(feature.price * 0.006, feature.distance_to_support)
        stop_loss = entry - sl_distance
        target_1 = entry + rr * sl_distance
    else:
        sl_distance = max(feature.price * 0.006, feature.distance_to_resistance)
        stop_loss = entry + sl_distance
        target_1 = entry - rr * sl_distance

    base_lev = float(profile.get("preferred_leverage", 20.0))
    lev_multiplier = 1.2 if score >= 80 else 1.0
    leverage = clamp(base_lev * lev_multiplier, 5, 50)

    base_pct = float(profile.get("preferred_risk_pct", 7.0))
    fund_pct = base_pct if score >= 70 else base_pct * 0.8

    confidence = clamp(score / 100.0, 0.0, 1.0)
    return {
        "timestamp": feature.timestamp,
        "asset": feature.asset,
        "direction": direction,
        "entry": round(entry, 2),
        "stop_loss": round(stop_loss, 2),
        "target_1": round(target_1, 2),
        "rr": round(abs(target_1 - entry) / abs(entry - stop_loss), 2),
        "leverage": round(leverage, 2),
        "fund_pct": round(fund_pct, 2),
        "score": round(score, 1),
        "confidence": round(confidence, 2),
        "reasons": "; ".join(reasons[:4]),
    }


def generate_signals(features_path: Path, profile_path: Path, out_path: Path) -> list[dict]:
    profile = json.loads(profile_path.read_text(encoding="utf-8"))
    features = load_live_features(features_path)
    generated = []
    for feature in features:
        signal = generate_signal(feature, profile)
        if signal:
            generated.append(signal)

    to_csv(out_path, generated)
    return generated


def write_messages_csv(messages: list[Message], out_path: Path) -> None:
    rows = [
        {
            "timestamp": m.timestamp.isoformat(sep=" "),
            "source_file": m.source_file,
            "text": m.text,
        }
        for m in messages
    ]
    to_csv(out_path, rows)


def write_signal_csv(rows: list[SignalRow], out_path: Path) -> None:
    data = [asdict(r) for r in rows]
    to_csv(out_path, data)


def init_live_feature_template(path: Path) -> None:
    sample = [
        {
            "timestamp": "2026-02-14 09:00:00",
            "asset": "BTC",
            "price": "66950",
            "weekly_open": "68100",
            "yearly_open": "87800",
            "oi_change_1h": "4.5",
            "funding_rate": "-0.025",
            "rsi_15m": "32",
            "trend_1h": "-0.2",
            "trend_4h": "0.1",
            "sweep_high": "0",
            "sweep_low": "1",
            "distance_to_resistance": "520",
            "distance_to_support": "380",
        },
        {
            "timestamp": "2026-02-14 09:00:00",
            "asset": "ETH",
            "price": "2028",
            "weekly_open": "2055",
            "yearly_open": "3140",
            "oi_change_1h": "3.2",
            "funding_rate": "0.028",
            "rsi_15m": "69",
            "trend_1h": "0.3",
            "trend_4h": "-0.1",
            "sweep_high": "1",
            "sweep_low": "0",
            "distance_to_resistance": "18",
            "distance_to_support": "14",
        },
    ]
    to_csv(path, sample)


def command_build(args: argparse.Namespace) -> None:
    export_dir = Path(args.export_dir)
    out_dir = Path(args.out_dir)
    out_dir.mkdir(parents=True, exist_ok=True)

    messages = parse_export(export_dir)
    signal_rows = build_structured_signals(messages)
    profile = build_style_profile(signal_rows)
    backtest = build_backtest(messages, signal_rows, profile)

    write_messages_csv(messages, out_dir / "messages_raw.csv")
    write_signal_csv(signal_rows, out_dir / "signals_structured.csv")
    (out_dir / "style_profile.json").write_text(json.dumps(profile, indent=2), encoding="utf-8")
    (out_dir / "backtest_report.json").write_text(json.dumps(backtest, indent=2), encoding="utf-8")
    build_markdown_report(profile, backtest, out_dir / "backtest_report.md")

    template_path = out_dir / "live_features_template.csv"
    init_live_feature_template(template_path)

    print(f"messages: {len(messages)}")
    print(f"structured_signals: {len(signal_rows)}")
    print(f"profile_path: {out_dir / 'style_profile.json'}")
    print(f"backtest_path: {out_dir / 'backtest_report.json'}")
    print(f"live_features_template: {template_path}")


def command_generate(args: argparse.Namespace) -> None:
    out_path = Path(args.out_csv)
    out_path.parent.mkdir(parents=True, exist_ok=True)

    generated = generate_signals(
        features_path=Path(args.features_csv),
        profile_path=Path(args.profile_json),
        out_path=out_path,
    )
    print(f"generated_signals: {len(generated)}")
    print(f"output: {out_path}")


def build_parser() -> argparse.ArgumentParser:
    parser = argparse.ArgumentParser(description="Osho-style signal clone system")
    sub = parser.add_subparsers(dest="command", required=True)

    p_build = sub.add_parser("build", help="Parse export and build profile/backtest")
    p_build.add_argument("--export-dir", required=True, help="Telegram export directory")
    p_build.add_argument("--out-dir", default="outputs/osho_system", help="Output directory")
    p_build.set_defaults(func=command_build)

    p_gen = sub.add_parser("generate", help="Generate cloned signals from live features")
    p_gen.add_argument("--features-csv", required=True, help="Live feature rows CSV")
    p_gen.add_argument("--profile-json", required=True, help="style_profile.json path")
    p_gen.add_argument("--out-csv", default="outputs/osho_system/live_signals.csv", help="Output signals CSV")
    p_gen.set_defaults(func=command_generate)

    return parser


def main() -> None:
    parser = build_parser()
    args = parser.parse_args()
    args.func(args)


if __name__ == "__main__":
    main()
