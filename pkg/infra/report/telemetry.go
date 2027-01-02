package report

import (
	"bufio"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"sort"

	"github.com/r-umemoto/trading-bot/pkg/domain/report"
)

const (
	// MaxRatioCap は損失ゼロ（全勝）時に Firestore/JSON で表現可能な上限値として使用する比率です。
	MaxRatioCap = 99.99
)

type telemetryEvent struct {
	Msg         string   `json:"msg"`
	FillPrice   float64  `json:"fill_price"`
	Qty         float64  `json:"qty"`
	SlippageBps *float64 `json:"slippage_bps"`
	LatencyMs   *float64 `json:"latency_ms"`
	PnL         float64  `json:"pnl"`
}

// LoadExecutionMetricsFromDir は指定ディレクトリ配下の *_telemetry.jsonl を集計し、
// 執行品質（スリッページ・レイテンシ）および市場エッジ指標（PF・RR・期待値bps）を返します。
// 対象ファイルや約定イベントが存在しない場合は (nil, nil) を返します。
func LoadExecutionMetricsFromDir(logDir string) (*report.ExecutionMetrics, error) {
	if logDir == "" {
		return nil, nil
	}
	fi, err := os.Stat(logDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	if !fi.IsDir() {
		return nil, nil
	}

	files, err := filepath.Glob(filepath.Join(logDir, "*_telemetry.jsonl"))
	if err != nil {
		return nil, err
	}
	if len(files) == 0 {
		return nil, nil
	}
	sort.Strings(files)

	var (
		slips         []float64
		lats          []float64
		pnls          []float64
		wins          []float64
		losses        []float64
		totalNotional float64
		fillCount     int
	)

	for _, fpath := range files {
		if err := parseTelemetryFile(fpath, &slips, &lats, &pnls, &wins, &losses, &totalNotional, &fillCount); err != nil {
			return nil, err
		}
	}

	if fillCount == 0 && len(pnls) == 0 {
		return nil, nil
	}

	var (
		grossWin  float64
		grossLoss float64
		totalPnL  float64
	)
	for _, p := range pnls {
		totalPnL += p
	}
	for _, w := range wins {
		grossWin += w
	}
	for _, l := range losses {
		grossLoss += math.Abs(l)
	}

	pf := 0.0
	if grossLoss > 0 {
		pf = math.Min(grossWin/grossLoss, MaxRatioCap)
	} else if grossWin > 0 {
		pf = MaxRatioCap
	}

	rr := 0.0
	if len(wins) > 0 && len(losses) > 0 {
		avgWin := grossWin / float64(len(wins))
		avgLoss := grossLoss / float64(len(losses))
		if avgLoss > 0 {
			rr = math.Min(avgWin/avgLoss, MaxRatioCap)
		}
	} else if len(wins) > 0 && len(losses) == 0 {
		rr = MaxRatioCap
	}

	edgeBps := 0.0
	if totalNotional > 0 {
		edgeBps = (totalPnL / totalNotional) * 10000.0
	}

	avgPnL := 0.0
	if len(pnls) > 0 {
		avgPnL = totalPnL / float64(len(pnls))
	}

	return &report.ExecutionMetrics{
		Fills:             fillCount,
		CompletedTrades:   len(pnls),
		SlippageMedianBps: round2(median(slips)),
		SlippageAvgBps:    round2(mean(slips)),
		LatencyMedianMs:   round2(median(lats)),
		LatencyAvgMs:      round2(mean(lats)),
		ProfitFactor:      round2(pf),
		PayoffRatio:       round2(rr),
		EdgeBps:           round2(edgeBps),
		AvgPnL:            round2(avgPnL),
	}, nil
}

func parseTelemetryFile(
	fpath string,
	slips *[]float64,
	lats *[]float64,
	pnls *[]float64,
	wins *[]float64,
	losses *[]float64,
	totalNotional *float64,
	fillCount *int,
) error {
	f, err := os.Open(fpath)
	if err != nil {
		return err
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 64*1024), 2*1024*1024)

	var (
		openQty      float64
		openNotional float64
		hasOpenFill  bool
	)
	for scanner.Scan() {
		line := scanner.Bytes()
		if len(line) == 0 {
			continue
		}
		var ev telemetryEvent
		if err := json.Unmarshal(line, &ev); err != nil {
			// 壊れた行はスキップして集計を継続する
			continue
		}

		switch ev.Msg {
		case "STAGE_ACTION_FILL":
			// 複数回の分割エントリー約定を合算保持し、最終約定のみで想定元本が上書きされないようにする
			openQty += math.Abs(ev.Qty)
			openNotional += math.Abs(ev.FillPrice * ev.Qty)
			hasOpenFill = true
			*fillCount++
			if ev.SlippageBps != nil && !math.IsNaN(*ev.SlippageBps) && !math.IsInf(*ev.SlippageBps, 0) {
				*slips = append(*slips, *ev.SlippageBps)
			}
			if ev.LatencyMs != nil && !math.IsNaN(*ev.LatencyMs) && !math.IsInf(*ev.LatencyMs, 0) {
				*lats = append(*lats, *ev.LatencyMs)
			}
		case "STAGE_ACTION_EXIT":
			if !hasOpenFill {
				continue
			}
			*pnls = append(*pnls, ev.PnL)
			if ev.PnL > 0 {
				*wins = append(*wins, ev.PnL)
			} else if ev.PnL < 0 {
				*losses = append(*losses, ev.PnL)
			}
			if ev.Qty > 0 && openQty > 0 {
				closedQty := math.Min(math.Abs(ev.Qty), openQty)
				avgEntry := openNotional / openQty
				notional := avgEntry * closedQty
				if notional > 0 {
					*totalNotional += notional
				}
				openQty -= closedQty
				openNotional -= notional
				if openQty <= 1e-9 {
					openQty = 0
					openNotional = 0
					hasOpenFill = false
				}
			} else {
				// EXIT イベントに qty フィールドが無い場合は全量決済として精算
				if openNotional > 0 {
					*totalNotional += openNotional
				}
				openQty = 0
				openNotional = 0
				hasOpenFill = false
			}
		}
	}

	return scanner.Err()
}

func mean(vals []float64) float64 {
	if len(vals) == 0 {
		return 0
	}
	sum := 0.0
	for _, v := range vals {
		sum += v
	}
	return sum / float64(len(vals))
}

func median(vals []float64) float64 {
	if len(vals) == 0 {
		return 0
	}
	cp := make([]float64, len(vals))
	copy(cp, vals)
	sort.Float64s(cp)
	mid := len(cp) / 2
	if len(cp)%2 == 0 {
		return (cp[mid-1] + cp[mid]) / 2.0
	}
	return cp[mid]
}

func round2(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return 0
	}
	r := math.Round(v*100) / 100
	if r == 0 {
		return 0 // -0.00 を防ぐ
	}
	return r
}
