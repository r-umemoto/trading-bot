package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"cloud.google.com/go/firestore"
	"github.com/joho/godotenv"
	"github.com/r-umemoto/trading-bot/pkg/domain/report"
	reportinfra "github.com/r-umemoto/trading-bot/pkg/infra/report"
)

func main() {
	var (
		dateStr    = flag.String("date", "", "アップロード対象の日付 (形式: YYYY-MM-DD, 省略時は本日JST)")
		filePath   = flag.String("file", "", "アップロードする単一のレポートJSONファイルパス (指定時は-dateより優先)")
		weeklyFile = flag.String("weekly-file", "", "週次健全性レポートJSONファイルパス (指定時は weekly_reports/{week_id} に新規作成)")
		dirPath    = flag.String("dir", "./data/reports", "レポートJSONファイルが格納されているディレクトリ")
		logsDir    = flag.String("logs-dir", "", "テレメトリログが格納されているディレクトリ (省略時は ./logs/YYYYMMDD 等を自動探索)")
		projectID  = flag.String("project", "", "GCPプロジェクトID (省略時はGCP_PROJECT_ID環境変数またはデフォルト値)")
		dryRun     = flag.Bool("dry-run", false, "Firestoreへの送信を行わず、読み込んだ内容の確認のみ実行")
		verbose    = flag.Bool("verbose", false, "詳細ログを出力")
	)
	flag.Parse()

	// ログ設定
	logLevel := slog.LevelInfo
	if *verbose {
		logLevel = slog.LevelDebug
	}
	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: logLevel}))
	slog.SetDefault(logger)

	if *weeklyFile != "" {
		runWeeklyReport(*weeklyFile, *projectID, *dryRun)
		return
	}

	// 対象日付の決定 (未指定ならJSTの本日)
	targetDate := *dateStr
	if targetDate == "" && *filePath == "" {
		jst, err := time.LoadLocation("Asia/Tokyo")
		if err != nil {
			targetDate = time.Now().Format("2006-01-02")
		} else {
			targetDate = time.Now().In(jst).Format("2006-01-02")
		}
	}

	// 読み込み対象ファイルの特定
	targetFilePath := *filePath
	if targetFilePath == "" {
		targetFilePath = filepath.Join(*dirPath, "daily_"+targetDate+".json")
	}

	slog.Info("🔍 レポートファイルの読み込みを開始します", slog.String("file", targetFilePath))

	dailyReport, err := reportinfra.LoadFromFile(targetFilePath)
	if err != nil {
		slog.Error("❌ レポートファイルの読み込みに失敗しました", slog.String("file", targetFilePath), slog.Any("error", err))
		os.Exit(1)
	}

	// レポートの基本バリデーション
	if dailyReport.Date == "" {
		slog.Error("❌ レポートデータの日付が空です")
		os.Exit(1)
	}

	// テレメトリログから執行品質・エッジ指標を集計して補完
	if dailyReport.Execution == nil {
		if telemetryDir := resolveTelemetryDir(*logsDir, targetFilePath, dailyReport.Date); telemetryDir != "" {
			metrics, err := reportinfra.LoadExecutionMetricsFromDir(telemetryDir)
			if err != nil {
				slog.Warn("⚠️ テレメトリログの集計に失敗しました（基本レポートのみで続行します）",
					slog.String("logs_dir", telemetryDir),
					slog.Any("error", err),
				)
			} else if metrics != nil {
				dailyReport.Execution = metrics
				slog.Info("📡 テレメトリから執行品質・エッジ指標を集計しました",
					slog.String("logs_dir", telemetryDir),
					slog.Int("fills", metrics.Fills),
					slog.Int("completed_trades", metrics.CompletedTrades),
				)
			}
		} else {
			slog.Debug("テレメトリログディレクトリが見つからないため執行品質集計をスキップします",
				slog.String("date", dailyReport.Date),
			)
		}
	}

	// 読み込んだレポートの概要表示
	printReportSummary(dailyReport)

	// DryRunモードの場合は送信せず終了
	if *dryRun {
		slog.Info("⚠️ [DRY-RUN] Firestoreへのアップロードはスキップされました")
		return
	}

	// GCP Project ID & 認証情報（GOOGLE_APPLICATION_CREDENTIALS）の自動解決
	creds, pid := resolveCredentialsAndProject(*projectID)
	if pid == "" {
		slog.Error("❌ GCPプロジェクトIDが未設定です。-project フラグまたは GCP_PROJECT_ID 環境変数を指定してください")
		os.Exit(1)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// 認証情報の注意喚起ログ
	if creds == "" {
		slog.Warn("⚠️ GOOGLE_APPLICATION_CREDENTIALS が設定されていません。Application Default Credentials (ADC) を試行します")
	} else {
		slog.Info("🔑 認証情報ファイルを使用します", slog.String("credentials", creds))
	}

	slog.Info("🚀 Firestore クライアントを初期化します", slog.String("projectID", pid))
	client, err := firestore.NewClient(ctx, pid)
	if err != nil {
		slog.Error("❌ Firestoreクライアントの作成に失敗しました", slog.Any("error", err))
		os.Exit(1)
	}
	defer client.Close()

	repo := reportinfra.NewFirestoreRepository(client)
	if err := repo.Save(ctx, dailyReport); err != nil {
		slog.Error("❌ Firestoreへのレポート保存に失敗しました", slog.String("date", dailyReport.Date), slog.Any("error", err))
		os.Exit(1)
	}

	slog.Info("✅ Firestoreへの日次レポートアップロードが正常に完了しました！",
		slog.String("collection", "daily_reports"),
		slog.String("doc", dailyReport.Date),
	)
}

// WeeklyReport は週次健全性チェックレポートのFirestore保存スキーマです。
type WeeklyReport struct {
	WeekID     string                 `json:"week_id" firestore:"week_id"`
	ReportType string                 `json:"report_type" firestore:"report_type"`
	Period     string                 `json:"period,omitempty" firestore:"period,omitempty"`
	TweetText  string                 `json:"tweet_text" firestore:"tweet_text"`
	Summary    map[string]interface{} `json:"summary,omitempty" firestore:"summary,omitempty"`
	CreatedAt  string                 `json:"created_at,omitempty" firestore:"created_at,omitempty"`
}

func xWeightedLength(s string) int {
	w := 0
	for _, r := range s {
		if r < 128 {
			w++
		} else {
			w += 2
		}
	}
	return w
}

func loadAndValidateWeeklyReport(path string) (*WeeklyReport, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("failed to read weekly report %s: %w", path, err)
	}
	var wr WeeklyReport
	if err := json.Unmarshal(raw, &wr); err != nil {
		return nil, fmt.Errorf("failed to parse weekly report JSON: %w", err)
	}
	wr.WeekID = strings.TrimSpace(wr.WeekID)
	wr.TweetText = strings.TrimSpace(wr.TweetText)
	if wr.WeekID == "" {
		return nil, fmt.Errorf("weekly report week_id is required")
	}
	if wr.TweetText == "" {
		return nil, fmt.Errorf("weekly report tweet_text is required")
	}
	// Cloud Functions (generate_weekly_tweet) の上限 (275) と統一し、投稿時の末尾切詰めによるハッシュタグ欠落を防ぐ
	if w := xWeightedLength(wr.TweetText); w > 275 {
		return nil, fmt.Errorf("weekly report tweet_text exceeds X 275 weight limit (got %d)", w)
	}
	wr.ReportType = "weekly"
	if wr.CreatedAt == "" {
		jst, err := time.LoadLocation("Asia/Tokyo")
		if err == nil {
			wr.CreatedAt = time.Now().In(jst).Format(time.RFC3339)
		} else {
			wr.CreatedAt = time.Now().Format(time.RFC3339)
		}
	}
	return &wr, nil
}

func runWeeklyReport(path, customProject string, dryRun bool) {
	wr, err := loadAndValidateWeeklyReport(path)
	if err != nil {
		slog.Error("❌ 週次レポートの読み込み/検証に失敗しました", slog.String("file", path), slog.Any("error", err))
		os.Exit(1)
	}

	fmt.Println("========================================")
	fmt.Printf("  Weekly Health Report: %s (%s)\n", wr.WeekID, wr.Period)
	fmt.Printf("  X Weighted Length   : %d / 280\n", xWeightedLength(wr.TweetText))
	fmt.Println("----------------------------------------")
	fmt.Println(wr.TweetText)
	fmt.Println("========================================")

	if dryRun {
		slog.Info("⚠️ [DRY-RUN] Firestoreへの週次レポートアップロードはスキップされました")
		return
	}

	creds, pid := resolveCredentialsAndProject(customProject)
	if pid == "" {
		slog.Error("❌ GCPプロジェクトIDが未設定です。-project フラグまたは GCP_PROJECT_ID 環境変数を指定してください")
		os.Exit(1)
	}
	if creds == "" {
		slog.Warn("⚠️ GOOGLE_APPLICATION_CREDENTIALS が設定されていません。Application Default Credentials (ADC) を試行します")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	client, err := firestore.NewClient(ctx, pid)
	if err != nil {
		slog.Error("❌ Firestoreクライアントの作成に失敗しました", slog.Any("error", err))
		os.Exit(1)
	}
	defer client.Close()

	// Create を使うことで同一 week_id への重複書き込み・再ツイートを防止する
	docRef := client.Collection("weekly_reports").Doc(wr.WeekID)
	if _, err := docRef.Create(ctx, wr); err != nil {
		slog.Error("❌ Firestoreへの週次レポート作成に失敗しました（重複投稿防止のため既存ドキュメントは上書きしません）",
			slog.String("week_id", wr.WeekID),
			slog.Any("error", err),
		)
		os.Exit(1)
	}

	slog.Info("✅ Firestoreへの週次レポート作成が完了しました！（Eventarc経由でXへ自動投稿されます）",
		slog.String("collection", "weekly_reports"),
		slog.String("doc", wr.WeekID),
	)
}

// resolveCredentialsAndProject は .env や同ディレクトリのサービスアカウントキーから自動解決します
func resolveCredentialsAndProject(customProject string) (string, string) {
	searchDirs := []string{"."}
	if exePath, err := os.Executable(); err == nil {
		exeDir := filepath.Dir(exePath)
		if exeDir != "." {
			searchDirs = append(searchDirs, exeDir)
		}
	}

	// 1. .env を探索して環境変数に読み込み（既存環境変数は上書きしない）
	for _, dir := range searchDirs {
		envPath := filepath.Join(dir, ".env")
		if fileExists(envPath) {
			_ = godotenv.Load(envPath)
		}
	}

	// 2. GOOGLE_APPLICATION_CREDENTIALS の解決
	creds := os.Getenv("GOOGLE_APPLICATION_CREDENTIALS")
	if creds == "" || !fileExists(creds) {
		for _, dir := range searchDirs {
			if found := findServiceAccountKeyInDir(dir); found != "" {
				creds = found
				os.Setenv("GOOGLE_APPLICATION_CREDENTIALS", creds)
				break
			}
		}
	}

	// 3. プロジェクトIDの解決（ハードコードフォールバックせず明示指定・認証情報からの取得を要求）
	pid := customProject
	if pid == "" {
		pid = os.Getenv("GCP_PROJECT_ID")
	}
	if pid == "" && creds != "" && fileExists(creds) {
		if p, err := extractProjectID(creds); err == nil && p != "" {
			pid = p
		}
	}

	return creds, pid
}

func fileExists(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && !fi.IsDir()
}

func findServiceAccountKeyInDir(dir string) string {
	candidates, _ := filepath.Glob(filepath.Join(dir, "daytrade-agent-*.json"))
	more, _ := filepath.Glob(filepath.Join(dir, "*credential*.json"))
	candidates = append(candidates, more...)
	sort.Strings(candidates)

	seen := make(map[string]bool, len(candidates))
	var valid []string
	for _, candidate := range candidates {
		if seen[candidate] {
			continue
		}
		seen[candidate] = true
		if isServiceAccountKeyFile(candidate) {
			valid = append(valid, candidate)
		}
	}
	if len(valid) > 1 {
		slog.Warn("⚠️ 複数のGCPサービスアカウントキーが検出されました。意図しないプロジェクトへの送信を防ぐため GOOGLE_APPLICATION_CREDENTIALS の明示指定を推奨します",
			slog.Int("count", len(valid)),
			slog.String("selected", valid[0]),
		)
	}
	if len(valid) > 0 {
		return valid[0]
	}
	return ""
}

func readBoundedJSON(jsonPath string, maxBytes int64) ([]byte, error) {
	f, err := os.Open(jsonPath)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(io.LimitReader(f, maxBytes))
}

func isServiceAccountKeyFile(jsonPath string) bool {
	data, err := readBoundedJSON(jsonPath, 1<<20)
	if err != nil {
		return false
	}
	var sa struct {
		Type        string `json:"type"`
		ClientEmail string `json:"client_email"`
		PrivateKey  string `json:"private_key"`
	}
	if err := json.Unmarshal(data, &sa); err != nil {
		return false
	}
	return sa.Type == "service_account" && sa.ClientEmail != "" && sa.PrivateKey != ""
}

func extractProjectID(jsonPath string) (string, error) {
	data, err := readBoundedJSON(jsonPath, 1<<20)
	if err != nil {
		return "", err
	}
	var sa struct {
		ProjectID string `json:"project_id"`
	}
	if err := json.Unmarshal(data, &sa); err != nil {
		return "", err
	}
	return sa.ProjectID, nil
}

func dirExists(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && fi.IsDir()
}

// resolveTelemetryDir は対象日のテレメトリログディレクトリ (logs/YYYYMMDD) を解決します。
func resolveTelemetryDir(customLogsDir, reportFilePath, reportDate string) string {
	dateCompact := strings.ReplaceAll(reportDate, "-", "")

	if customLogsDir != "" {
		if dateCompact != "" {
			sub := filepath.Join(customLogsDir, dateCompact)
			if dirExists(sub) {
				return sub
			}
		}
		if dirExists(customLogsDir) {
			return customLogsDir
		}
		return ""
	}

	if dateCompact == "" {
		return ""
	}

	candidates := []string{
		filepath.Join(".", "logs", dateCompact),
	}

	// レポートファイルが <root>/data/reports/daily_YYYY-MM-DD.json の構成なら <root>/logs/YYYYMMDD も探索
	if reportFilePath != "" {
		absReport, err := filepath.Abs(reportFilePath)
		if err == nil {
			reportsDir := filepath.Dir(absReport)
			dataDir := filepath.Dir(reportsDir)
			rootDir := filepath.Dir(dataDir)
			candidates = append(candidates,
				filepath.Join(rootDir, "logs", dateCompact),
				filepath.Join(dataDir, "logs", dateCompact),
			)
		}
	}

	if exePath, err := os.Executable(); err == nil {
		candidates = append(candidates, filepath.Join(filepath.Dir(exePath), "logs", dateCompact))
	}

	for _, c := range candidates {
		if dirExists(c) {
			return c
		}
	}
	return ""
}

func printReportSummary(r *report.DailyReport) {
	fmt.Println()
	fmt.Println("================ [日次レポート概要] ================")
	fmt.Printf(" 日付       : %s\n", r.Date)
	fmt.Printf(" 更新日時   : %s\n", r.UpdatedAt.Format(time.RFC3339))
	fmt.Printf(" 総取引回数 : %d 回 (勝: %d, 負: %d, 分: %d)\n",
		r.Total.Trades, r.Total.Wins, r.Total.Losses, r.Total.Draws)
	fmt.Printf(" 勝率       : %.1f %%\n", r.Total.WinRate)
	fmt.Printf(" 実現損益   : %.1f 円\n", r.Total.RealizedPnL)
	fmt.Printf(" 含み損益   : %.1f 円\n", r.Total.UnrealizedPnL)
	fmt.Printf(" 合計損益   : %.1f 円\n", r.Total.TotalPnL)
	fmt.Printf(" 銘柄数     : %d 件\n", len(r.Symbols))
	fmt.Printf(" 戦略数     : %d 件\n", len(r.Strats))
	if r.Execution != nil {
		ex := r.Execution
		fmt.Println(" ---------------- [エッジ / 執行品質] ----------------")
		fmt.Printf(" PF / RR    : %.2f / %.2f (期待値: %+.2f bps / %+.0f 円)\n",
			ex.ProfitFactor, ex.PayoffRatio, ex.EdgeBps, ex.AvgPnL)
		fmt.Printf(" スリッページ: 中央値 %+.2f bps / 平均 %+.2f bps (約定 %d 件)\n",
			ex.SlippageMedianBps, ex.SlippageAvgBps, ex.Fills)
		fmt.Printf(" レイテンシ  : 中央値 %.0f ms / 平均 %.0f ms\n",
			ex.LatencyMedianMs, ex.LatencyAvgMs)
	}
	fmt.Println("===================================================")
	fmt.Println()
}
