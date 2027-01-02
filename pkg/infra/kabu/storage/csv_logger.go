package storage

import (
	"encoding/csv"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/r-umemoto/trading-bot/pkg/domain/tick"
)

var csvJSTLocation = func() *time.Location {
	if loc, err := time.LoadLocation("Asia/Tokyo"); err == nil {
		return loc
	}
	return time.FixedZone("Asia/Tokyo", 9*60*60)
}()

// CSVLogger はTickデータを非同期でCSVに書き込むための構造体です
type CSVLogger struct {
	tickChan  chan tick.Tick
	done      chan struct{}
	mu        sync.RWMutex
	closed    bool
	closeOnce sync.Once
	file      *os.File
	writer    *csv.Writer
	dropped   atomic.Uint64
}

// NewCSVLogger は指定した銘柄・日付のCSVファイルを作成し、ロガーを初期化します
func NewCSVLogger(symbol string, date string, outputDir string) (*CSVLogger, error) {
	// ディレクトリが存在しない場合は作成
	if err := os.MkdirAll(outputDir, 0755); err != nil {
		return nil, err
	}

	// ファイル名は "7203_20260311.csv" のような形式
	filename := fmt.Sprintf("%s_%s.csv", symbol, date)
	filepath := filepath.Join(outputDir, filename)

	// ファイルを追記モードで開く（存在しない場合は作成）
	file, err := os.OpenFile(filepath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
	if err != nil {
		return nil, err
	}

	writer := csv.NewWriter(file)

	// ファイルが空（新規作成）の場合はヘッダーを書き込む
	stat, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return nil, err
	}
	if stat.Size() == 0 {
		header := []string{
			"Time", "Symbol", "Price", "TradingVolume", "VWAP",
			"BestAskPrice", "BestAskQty", "BestBidPrice", "BestBidQty",
		}
		// 板10本分（2〜10本目）を追加
		for i := 2; i <= 10; i++ {
			header = append(header, fmt.Sprintf("Ask%dP", i), fmt.Sprintf("Ask%dQ", i))
			header = append(header, fmt.Sprintf("Bid%dP", i), fmt.Sprintf("Bid%dQ", i))
		}
		header = append(header,
			"CurrentPriceStatus", "CurrentPriceChangeStatus",
			"OpeningPrice", "PreviousClose", "TradingValue",
			"MarketOrderSellQty", "MarketOrderBuyQty",
			"OverSellQty", "UnderBuyQty",
		)
		if err := writer.Write(header); err != nil {
			_ = file.Close()
			return nil, err
		}
		writer.Flush()
		if err := writer.Error(); err != nil {
			_ = file.Close()
			return nil, err
		}
	}

	logger := &CSVLogger{
		tickChan: make(chan tick.Tick, 10000), // バッファサイズ1万（急激なTick流入に備える）
		done:     make(chan struct{}),
		file:     file,
		writer:   writer,
	}

	// バックグラウンドで書き込み処理を開始
	go logger.startWriting()

	return logger, nil
}

// Log はTickデータをチャネルに非ブロッキングで送信します（Close 済みやキュー満杯時はブロックせず安全にスキップします）。
func (l *CSVLogger) Log(t tick.Tick) {
	l.mu.RLock()
	defer l.mu.RUnlock()
	if l.closed {
		return
	}
	select {
	case l.tickChan <- t:
	default:
		if n := l.dropped.Add(1); n == 1 || n%1000 == 0 {
			slog.Warn("⚠️ [CSVLogger] キュー満杯のためTick記録をドロップしました",
				slog.String("symbol", t.Symbol),
				slog.Uint64("dropped_total", n),
			)
		}
	}
}

// DroppedCount はキュー満杯によりドロップされたTick件数を返します。
func (l *CSVLogger) DroppedCount() uint64 {
	return l.dropped.Load()
}

// startWriting はチャネルからデータを受け取り、バッファリングしつつ定期的にフラッシュしてファイルへ書き込みます
func (l *CSVLogger) startWriting() {
	defer close(l.done)
	flushTicker := time.NewTicker(1 * time.Second)
	defer flushTicker.Stop()
	dirty := false

	writeRecord := func(t tick.Tick) {
		record := []string{
			t.CurrentPriceTime.In(csvJSTLocation).Format("15:04:05.000"), // JST固定でミリ秒まで記録
			t.Symbol,
			strconv.FormatFloat(t.Price, 'f', -1, 64),
			strconv.FormatFloat(t.TradingVolume, 'f', -1, 64),
			strconv.FormatFloat(t.VWAP, 'f', -1, 64),
			strconv.FormatFloat(t.BestAsk.Price, 'f', -1, 64),
			strconv.FormatFloat(t.BestAsk.Qty, 'f', -1, 64),
			strconv.FormatFloat(t.BestBid.Price, 'f', -1, 64),
			strconv.FormatFloat(t.BestBid.Qty, 'f', -1, 64),
		}

		// 板10本の記録（2〜10本目）
		// 本番の MarketGateway.toTick は SellBoard[0]/BuyBoard[0] に最良気配（Sell1/Buy1）を含む10本を格納するため、
		// BestAsk/BestBid と重複している場合（寄前・ストップ高安等で Price==0 かつ 10本配列のケース含む）は
		// index 1..9 (2〜10本目) を出力して段ズレ・10本目欠落を防ぐ。
		sellOffset := 0
		if len(t.SellBoard) > 0 &&
			(t.BestAsk.Price > 0 || t.BestAsk.Qty > 0 || len(t.SellBoard) >= 10) &&
			t.SellBoard[0].Price == t.BestAsk.Price && t.SellBoard[0].Qty == t.BestAsk.Qty {
			sellOffset = 1
		}
		buyOffset := 0
		if len(t.BuyBoard) > 0 &&
			(t.BestBid.Price > 0 || t.BestBid.Qty > 0 || len(t.BuyBoard) >= 10) &&
			t.BuyBoard[0].Price == t.BestBid.Price && t.BuyBoard[0].Qty == t.BestBid.Qty {
			buyOffset = 1
		}

		for i := 0; i < 9; i++ {
			askP, askQ, bidP, bidQ := 0.0, 0.0, 0.0, 0.0
			if idx := i + sellOffset; idx < len(t.SellBoard) {
				askP, askQ = t.SellBoard[idx].Price, t.SellBoard[idx].Qty
			}
			if idx := i + buyOffset; idx < len(t.BuyBoard) {
				bidP, bidQ = t.BuyBoard[idx].Price, t.BuyBoard[idx].Qty
			}
			record = append(record, strconv.FormatFloat(askP, 'f', -1, 64), strconv.FormatFloat(askQ, 'f', -1, 64))
			record = append(record, strconv.FormatFloat(bidP, 'f', -1, 64), strconv.FormatFloat(bidQ, 'f', -1, 64))
		}

		record = append(record,
			strconv.Itoa(int(t.CurrentPriceStatus)),
			string(t.CurrentPriceChangeStatus),
			strconv.FormatFloat(t.OpeningPrice, 'f', -1, 64),
			strconv.FormatFloat(t.PreviousClose, 'f', -1, 64),
			strconv.FormatFloat(t.TradingValue, 'f', -1, 64),
			strconv.FormatFloat(t.MarketOrderSellQty, 'f', -1, 64),
			strconv.FormatFloat(t.MarketOrderBuyQty, 'f', -1, 64),
			strconv.FormatFloat(t.OverSellQty, 'f', -1, 64),
			strconv.FormatFloat(t.UnderBuyQty, 'f', -1, 64),
		)

		_ = l.writer.Write(record)
		dirty = true
	}

	for {
		select {
		case t, ok := <-l.tickChan:
			if !ok {
				if dirty {
					l.writer.Flush()
				}
				return
			}
			writeRecord(t)
		case <-flushTicker.C:
			if dirty {
				l.writer.Flush()
				dirty = false
			}
		}
	}
}

// Close はキューに残ったTickをすべて書き終えてからファイルを安全に閉じます
func (l *CSVLogger) Close() {
	l.closeOnce.Do(func() {
		l.mu.Lock()
		l.closed = true
		close(l.tickChan)
		l.mu.Unlock()
		<-l.done
		l.writer.Flush()
		_ = l.file.Close()
	})
}
