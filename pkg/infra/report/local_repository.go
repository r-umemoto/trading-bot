package report

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/r-umemoto/trading-bot/pkg/domain/report"
)

func validateReportDate(date string) error {
	if _, err := time.Parse("2006-01-02", date); err != nil {
		return fmt.Errorf("invalid report date %q (expected YYYY-MM-DD): %w", date, err)
	}
	if filepath.Base(date) != date {
		return fmt.Errorf("invalid report date %q: path separator not allowed", date)
	}
	return nil
}

type LocalRepository struct {
	outputDir string
}

func NewLocalRepository(outputDir string) *LocalRepository {
	return &LocalRepository{outputDir: outputDir}
}

func (l *LocalRepository) Save(ctx context.Context, r *report.DailyReport) error {
	if r == nil {
		return fmt.Errorf("daily report is nil")
	}
	if err := validateReportDate(r.Date); err != nil {
		return err
	}
	if err := os.MkdirAll(l.outputDir, 0755); err != nil {
		return err
	}

	filePath := filepath.Join(l.outputDir, "daily_"+r.Date+".json")
	data, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return err
	}

	// 一時ファイルへ書き出してから os.Rename でアトミックに置換し、中断時の破損JSON生成を防ぐ
	tmpFile, err := os.CreateTemp(l.outputDir, "daily_"+r.Date+"_*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmpFile.Name()
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.Remove(tmpPath)
		}
	}()

	if _, err := tmpFile.Write(data); err != nil {
		_ = tmpFile.Close()
		return err
	}
	if err := tmpFile.Chmod(0644); err != nil {
		_ = tmpFile.Close()
		return err
	}
	if err := tmpFile.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, filePath); err != nil {
		return err
	}
	cleanupTmp = false
	return nil
}

func (l *LocalRepository) Load(ctx context.Context, date string) (*report.DailyReport, error) {
	if err := validateReportDate(date); err != nil {
		return nil, err
	}
	filePath := filepath.Join(l.outputDir, "daily_"+date+".json")
	return LoadFromFile(filePath)
}

// LoadFromFile は指定されたファイルパスからDailyReportを読み込みます。
func LoadFromFile(filePath string) (*report.DailyReport, error) {
	data, err := os.ReadFile(filePath)
	if err != nil {
		return nil, err
	}

	var r report.DailyReport
	if err := json.Unmarshal(data, &r); err != nil {
		return nil, err
	}

	return &r, nil
}
