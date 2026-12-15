package storage_test

import (
	"encoding/csv"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/r-umemoto/trading-bot/pkg/domain/tick"
	"github.com/r-umemoto/trading-bot/pkg/infra/kabu/storage"
)

func TestCSVLogger(t *testing.T) {
	tempDir := t.TempDir()

	symbol := "7203"
	date := "20260610"

	logger, err := storage.NewCSVLogger(symbol, date, tempDir)
	if err != nil {
		t.Fatalf("failed to create CSVLogger: %v", err)
	}

	testTick := tick.Tick{
		Symbol:            symbol,
		Price:             2500.5,
		TradingVolume:     100000,
		VWAP:              2499.8,
		CurrentPriceTime:  time.Date(2026, 6, 10, 9, 0, 5, 123000000, time.Local),
		BestAsk:           tick.FirstQuote{Price: 2501.0, Qty: 500},
		BestBid:           tick.FirstQuote{Price: 2500.0, Qty: 800},
		SellBoard:         []tick.Quote{{Price: 2502.0, Qty: 300}},
		BuyBoard:          []tick.Quote{{Price: 2499.0, Qty: 400}},
		CurrentPriceStatus: tick.PRICE_STATUS_CURRENT,
		CurrentPriceChangeStatus: tick.PRICE_CHANGE_UP,
		OpeningPrice:      2480.0,
		PreviousClose:     2470.0,
		TradingValue:      250000000.0,
		MarketOrderSellQty: 1000,
		MarketOrderBuyQty:  1200,
		OverSellQty:        5000,
		UnderBuyQty:        6000,
	}

	logger.Log(testTick)

	// Wait a moment for background goroutine to process the tick
	time.Sleep(50 * time.Millisecond)
	logger.Close()

	// Verify the file content
	expectedFile := filepath.Join(tempDir, symbol+"_"+date+".csv")
	file, err := os.Open(expectedFile)
	if err != nil {
		t.Fatalf("failed to open generated CSV file: %v", err)
	}
	defer file.Close()

	reader := csv.NewReader(file)
	
	// Read header
	header, err := reader.Read()
	if err != nil {
		t.Fatalf("failed to read header: %v", err)
	}
	if len(header) == 0 || header[0] != "Time" {
		t.Errorf("unexpected header: %v", header)
	}

	// Read record
	record, err := reader.Read()
	if err != nil {
		t.Fatalf("failed to read record: %v", err)
	}

	if len(record) != len(header) {
		t.Errorf("record column count %d does not match header column count %d", len(record), len(header))
	}

	// Verify crucial fields
	if record[0] != "09:00:05.123" {
		t.Errorf("expected time '09:00:05.123', got: %s", record[0])
	}
	if record[1] != symbol {
		t.Errorf("expected symbol '%s', got: %s", symbol, record[1])
	}
	if record[2] != "2500.5" {
		t.Errorf("expected price '2500.5', got: %s", record[2])
	}
}

func TestCSVLogger_EmptyDirectoryError(t *testing.T) {
	// Trying to write to a path where a file already exists instead of directory
	tempFile, err := os.CreateTemp("", "csv_logger_err")
	if err != nil {
		t.Fatalf("failed to create temp file: %v", err)
	}
	defer os.Remove(tempFile.Name())
	tempFile.Close()

	// Passing tempFile's path as output directory should fail because MkdirAll will fail or opening file inside it will fail
	_, err = storage.NewCSVLogger("7203", "20260610", tempFile.Name())
	if err == nil {
		t.Fatal("expected NewCSVLogger to fail when outputDir is an existing file")
	}
}

func TestCSVLogger_AppendMode(t *testing.T) {
	tempDir := t.TempDir()
	symbol := "7203"
	date := "20260610"

	// 1. Write first tick
	logger1, err := storage.NewCSVLogger(symbol, date, tempDir)
	if err != nil {
		t.Fatalf("failed to create logger1: %v", err)
	}
	tick1 := tick.Tick{Symbol: symbol, Price: 100}
	logger1.Log(tick1)
	time.Sleep(50 * time.Millisecond)
	logger1.Close()

	// 2. Write second tick using append
	logger2, err := storage.NewCSVLogger(symbol, date, tempDir)
	if err != nil {
		t.Fatalf("failed to create logger2: %v", err)
	}
	tick2 := tick.Tick{Symbol: symbol, Price: 200}
	logger2.Log(tick2)
	time.Sleep(50 * time.Millisecond)
	logger2.Close()

	// 3. Read back
	expectedFile := filepath.Join(tempDir, symbol+"_"+date+".csv")
	file, err := os.Open(expectedFile)
	if err != nil {
		t.Fatalf("failed to open file: %v", err)
	}
	defer file.Close()

	reader := csv.NewReader(file)
	// Header
	_, _ = reader.Read()

	// Record 1
	rec1, err := reader.Read()
	if err != nil {
		t.Fatalf("failed to read rec1: %v", err)
	}
	if rec1[2] != "100" {
		t.Errorf("expected 100, got %s", rec1[2])
	}

	// Record 2
	rec2, err := reader.Read()
	if err != nil {
		t.Fatalf("failed to read rec2: %v", err)
	}
	if rec2[2] != "200" {
		t.Errorf("expected 200, got %s", rec2[2])
	}

	// Should be no more records
	_, err = reader.Read()
	if err != io.EOF {
		t.Errorf("expected EOF, got: %v", err)
	}
}

func TestCSVLogger_CloseDrainsAllTicks(t *testing.T) {
	tempDir := t.TempDir()
	logger, err := storage.NewCSVLogger("all", "20261125", tempDir)
	if err != nil {
		t.Fatalf("failed to create CSVLogger: %v", err)
	}

	const totalTicks = 200
	for i := 0; i < totalTicks; i++ {
		logger.Log(tick.Tick{
			Symbol:           "7203",
			Price:            float64(2500 + i),
			CurrentPriceTime: time.Date(2026, 11, 25, 15, 29, 59, i*1000000, time.Local),
		})
	}
	// Sleep なしで即 Close しても全件書き込まれていること
	logger.Close()
	// 2重 Close でもパニックしないこと
	logger.Close()

	file, err := os.Open(filepath.Join(tempDir, "all_20261125.csv"))
	if err != nil {
		t.Fatalf("failed to open CSV: %v", err)
	}
	defer file.Close()

	records, err := csv.NewReader(file).ReadAll()
	if err != nil {
		t.Fatalf("failed to read CSV: %v", err)
	}
	// ヘッダー1行 + totalTicks行
	if len(records) != totalTicks+1 {
		t.Fatalf("expected %d rows (including header), got %d", totalTicks+1, len(records))
	}
}

func TestCSVLogger_LogAfterClose_NoPanic(t *testing.T) {
	tempDir := t.TempDir()
	logger, err := storage.NewCSVLogger("all", "20261126", tempDir)
	if err != nil {
		t.Fatalf("failed to create CSVLogger: %v", err)
	}

	logger.Close()
	// Close 後の Log 呼び出しがパニックせず安全に無視されること
	logger.Log(tick.Tick{
		Symbol:           "7203",
		Price:            2500,
		CurrentPriceTime: time.Now(),
	})
}

func TestCSVLogger_FullTenLevelBoard_NoBestQuoteDuplication(t *testing.T) {
	tempDir := t.TempDir()
	logger, err := storage.NewCSVLogger("5016", "20261208", tempDir)
	if err != nil {
		t.Fatalf("failed to create CSVLogger: %v", err)
	}

	// MarketGateway.toTick と同じく SellBoard/BuyBoard に 1本目〜10本目（計10要素）を格納したTick
	sellBoard := make([]tick.Quote, 10)
	buyBoard := make([]tick.Quote, 10)
	for i := 0; i < 10; i++ {
		sellBoard[i] = tick.Quote{Price: 2001 + float64(i), Qty: float64((i + 1) * 100)}
		buyBoard[i] = tick.Quote{Price: 2000 - float64(i), Qty: float64((i + 1) * 1000)}
	}

	logger.Log(tick.Tick{
		Symbol:           "5016",
		Price:            2000,
		CurrentPriceTime: time.Date(2026, 12, 8, 9, 5, 0, 0, time.Local),
		BestAsk:          tick.FirstQuote{Price: sellBoard[0].Price, Qty: sellBoard[0].Qty},
		BestBid:          tick.FirstQuote{Price: buyBoard[0].Price, Qty: buyBoard[0].Qty},
		SellBoard:        sellBoard,
		BuyBoard:         buyBoard,
	})
	logger.Close()

	file, err := os.Open(filepath.Join(tempDir, "5016_20261208.csv"))
	if err != nil {
		t.Fatalf("failed to open CSV: %v", err)
	}
	defer file.Close()

	records, err := csv.NewReader(file).ReadAll()
	if err != nil {
		t.Fatalf("failed to read CSV: %v", err)
	}
	if len(records) != 2 {
		t.Fatalf("expected 2 rows (header + 1 record), got %d", len(records))
	}
	rec := records[1]

	// BestAsk (cols 5,6) = 2001 / 100, BestBid (cols 7,8) = 2000 / 1000
	if rec[5] != "2001" || rec[6] != "100" || rec[7] != "2000" || rec[8] != "1000" {
		t.Fatalf("unexpected best quotes: %v", rec[5:9])
	}
	// Ask2 (cols 9,10) = 2002 / 200 (Sell1の重複ではないこと), Bid2 (cols 11,12) = 1999 / 2000
	if rec[9] != "2002" || rec[10] != "200" || rec[11] != "1999" || rec[12] != "2000" {
		t.Fatalf("expected Ask2/Bid2 to be level 2 without duplication, got %v", rec[9:13])
	}
	// Ask10 (cols 41,42) = 2010 / 1000 (10本目が欠落していないこと), Bid10 (cols 43,44) = 1991 / 10000
	if rec[41] != "2010" || rec[42] != "1000" || rec[43] != "1991" || rec[44] != "10000" {
		t.Fatalf("expected Ask10/Bid10 to be level 10, got %v", rec[41:45])
	}
}

func TestCSVLogger_PreOpenZeroBestQuote_TenLevelBoardNoShift(t *testing.T) {
	tempDir := t.TempDir()
	logger, err := storage.NewCSVLogger("5016", "20261209", tempDir)
	if err != nil {
		t.Fatalf("failed to create CSVLogger: %v", err)
	}

	// 寄前・ストップ高安のように Sell1/Buy1 が Price=0 かつ 2〜10本目に指値が入っている10本板
	sellBoard := make([]tick.Quote, 10)
	buyBoard := make([]tick.Quote, 10)
	sellBoard[0] = tick.Quote{Price: 0, Qty: 0}
	buyBoard[0] = tick.Quote{Price: 0, Qty: 0}
	for i := 1; i < 10; i++ {
		sellBoard[i] = tick.Quote{Price: 2000 + float64(i), Qty: float64(i * 100)}
		buyBoard[i] = tick.Quote{Price: 2000 - float64(i), Qty: float64(i * 1000)}
	}

	logger.Log(tick.Tick{
		Symbol:           "5016",
		Price:            0,
		CurrentPriceTime: time.Date(2026, 12, 9, 8, 55, 0, 0, time.Local),
		BestAsk:          tick.FirstQuote{Price: 0, Qty: 0},
		BestBid:          tick.FirstQuote{Price: 0, Qty: 0},
		SellBoard:        sellBoard,
		BuyBoard:         buyBoard,
	})
	logger.Close()

	file, err := os.Open(filepath.Join(tempDir, "5016_20261209.csv"))
	if err != nil {
		t.Fatalf("failed to open CSV: %v", err)
	}
	defer file.Close()

	records, err := csv.NewReader(file).ReadAll()
	if err != nil {
		t.Fatalf("failed to read CSV: %v", err)
	}
	rec := records[1]

	// Ask2/Bid2 に 2本目（2001/100, 1999/1000）がズレずに記録されていること
	if rec[9] != "2001" || rec[10] != "100" || rec[11] != "1999" || rec[12] != "1000" {
		t.Fatalf("expected Ask2/Bid2 to be level 2 even when BestAsk/BestBid is 0, got %v", rec[9:13])
	}
	// Ask10/Bid10 に 10本目（2009/900, 1991/9000）が欠落せず記録されていること
	if rec[41] != "2009" || rec[42] != "900" || rec[43] != "1991" || rec[44] != "9000" {
		t.Fatalf("expected Ask10/Bid10 to be level 10, got %v", rec[41:45])
	}
}
