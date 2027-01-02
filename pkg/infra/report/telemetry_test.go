package report

import (
	"math"
	"os"
	"path/filepath"
	"testing"
)

func TestLoadExecutionMetricsFromDir_MixedLongShortAndDuplicateExits(t *testing.T) {
	dir := t.TempDir()

	// ロング2戦 (+2000, -1000) + 重複EXIT (EXTERNAL_FLAT) + 壊れた行
	longLog := `{"msg":"STAGE_ACTION_SIGNAL","symbol":"5016"}
{"msg":"STAGE_ACTION_FILL","symbol":"5016","fill_price":2000,"qty":200,"slippage_bps":0,"latency_ms":100}
{"msg":"STAGE_ACTION_EXIT","symbol":"5016","reason":"TREND_PHASE_BROKEN","pnl":2000}
{"msg":"STAGE_ACTION_EXIT","symbol":"5016","reason":"EXTERNAL_FLAT","pnl":0}
not-a-valid-json-line
{"msg":"STAGE_ACTION_FILL","symbol":"5016","fill_price":2000,"qty":200,"slippage_bps":2.5,"latency_ms":200}
{"msg":"STAGE_ACTION_EXIT","symbol":"5016","reason":"TREND_HARD_STOP","pnl":-1000}
`
	// ショート1戦 (+1500, qty=-300 -> notional=300*1000=300000)
	shortLog := `{"msg":"STAGE_ACTION_FILL","symbol":"3436","fill_price":1000,"qty":-300,"slippage_bps":1.0,"latency_ms":150}
{"msg":"STAGE_ACTION_EXIT","symbol":"3436","reason":"TREND_PHASE_BROKEN","pnl":1500}
`
	if err := os.WriteFile(filepath.Join(dir, "5016_stage_action_long_telemetry.jsonl"), []byte(longLog), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "3436_stage_action_short_telemetry.jsonl"), []byte(shortLog), 0644); err != nil {
		t.Fatal(err)
	}

	m, err := LoadExecutionMetricsFromDir(dir)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if m == nil {
		t.Fatal("expected non-nil ExecutionMetrics")
	}

	if m.Fills != 3 || m.CompletedTrades != 3 {
		t.Fatalf("expected fills=3 completed=3, got fills=%d completed=%d", m.Fills, m.CompletedTrades)
	}
	// slips: [0, 1.0, 2.5] -> median=1.0, avg=3.5/3=1.17
	assertClose(t, "SlippageMedianBps", m.SlippageMedianBps, 1.0)
	assertClose(t, "SlippageAvgBps", m.SlippageAvgBps, 1.17)
	// lats: [100, 150, 200] -> median=150, avg=150
	assertClose(t, "LatencyMedianMs", m.LatencyMedianMs, 150.0)
	assertClose(t, "LatencyAvgMs", m.LatencyAvgMs, 150.0)
	// wins: 2000, 1500 (gross=3500, avg=1750); losses: -1000 (gross=1000, avg=1000)
	// PF = 3.50, RR = 1.75
	assertClose(t, "ProfitFactor", m.ProfitFactor, 3.5)
	assertClose(t, "PayoffRatio", m.PayoffRatio, 1.75)
	// totalPnL = 2500, totalNotional = 400000 + 400000 + 300000 = 1100000
	// edgeBps = 2500 / 1100000 * 10000 = 22.7272... -> 22.73
	assertClose(t, "EdgeBps", m.EdgeBps, 22.73)
	// avgPnL = 2500 / 3 = 833.33
	assertClose(t, "AvgPnL", m.AvgPnL, 833.33)
}

func TestLoadExecutionMetricsFromDir_AllWinsCapsRatios(t *testing.T) {
	dir := t.TempDir()
	logData := `{"msg":"STAGE_ACTION_FILL","fill_price":1000,"qty":100,"slippage_bps":0,"latency_ms":80}
{"msg":"STAGE_ACTION_EXIT","pnl":500}
`
	if err := os.WriteFile(filepath.Join(dir, "1000_telemetry.jsonl"), []byte(logData), 0644); err != nil {
		t.Fatal(err)
	}

	m, err := LoadExecutionMetricsFromDir(dir)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if m == nil {
		t.Fatal("expected non-nil ExecutionMetrics")
	}
	assertClose(t, "ProfitFactor", m.ProfitFactor, MaxRatioCap)
	assertClose(t, "PayoffRatio", m.PayoffRatio, MaxRatioCap)
	assertClose(t, "EdgeBps", m.EdgeBps, 50.0)
}

func TestLoadExecutionMetricsFromDir_MissingOrEmpty(t *testing.T) {
	m, err := LoadExecutionMetricsFromDir(filepath.Join(t.TempDir(), "nonexistent"))
	if err != nil || m != nil {
		t.Fatalf("expected (nil, nil) for missing dir, got (%v, %v)", m, err)
	}

	emptyDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(emptyDir, "1000_telemetry.jsonl"), []byte(""), 0644); err != nil {
		t.Fatal(err)
	}
	m, err = LoadExecutionMetricsFromDir(emptyDir)
	if err != nil || m != nil {
		t.Fatalf("expected (nil, nil) for empty telemetry, got (%v, %v)", m, err)
	}
}

func assertClose(t *testing.T, name string, got, want float64) {
	t.Helper()
	if math.Abs(got-want) > 1e-6 {
		t.Errorf("%s: got %.4f, want %.4f", name, got, want)
	}
}

func TestLoadExecutionMetricsFromDir_PartialFillsAndPartialExits(t *testing.T) {
	dir := t.TempDir()
	// 2回の分割エントリー (100@1000 + 100@1000 = 想定元本200,000) に対し、
	// 2回の分割決済 (100株 PnL=+1000, 100株 PnL=+1000 -> 合計PnL=+2000, Edge = 2000/200000 * 10000 = 100bps)
	content := `{"msg":"STAGE_ACTION_FILL","fill_price":1000,"qty":100,"slippage_bps":0,"latency_ms":50}
{"msg":"STAGE_ACTION_FILL","fill_price":1000,"qty":100,"slippage_bps":0,"latency_ms":50}
{"msg":"STAGE_ACTION_EXIT","qty":100,"pnl":1000}
{"msg":"STAGE_ACTION_EXIT","qty":100,"pnl":1000}
`
	if err := os.WriteFile(filepath.Join(dir, "7203_telemetry.jsonl"), []byte(content), 0644); err != nil {
		t.Fatal(err)
	}

	m, err := LoadExecutionMetricsFromDir(dir)
	if err != nil {
		t.Fatalf("LoadExecutionMetricsFromDir failed: %v", err)
	}
	if m.Fills != 2 || m.CompletedTrades != 2 {
		t.Fatalf("expected Fills=2 CompletedTrades=2, got %+v", m)
	}
	assertClose(t, "EdgeBps", m.EdgeBps, 100.0)
}
