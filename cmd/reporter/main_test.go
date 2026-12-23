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

func TestLoadAndValidateWeeklyReport(t *testing.T) {
	dir := t.TempDir()

	validPath := filepath.Join(dir, "weekly_ok.json")
	if err := os.WriteFile(validPath, []byte(`{"week_id":"2026-W51","period":"2026-12-14..2026-12-18","tweet_text":"📊週次チェック\n異常なし✅\n#シストレ"}`), 0644); err != nil {
		t.Fatal(err)
	}
	wr, err := loadAndValidateWeeklyReport(validPath)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if wr.ReportType != "weekly" {
		t.Errorf("ReportType = %q, want weekly", wr.ReportType)
	}
	if wr.CreatedAt == "" {
		t.Errorf("CreatedAt should be auto-populated")
	}

	// 280 weight exceeded
	tooLongPath := filepath.Join(dir, "weekly_long.json")
	longText := ""
	for i := 0; i < 150; i++ {
		longText += "あ"
	}
	if err := os.WriteFile(tooLongPath, []byte(`{"week_id":"2026-W51","tweet_text":"`+longText+`"}`), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := loadAndValidateWeeklyReport(tooLongPath); err == nil {
		t.Fatalf("expected error for tweet_text exceeding 280 weight")
	}
}

func TestIsServiceAccountKeyFile(t *testing.T) {
	dir := t.TempDir()

	validPath := filepath.Join(dir, "valid_credential.json")
	if err := os.WriteFile(validPath, []byte(`{"type":"service_account","project_id":"demo","client_email":"a@demo.iam.gserviceaccount.com","private_key":"-----BEGIN PRIVATE KEY-----\nabc\n-----END PRIVATE KEY-----\n"}`), 0644); err != nil {
		t.Fatal(err)
	}
	if !isServiceAccountKeyFile(validPath) {
		t.Errorf("expected valid service account JSON to be accepted")
	}

	nonSAPath := filepath.Join(dir, "other_credential.json")
	if err := os.WriteFile(nonSAPath, []byte(`{"note":"not a gcp service account"}`), 0644); err != nil {
		t.Fatal(err)
	}
	if isServiceAccountKeyFile(nonSAPath) {
		t.Errorf("expected non-service-account JSON to be rejected")
	}
}

func TestFindServiceAccountKeyInDir_FallbacksPastNonSADaytradeJSON(t *testing.T) {
	dir := t.TempDir()

	// 非SA の daytrade-agent-*.json と本物の *credential*.json が同居しているケース
	nonSA := filepath.Join(dir, "daytrade-agent-config.json")
	if err := os.WriteFile(nonSA, []byte(`{"env":"dev"}`), 0644); err != nil {
		t.Fatal(err)
	}
	validSA := filepath.Join(dir, "gcp_credential.json")
	if err := os.WriteFile(validSA, []byte(`{"type":"service_account","project_id":"demo","client_email":"a@demo.iam.gserviceaccount.com","private_key":"-----BEGIN PRIVATE KEY-----\nabc\n-----END PRIVATE KEY-----\n"}`), 0644); err != nil {
		t.Fatal(err)
	}

	got := findServiceAccountKeyInDir(dir)
	if got != validSA {
		t.Fatalf("expected %q, got %q", validSA, got)
	}
}
