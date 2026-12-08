package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestResolveTelemetryDir(t *testing.T) {
	root := t.TempDir()
	reportsDir := filepath.Join(root, "data", "reports")
	logsDateDir := filepath.Join(root, "logs", "20261208")
	if err := os.MkdirAll(reportsDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(logsDateDir, 0755); err != nil {
		t.Fatal(err)
	}
	reportFile := filepath.Join(reportsDir, "daily_2026-12-08.json")
	if err := os.WriteFile(reportFile, []byte(`{}`), 0644); err != nil {
		t.Fatal(err)
	}

	// 1. customLogsDir に親ディレクトリ (logs) を渡すと logs/YYYYMMDD に解決される
	got := resolveTelemetryDir(filepath.Join(root, "logs"), reportFile, "2026-12-08")
	if got != logsDateDir {
		t.Errorf("custom parent dir: got %q, want %q", got, logsDateDir)
	}

	// 2. customLogsDir に日付ディレクトリを直接渡すとそのまま解決される
	got = resolveTelemetryDir(logsDateDir, reportFile, "2026-12-08")
	if got != logsDateDir {
		t.Errorf("custom exact dir: got %q, want %q", got, logsDateDir)
	}

	// 3. customLogsDir 省略時、reportFile (<root>/data/reports/daily_*.json) から <root>/logs/YYYYMMDD を自動解決する
	got = resolveTelemetryDir("", reportFile, "2026-12-08")
	if got != logsDateDir {
		t.Errorf("auto-resolve from reportFile: got %q, want %q", got, logsDateDir)
	}
}
