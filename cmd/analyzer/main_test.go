package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestProcessFile_ZeroQueueTimeAndRoundedPnlBuckets(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "7203_sample.jsonl")
	content := `{"msg":"FILLED","symbol":"7203","sniper":"s1","queue_time_ms":0}
{"msg":"FILLED","symbol":"7203","sniper":"s1","queue_time_ms":100}
{"msg":"FILLED","symbol":"7203","sniper":"s1"}
{"msg":"POSITION_CLOSED","symbol":"7203","sniper":"s1","pnl":100.00000000000001,"hold_time_sec":10,"exit_reason":"TakeProfit"}
{"msg":"POSITION_CLOSED","symbol":"7203","sniper":"s1","pnl":99.99999999999999,"hold_time_sec":20,"exit_reason":"TakeProfit"}
`
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatalf("WriteFile failed: %v", err)
	}

	symbolStats := make(map[string]*SymbolStat)
	queueStats := make(map[string]*QueueStat)
	symbolExitStats := make(map[string]map[string]*ExitStat)
	symbolHourlyStats := make(map[string]map[int]*HourlyStat)

	processFile(path, symbolStats, queueStats, symbolExitStats, symbolHourlyStats)

	key := "7203 [s1]"
	qs := queueStats[key]
	if qs == nil || qs.Count != 2 || qs.Min != 0 || qs.Max != 100 || qs.TimeSum != 100 {
		t.Fatalf("expected 0ms instant fill to be counted (Count=2, Min=0, Max=100, Sum=100), got %+v", qs)
	}

	ss := symbolStats[key]
	if ss == nil || len(ss.PnlDist) != 1 || ss.PnlDist[100.0] != 2 {
		t.Fatalf("expected IEEE-754 near-equal PnLs to merge into single 100.0 bucket (count=2), got %+v", ss)
	}
}
