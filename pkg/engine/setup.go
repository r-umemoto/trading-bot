package engine

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/r-umemoto/trading-bot/pkg/config"
	"github.com/r-umemoto/trading-bot/pkg/domain/market"
	"github.com/r-umemoto/trading-bot/pkg/domain/report"
	"github.com/r-umemoto/trading-bot/pkg/domain/sniper"
	"github.com/r-umemoto/trading-bot/pkg/domain/sniper/strategy"
	"github.com/r-umemoto/trading-bot/pkg/domain/symbol"
	"github.com/r-umemoto/trading-bot/pkg/domain/tick"
	"github.com/r-umemoto/trading-bot/pkg/infra/kabu"
	"github.com/r-umemoto/trading-bot/pkg/infra/kabu/api"
	"github.com/r-umemoto/trading-bot/pkg/infra/logger"
	reportinfra "github.com/r-umemoto/trading-bot/pkg/infra/report"
	"github.com/r-umemoto/trading-bot/pkg/portfolio"
	"github.com/r-umemoto/trading-bot/pkg/usecase"
)

// BuildEngine は、システム全体を俯瞰する「目次」です
func BuildEngine(ctx context.Context, cfg *config.AppConfig, targets []portfolio.SymbolTarget, opTargets []portfolio.OperationTarget) (*Engine, error) {
	// 1. インフラ層の構築（泥臭い設定はすべてここへ）
	gateway, err := buildInfrastructure(cfg)
	if err != nil {
		return nil, err
	}

	// 2. 監視リスト (WatchTarget) の自動構築
	watchList, err := BuildWatchListFromOperations(ctx, gateway, targets, opTargets)
	if err != nil {
		return nil, err
	}

	// 3. ドメイン層（スナイパー）の配備（DataPoolはGatewayから直接もらう！）
	snipers, cleanups, err := deploySnipers(watchList, gateway.DataPool())
	if err != nil {
		if closer, ok := gateway.(interface{ Close() }); ok {
			closer.Close()
		}
		return nil, fmt.Errorf("スナイパーの配備に失敗: %w", err)
	}
	// Gateway が内部に保持する CSVLogger 等もシャットダウン完了時に確実にフラッシュ・クローズする
	if closer, ok := gateway.(interface{ Close() }); ok {
		cleanups = append(cleanups, closer.Close)
	}
	// BuildEngine の後続処理が失敗した場合に、確保済みの AsyncWriter / ファイルディスクリプタ等を確実に解放する
	buildSucceeded := false
	defer func() {
		if !buildSucceeded {
			for _, cleanup := range cleanups {
				if cleanup != nil {
					cleanup()
				}
			}
		}
	}()

	// 4. 作戦（Operation）の構築
	operations := BuildOperationsFromConfigs(gateway.DataPool(), snipers, opTargets, nil)

	// 作戦で使用されている銘柄のセットを作成
	activeOpSymbols := make(map[string]bool)
	for _, op := range opTargets {
		if sym, ok := op.Params["symbol"].(string); ok {
			activeOpSymbols[sym] = true
		}
		if symA, ok := op.Params["symbol_a"].(string); ok {
			activeOpSymbols[symA] = true
		}
		if symB, ok := op.Params["symbol_b"].(string); ok {
			activeOpSymbols[symB] = true
		}
	}

	var allWatchTargets []symbol.WatchTarget
	for _, t := range targets {
		if !t.Enabled {
			continue
		}
		detail, err := gateway.GetSymbol(ctx, t.Symbol, t.Exchange)
		if err != nil {
			if activeOpSymbols[t.Symbol] {
				return nil, fmt.Errorf("作戦対象銘柄の情報取得に失敗 (%s): %w", t.Symbol, err)
			}
			slog.Warn("⚠️ 観測用ベンチ銘柄の情報取得に失敗したためスキップします", slog.String("symbol", t.Symbol), slog.Any("error", err))
			continue
		}
		allWatchTargets = append(allWatchTargets, symbol.WatchTarget{
			Detail:   detail,
			Exchange: t.Exchange,
		})
	}

	reportRepo := buildReportRepository(ctx)

	tradeUC := usecase.NewTradeUseCase(operations, gateway, reportRepo)
	systemUC := usecase.NewSystemUseCase(allWatchTargets, operations, gateway)
	handler := usecase.NewUseCaseHandler(systemUC, tradeUC)

	// 5. エンジンの完成
	buildSucceeded = true
	return NewEngine(handler, cleanups...), nil
}

// buildReportRepository はローカルJSONの成績保存リポジトリを構築します。
// （※Firestore等へのアップロードは別実行ファイル cmd/reporter が担当します）
func buildReportRepository(ctx context.Context) report.Repository {
	reportRepo := reportinfra.NewLocalRepository("./data/reports")
	slog.Info("💾 [SETUP] ローカルJSON成績保存リポジトリを初期化しました (./data/reports)")
	return reportRepo
}

// ---------------------------------------------------------
// ▼ ここから下は「下請け工場（プライベート関数）」に押し込む
// ---------------------------------------------------------

// BuildWatchListFromOperations はマスタ登録情報と作戦設定を突合し、監視すべき WatchTarget リストを自動構築します。
// 本番Bot（pkg/engine）とバックテストランナー（pkg/runner）の双方から共通利用されます。
func BuildWatchListFromOperations(
	ctx context.Context,
	gateway market.MarketGateway,
	targets []portfolio.SymbolTarget,
	opTargets []portfolio.OperationTarget,
) ([]symbol.WatchTarget, error) {
	// 有効化されたマスタ銘柄マップの構築
	enabledAssets := make(map[string]portfolio.SymbolTarget)
	for _, t := range targets {
		if t.Enabled {
			enabledAssets[t.Symbol] = t
		}
	}

	var watchList []symbol.WatchTarget

	for _, op := range opTargets {
		switch op.Type {
		case "default":
			symbolCode, _ := op.Params["symbol"].(string)
			strategiesRaw, _ := op.Params["strategies"].([]interface{})
			strategyParams, _ := op.Params["strategy_params"].(map[string]interface{})

			asset, ok := enabledAssets[symbolCode]
			if !ok {
				slog.Warn("作戦で使用される銘柄が無効またはマスタ未登録です。作戦をスキップします", slog.String("opID", op.ID), slog.String("symbol", symbolCode))
				continue
			}

			detail, err := gateway.GetSymbol(ctx, symbolCode, asset.Exchange)
			if err != nil {
				return nil, err
			}

			for _, stratRaw := range strategiesRaw {
				stratName, _ := stratRaw.(string)
				var params interface{}
				if strategyParams != nil {
					params = strategyParams[stratName]
				}

				watchList = append(watchList, symbol.WatchTarget{
					Detail:       detail,
					StrategyName: stratName,
					Exchange:     asset.Exchange,
					Params:       params,
				})
			}

		case "pair_trading":
			symbolA, _ := op.Params["symbol_a"].(string)
			symbolB, _ := op.Params["symbol_b"].(string)

			assetA, okA := enabledAssets[symbolA]
			assetB, okB := enabledAssets[symbolB]
			if !okA || !okB {
				slog.Warn("ペアトレードに必要な銘柄が無効またはマスタ未登録です。作戦をスキップします", slog.String("opID", op.ID), slog.String("symbolA", symbolA), slog.String("symbolB", symbolB))
				continue
			}

			detailA, err := gateway.GetSymbol(ctx, symbolA, assetA.Exchange)
			if err != nil {
				return nil, err
			}
			detailB, err := gateway.GetSymbol(ctx, symbolB, assetB.Exchange)
			if err != nil {
				return nil, err
			}

			watchList = append(watchList, symbol.WatchTarget{
				Detail:       detailA,
				StrategyName: "pair_trading",
				Exchange:     assetA.Exchange,
				Params:       op.Params,
			})
			watchList = append(watchList, symbol.WatchTarget{
				Detail:       detailB,
				StrategyName: "pair_trading",
				Exchange:     assetB.Exchange,
				Params:       op.Params,
			})
		}
	}

	return watchList, nil
}

// BuildOperationsFromConfigs はデプロイされたスナイパーを作戦構成に従って適切にグループ化・割り当てし、Operation一覧を構築します。
// clockFunc が非 nil の場合は、生成したすべての SniperNest にシミュレーション用時計を注入します（バックテスト用）。
func BuildOperationsFromConfigs(
	dataPool tick.DataPool,
	snipers []*sniper.Sniper,
	opTargets []portfolio.OperationTarget,
	clockFunc func() time.Time,
) []sniper.Operation {
	var operations []sniper.Operation
	snipersBySymbol := make(map[string][]*sniper.Sniper)
	pairSnipersBySymbol := make(map[string][]*sniper.Sniper)

	for _, s := range snipers {
		if s.Strategy.Name() == "InstructionStrategy" {
			pairSnipersBySymbol[s.Detail.Code] = append(pairSnipersBySymbol[s.Detail.Code], s)
		} else {
			snipersBySymbol[s.Detail.Code] = append(snipersBySymbol[s.Detail.Code], s)
		}
	}

	newNest := func(symCode string, symSnipers []*sniper.Sniper) *sniper.SniperNest {
		nest := buildNestHelper(symCode, symSnipers)
		if clockFunc != nil {
			nest.SetClock(clockFunc)
		}
		return nest
	}

	// operations.json から明示的に Operation を組み立てる
	for _, op := range opTargets {
		switch op.Type {
		case "default":
			symbolCode, _ := op.Params["symbol"].(string)
			symSnipers, ok := snipersBySymbol[symbolCode]
			if ok && len(symSnipers) > 0 {
				nest := newNest(symbolCode, symSnipers)
				operations = append(operations, sniper.NewDefaultOperation(op.ID, nest))
				delete(snipersBySymbol, symbolCode)
			}

		case "pair_trading":
			symbolA, _ := op.Params["symbol_a"].(string)
			symbolB, _ := op.Params["symbol_b"].(string)
			threshold, _ := op.Params["threshold"].(float64)
			qty, _ := op.Params["qty"].(float64)

			listA := pairSnipersBySymbol[symbolA]
			listB := pairSnipersBySymbol[symbolB]

			if len(listA) > 0 && len(listB) > 0 {
				sniperA := listA[0]
				pairSnipersBySymbol[symbolA] = listA[1:]
				sniperB := listB[0]
				pairSnipersBySymbol[symbolB] = listB[1:]

				nestA := newNest(symbolA, []*sniper.Sniper{sniperA})
				nestB := newNest(symbolB, []*sniper.Sniper{sniperB})

				stratA := sniperA.Strategy.(*sniper.InstructionStrategy)
				stratB := sniperB.Strategy.(*sniper.InstructionStrategy)

				pairOp := sniper.NewPairTradingOperation(
					op.ID, nestA, nestB, stratA, stratB, dataPool, threshold, qty, sniperA.Logger,
				)
				operations = append(operations, pairOp)

				slog.Info("ペアトレード作戦を構築しました", slog.String("opID", op.ID), slog.String("symbolA", symbolA), slog.String("symbolB", symbolB))
			} else {
				slog.Warn("ペアトレードに必要なスナイパーが不足しています", slog.String("symbolA", symbolA), slog.String("symbolB", symbolB))
			}
		}
	}

	// 未配備の「はぐれスナイパー」を自動救済するフォールバック配備（セーフティネット）
	for symbol, symSnipers := range snipersBySymbol {
		nest := newNest(symbol, symSnipers)
		opID := fmt.Sprintf("FallbackOp_%s", symbol)
		operations = append(operations, sniper.NewDefaultOperation(opID, nest))
		slog.Warn("作戦に未登録のスナイパーをフォールバック作戦として自動配備しました", slog.String("symbol", symbol))
	}

	return operations
}

func buildWatchListFromOperations(
	ctx context.Context,
	gateway market.MarketGateway,
	targets []portfolio.SymbolTarget,
	opTargets []portfolio.OperationTarget,
) ([]symbol.WatchTarget, error) {
	return BuildWatchListFromOperations(ctx, gateway, targets, opTargets)
}

func buildOperationsFromConfigs(
	dataPool tick.DataPool,
	snipers []*sniper.Sniper,
	opTargets []portfolio.OperationTarget,
) []sniper.Operation {
	return BuildOperationsFromConfigs(dataPool, snipers, opTargets, nil)
}

// ---------------------------------------------------------
// ▼ ここから下は「下請け工場（プライベート関数）」に押し込む
// ---------------------------------------------------------

func buildInfrastructure(cfg *config.AppConfig) (market.MarketGateway, error) {
	if cfg.BrokerType != "kabu" {
		return nil, fmt.Errorf("未対応のブローカーです: %s", cfg.BrokerType)
	}

	client := api.NewKabuClient(cfg.Kabu)
	if err := client.GetToken(); err != nil {
		return nil, fmt.Errorf("トークン取得エラー: %w", err)
	}

	wsURL := BuildWebSocketURL(cfg.Kabu.APIURL)
	wsClient := api.NewWSClient(wsURL)

	// 統合された KabuMarket を生成
	marketGateway := kabu.NewMarketGateway(client, wsClient)

	return marketGateway, nil
}

// BuildWebSocketURL は REST API のベース URL から WebSocket エンドポイント URL を構築します。
func BuildWebSocketURL(apiURL string) string {
	trimmed := strings.TrimRight(strings.TrimSpace(apiURL), "/")
	switch {
	case strings.HasPrefix(trimmed, "https://"):
		return "wss://" + strings.TrimPrefix(trimmed, "https://") + "/websocket"
	case strings.HasPrefix(trimmed, "http://"):
		return "ws://" + strings.TrimPrefix(trimmed, "http://") + "/websocket"
	default:
		return trimmed + "/websocket"
	}
}

func deploySnipers(watchList []symbol.WatchTarget, dataPool tick.DataPool) ([]*sniper.Sniper, []func(), error) {
	var snipers []*sniper.Sniper
	var cleanups []func()

	// ログディレクトリの準備（JST固定）
	jst := time.FixedZone("JST", 9*60*60)
	logDir := filepath.Join("logs", time.Now().In(jst).Format("20060102"))
	if err := os.MkdirAll(logDir, 0755); err != nil {
		return nil, nil, fmt.Errorf("ログディレクトリの作成に失敗: %w", err)
	}

	runCleanups := func() {
		for _, fn := range cleanups {
			if fn != nil {
				fn()
			}
		}
	}

	for _, t := range watchList {
		factory, err := strategy.GetFactory(t.StrategyName)
		if err != nil {
			runCleanups()
			return nil, nil, fmt.Errorf("戦略 '%s' が見つかりません: %w", t.StrategyName, err)
		}

		st := factory.NewStrategy(t.Detail, dataPool, t.Params)
		policy := factory.CreateExecutionPolicy(t.Params)

		// 銘柄別の非同期ロガーを生成（メインループをディスクI/Oから分離）
		logPath := filepath.Join(logDir, fmt.Sprintf("%s_%s.jsonl", t.Detail.Code, t.StrategyName))
		f, err := os.OpenFile(logPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
		if err != nil {
			runCleanups()
			return nil, nil, fmt.Errorf("取引ログファイル (%s) の作成に失敗しました: %w", logPath, err)
		}

		asyncWriter := logger.NewAsyncWriter(f, 8192)
		cleanups = append(cleanups, func() {
			_ = asyncWriter.Close()
		})
		analysisLogger := slog.New(slog.NewJSONHandler(asyncWriter, nil))

		sniperID := fmt.Sprintf("%s_%s", t.StrategyName, t.Detail.Code)
		s := sniper.NewSniper(sniperID, t.Detail, st, policy, t.Exchange, analysisLogger)
		snipers = append(snipers, s)
	}

	return snipers, cleanups, nil
}

func buildNestHelper(symCode string, symSnipers []*sniper.Sniper) *sniper.SniperNest {
	if len(symSnipers) > 0 {
		return sniper.NewSniperNest(symCode, symSnipers[0].Detail, symSnipers, symSnipers[0].Logger)
	}
	return sniper.NewSniperNest(symCode, symbol.Symbol{Code: symCode}, symSnipers, nil)
}


