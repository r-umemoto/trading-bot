package usecase

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/r-umemoto/trading-bot/pkg/domain/market"
	"github.com/r-umemoto/trading-bot/pkg/domain/sniper"
	"github.com/r-umemoto/trading-bot/pkg/domain/symbol"
)

// SystemUseCase はシステムの起動時・終了時のライフサイクル処理を行うユースケースです
type SystemUseCase struct {
	watchTargets []symbol.WatchTarget
	operations   []sniper.Operation
	cleaner      *PositionCleaner
	gateway      market.MarketGateway
}

func NewSystemUseCase(watchTargets []symbol.WatchTarget, operations []sniper.Operation, gateway market.MarketGateway) *SystemUseCase {
	targets := make([]CleanableTarget, len(operations))
	for i, op := range operations {
		targets[i] = op
	}
	return &SystemUseCase{
		watchTargets: watchTargets,
		operations:   operations,
		cleaner:      NewPositionCleaner(targets, gateway),
		gateway:      gateway,
	}
}

// Initialize はシステム起動時の初期クリーンアップと銘柄登録を行います
func (s *SystemUseCase) Initialize(ctx context.Context) error {
	// 1. 起動時のクリーンアップ（残存注文・建玉の強制決済）
	if err := s.cleaner.CleanupOnStartup(ctx); err != nil {
		return err
	}

	// 2. 監視銘柄の登録（異常終了後の再起動で 50 銘柄上限に抵触しないよう事前に登録状態をベストエフォートでリセット）
	fmt.Println("📡 監視銘柄の登録を開始します...")
	if err := s.gateway.UnregisterSymbolAll(ctx); err != nil {
		slog.Warn("⚠️ 起動時の事前銘柄全解除に失敗しましたが登録処理を続行します", slog.Any("error", err))
	}
	var reqs []market.ResisterSymbolRequest
	seen := make(map[string]bool)

	for _, target := range s.watchTargets {
		key := fmt.Sprintf("%s:%d", target.Detail.Code, target.Exchange)
		if seen[key] {
			continue
		}
		reqs = append(reqs, market.ResisterSymbolRequest{
			Symbol:   target.Detail.Code,
			Exchange: target.Exchange,
		})
		seen[key] = true
	}

	if err := s.gateway.RegisterSymbols(ctx, reqs); err != nil {
		return fmt.Errorf("監視銘柄の登録に失敗: %w", err)
	}

	return nil
}

// Listen は市場ゲートウェイのストリーミングを開始します
func (s *SystemUseCase) Listen(ctx context.Context) (*market.MarketChannels, error) {
	return s.gateway.Listen(ctx)
}

// ForceExit はWebSocket受信やTickデータの収集を継続したまま、全スナイパーの取引停止と建玉の全決済を行います
func (s *SystemUseCase) ForceExit(ctx context.Context) error {
	return s.cleaner.CleanAllPositions(ctx)
}

// Shutdown はシステム終了時のポジション全決済と銘柄の全解除を行います
func (s *SystemUseCase) Shutdown(ctx context.Context) error {
	var cleanErr error
	// 1. 撤収・強制終了＆全ポジションのクローズ
	if err := s.cleaner.CleanAllPositions(ctx); err != nil {
		fmt.Printf("⚠️ ポジションクローズ失敗: %v\n", err)
		cleanErr = fmt.Errorf("ポジションクローズ失敗: %w", err)
	}

	// 2. 監視銘柄の全解除を保証
	fmt.Println("\n🧹 監視銘柄の登録を解除中...")
	var unregErr error
	if err := s.gateway.UnregisterSymbolAll(ctx); err != nil {
		unregErr = fmt.Errorf("銘柄登録解除に失敗: %w", err)
	}

	return errors.Join(cleanErr, unregErr)
}



