package runner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/r-umemoto/trading-bot/pkg/config"
	"github.com/r-umemoto/trading-bot/pkg/engine"
	"github.com/r-umemoto/trading-bot/pkg/portfolio"
)

// RunBot はBotの初期化と実行をカプセル化した関数です。
func RunBot() error {
	fmt.Println("システム起動: 初期化プロセスを開始します。")

	// 1. コンテキスト（OSシグナル）の準備
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// 1. 設定の読み込み
	cfg, err := config.Load()
	if err != nil {
		return fmt.Errorf("設定の読み込みに失敗しました: %w", err)
	}

	// 2. ポートフォリオおよび作戦設定の読み込み
	portfolioPath := "configs/portfolio.json"
	if p := os.Getenv("PORTFOLIO_PATH"); p != "" {
		portfolioPath = p
	}
	targets, err := portfolio.LoadFromJSON(portfolioPath)
	if err != nil {
		return fmt.Errorf("ポートフォリオの読み込みに失敗しました: %w", err)
	}

	operationsPath := "configs/operations.json"
	if p := os.Getenv("OPERATIONS_PATH"); p != "" {
		operationsPath = p
	}
	opTargets, err := portfolio.LoadOperationsFromJSON(operationsPath)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("作戦設定(%s)の読み込みに失敗しました: %w", operationsPath, err)
		}
		// operations.json が存在しない場合のみ空としてフォールバック（下位互換性）
		opTargets = nil
	}

	// 2.5 ポートフォリオおよび作戦の整合性バリデーション（API 50銘柄上限、マスタ一致等）
	if err := portfolio.Validate(targets, opTargets); err != nil {
		return fmt.Errorf("設定バリデーションエラー: %w", err)
	}

	// 3. アプリケーションの組み立て
	e, err := engine.BuildEngine(ctx, cfg, targets, opTargets)
	if err != nil {
		return fmt.Errorf("engineの組み立て失敗: %w", err)
	}

	// 5. 実行！（ここでブロックされ、Engineの内部ですべてが回る）
	runErr := e.Run(ctx)

	// 6. 起動完了後に終了した場合は、シャットダウン時の一部エラー（銘柄登録解除失敗等）があっても
	//    当日の取引成績レポートの表示および保存を確実に実行する。
	if e.HasStarted() {
		e.PrintReport(true)
	}

	if runErr != nil {
		return fmt.Errorf("システム異常終了: %w", runErr)
	}

	return nil
}
