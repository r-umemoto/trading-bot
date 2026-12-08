package report

import (
	"context"
	"time"
)

type AggregatedPerformance struct {
	Name          string  `json:"name" firestore:"name"`
	Trades        int     `json:"trades" firestore:"trades"`
	Wins          int     `json:"wins" firestore:"wins"`
	Losses        int     `json:"losses" firestore:"losses"`
	Draws         int     `json:"draws" firestore:"draws"`
	WinRate       float64 `json:"win_rate" firestore:"win_rate"`
	RealizedPnL   float64 `json:"realized_pnl" firestore:"realized_pnl"`
	UnrealizedPnL float64 `json:"unrealized_pnl" firestore:"unrealized_pnl"`
	TotalPnL      float64 `json:"total_pnl" firestore:"total_pnl"`
}

type ExecutionMetrics struct {
	Fills             int     `json:"fills" firestore:"fills"`
	CompletedTrades   int     `json:"completed_trades" firestore:"completed_trades"`
	SlippageMedianBps float64 `json:"slippage_median_bps" firestore:"slippage_median_bps"`
	SlippageAvgBps    float64 `json:"slippage_avg_bps" firestore:"slippage_avg_bps"`
	LatencyMedianMs   float64 `json:"latency_median_ms" firestore:"latency_median_ms"`
	LatencyAvgMs      float64 `json:"latency_avg_ms" firestore:"latency_avg_ms"`
	ProfitFactor      float64 `json:"profit_factor" firestore:"profit_factor"`
	PayoffRatio       float64 `json:"payoff_ratio" firestore:"payoff_ratio"`
	EdgeBps           float64 `json:"edge_bps" firestore:"edge_bps"`
	AvgPnL            float64 `json:"avg_pnl" firestore:"avg_pnl"`
}

type DailyReport struct {
	Date      string                  `json:"date" firestore:"date"`                               // "YYYY-MM-DD"
	UpdatedAt time.Time               `json:"updated_at" firestore:"updated_at"`                   // 更新日時
	Total     AggregatedPerformance   `json:"total" firestore:"total"`                             // 全体成績
	Symbols   []AggregatedPerformance `json:"symbols" firestore:"symbols"`                         // 銘柄別成績
	Strats    []AggregatedPerformance `json:"strats" firestore:"strats"`                           // ストラテジー別成績
	Combined  []AggregatedPerformance `json:"combined" firestore:"combined"`                       // 銘柄×ストラテジー成績
	Execution *ExecutionMetrics       `json:"execution,omitempty" firestore:"execution,omitempty"` // 執行品質・エッジ指標
}

type Repository interface {
	Save(ctx context.Context, r *DailyReport) error
}
