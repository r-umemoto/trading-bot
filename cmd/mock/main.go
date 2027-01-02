package main

import (
	"encoding/csv"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

var (
	csvPath       string
	lastPrices    = make(map[string]float64)
	lastPricesMu  sync.RWMutex
)

func main() {
	flag.StringVar(&csvPath, "csv", "", "配信用のCSVファイルパス")
	flag.Parse()

	// エンドポイントのルーティング
	http.HandleFunc("/kabusapi/websocket", handleWebSocket)
	http.HandleFunc("/kabusapi/token", handleToken)
	http.HandleFunc("/kabusapi/positions", handlePositions)
	http.HandleFunc("/kabusapi/sendorder", handleSendOrder)
	http.HandleFunc("/kabusapi/orders", handleOrders)
	http.HandleFunc("/kabusapi/cancelorder", handleCancelOrder)
	http.HandleFunc("/kabusapi/register", handleRegister)
	http.HandleFunc("/kabusapi/unregister/all", handleUnregisterAll)
	http.HandleFunc("/kabusapi/symbol/", handleSymbol)
	http.HandleFunc("/kabusapi/board/", handleBoard)

	port := ":18082"
	fmt.Printf("[Mock] サーバー起動: ポート%sで待機中...\n", port)
	if csvPath != "" {
		fmt.Printf("[Mock] CSV配信モード: %s\n", csvPath)
	}

	if err := http.ListenAndServe(port, nil); err != nil {
		log.Fatal("サーバー起動エラー:", err)
	}
}

var upgrader = websocket.Upgrader{
	CheckOrigin: func(r *http.Request) bool {
		return true
	},
}

// 1. WebSocket配信用ハンドラー
func handleWebSocket(w http.ResponseWriter, r *http.Request) {
	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		log.Println("アップグレードエラー:", err)
		return
	}
	defer conn.Close()

	fmt.Println("[Mock] 🎯 ボットからのWebSocket接続を受け付けました！")

	if csvPath != "" {
		streamCSV(conn)
		return
	}

	streamDummy(conn)
}

func streamCSV(conn *websocket.Conn) {
	file, err := os.Open(csvPath)
	if err != nil {
		log.Printf("CSVファイルオープンエラー: %v\n", err)
		return
	}
	defer file.Close()

	reader := csv.NewReader(file)
	header, err := reader.Read()
	if err != nil {
		return
	}

	colIdx := make(map[string]int, len(header))
	for i, col := range header {
		colIdx[strings.ToLower(strings.TrimSpace(col))] = i
	}
	findCol := func(fallback int, names ...string) int {
		for _, name := range names {
			if idx, ok := colIdx[name]; ok {
				return idx
			}
		}
		return fallback
	}

	statusIdx := findCol(9, "currentpricestatus", "current_price_status")
	changeStatusIdx := findCol(10, "currentpricechangestatus", "current_price_change_status")
	openingIdx := findCol(11, "openingprice", "opening_price")
	prevCloseIdx := findCol(-1, "previousclose", "previous_close")
	tradingValueIdx := findCol(12, "tradingvalue", "trading_value")
	mktSellIdx := findCol(13, "marketordersellqty", "market_order_sell_qty")
	mktBuyIdx := findCol(14, "marketorderbuyqty", "market_order_buy_qty")
	overSellIdx := findCol(15, "oversellqty", "over_sell_qty")
	underBuyIdx := findCol(16, "underbuyqty", "under_buy_qty")

	var lastSecond string
	for {
		record, err := reader.Read()
		if err == io.EOF {
			log.Println("[Mock] CSV配信完了 (EOF)")
			break
		}
		if err != nil {
			log.Printf("CSV読み取りエラー: %v\n", err)
			break
		}
		if len(record) < 9 {
			continue
		}

		// 時刻(HH:MM:SS.mmm)から秒(HH:MM:SS)の部分を取り出す
		currentTime := record[0]
		currentSecond := currentTime
		if len(currentTime) >= 8 {
			currentSecond = currentTime[:8]
		}

		// 秒が変わったら1秒待機する
		if lastSecond != "" && currentSecond != lastSecond {
			time.Sleep(1 * time.Second)
		}
		lastSecond = currentSecond

		// CSVレコードからJSONメッセージを組み立て
		price, _ := strconv.ParseFloat(record[2], 64)
		lastPricesMu.Lock()
		lastPrices[record[1]] = price
		lastPricesMu.Unlock()

		volume, _ := strconv.ParseFloat(record[3], 64)
		vwap, _ := strconv.ParseFloat(record[4], 64)
		askPrice, _ := strconv.ParseFloat(record[5], 64)
		askQty, _ := strconv.ParseFloat(record[6], 64)
		bidPrice, _ := strconv.ParseFloat(record[7], 64)
		bidQty, _ := strconv.ParseFloat(record[8], 64)

		msg := map[string]interface{}{
			"Symbol":           record[1],
			"CurrentPrice":     price,
			"TradingVolume":    volume,
			"VWAP":             vwap,
			"CurrentPriceTime": time.Now().Format(time.RFC3339),
			"Sell1":            map[string]interface{}{"Price": askPrice, "Qty": askQty},
			"Buy1":             map[string]interface{}{"Price": bidPrice, "Qty": bidQty},
		}

		// 54列フォーマットの2〜10本目板情報
		if len(record) >= 45 {
			for i := 0; i < 9; i++ {
				base := 9 + (i * 4)
				aP, _ := strconv.ParseFloat(record[base], 64)
				aQ, _ := strconv.ParseFloat(record[base+1], 64)
				bP, _ := strconv.ParseFloat(record[base+2], 64)
				bQ, _ := strconv.ParseFloat(record[base+3], 64)
				msg[fmt.Sprintf("Sell%d", i+2)] = map[string]interface{}{"Price": aP, "Qty": aQ}
				msg[fmt.Sprintf("Buy%d", i+2)] = map[string]interface{}{"Price": bP, "Qty": bQ}
			}
		}

		// ステータス・四本値等（ヘッダー位置に基づいて取得）
		if statusIdx >= 0 && statusIdx < len(record) {
			status, _ := strconv.Atoi(record[statusIdx])
			msg["CurrentPriceStatus"] = status
		}
		if changeStatusIdx >= 0 && changeStatusIdx < len(record) {
			msg["CurrentPriceChangeStatus"] = record[changeStatusIdx]
		}
		if openingIdx >= 0 && openingIdx < len(record) {
			val, _ := strconv.ParseFloat(record[openingIdx], 64)
			msg["OpeningPrice"] = val
		}
		if prevCloseIdx >= 0 && prevCloseIdx < len(record) {
			val, _ := strconv.ParseFloat(record[prevCloseIdx], 64)
			msg["PreviousClose"] = val
		}
		if tradingValueIdx >= 0 && tradingValueIdx < len(record) {
			val, _ := strconv.ParseFloat(record[tradingValueIdx], 64)
			msg["TradingValue"] = val
		}
		if mktSellIdx >= 0 && mktSellIdx < len(record) {
			val, _ := strconv.ParseFloat(record[mktSellIdx], 64)
			msg["MarketOrderSellQty"] = val
		}
		if mktBuyIdx >= 0 && mktBuyIdx < len(record) {
			val, _ := strconv.ParseFloat(record[mktBuyIdx], 64)
			msg["MarketOrderBuyQty"] = val
		}
		if overSellIdx >= 0 && overSellIdx < len(record) {
			val, _ := strconv.ParseFloat(record[overSellIdx], 64)
			msg["OverSellQty"] = val
		}
		if underBuyIdx >= 0 && underBuyIdx < len(record) {
			val, _ := strconv.ParseFloat(record[underBuyIdx], 64)
			msg["UnderBuyQty"] = val
		}

		jsonData, _ := json.Marshal(msg)
		if err := conn.WriteMessage(websocket.TextMessage, jsonData); err != nil {
			break
		}
		fmt.Printf("🌊 モック相場(CSV): %s %s %.1f (Ask:%.1f, Bid:%.1f)\n", record[1], record[0], price, askPrice, bidPrice)
	}
}

func streamDummy(conn *websocket.Conn) {

	// より現実的な変動をするモックの価格データ（数円〜数十円の範囲で動く）
	priceWave := []float64{
		4000.0, 3998.0, 3995.0,
		3990.0, // 🎯 [シナリオ1] LimitBuy(3990円以下) が発動
		3988.0, 3985.0, 3980.0, 3975.0,
		3970.0, 3965.0, 3975.0, // 底を打って上がり始める
		3985.0,
		3998.0, // 🎯 [シナリオ2] 利確など
		4000.0, 4005.0,
	}

	tick := 0

	// 動的な計算のための累積値（日産用）
	var nissanTotalVolume float64
	var nissanSumPriceVolume float64

	// 動的な計算のための累積値（SBG用）
	var sbgTotalVolume float64
	var sbgSumPriceVolume float64

	for {
		// 配列のインデックスをループさせる
		currentPrice := priceWave[tick%len(priceWave)]
		lastPricesMu.Lock()
		lastPrices["7201"] = currentPrice
		lastPrices["9434"] = currentPrice
		lastPricesMu.Unlock()

		// ランダムな出来高（今回は簡単のために価格変動時に100〜500株の約定があったことにする擬似ロジック）
		// ここではモックなので固定の擬似乱数的な変動として、インデックスを利用しつつ多少ばらけさせます
		var volumeAdded float64 = float64(100 + (tick%5)*100)

		// 日産用の累積を更新
		nissanTotalVolume += volumeAdded
		nissanSumPriceVolume += currentPrice * volumeAdded
		var nissanVWAP float64 = currentPrice
		if nissanTotalVolume > 0 {
			nissanVWAP = nissanSumPriceVolume / nissanTotalVolume
		}

		// PushMessageの組み立て
		msg := map[string]interface{}{
			"Symbol":           "7201",
			"SymbolName":       "nissan",
			"CurrentPrice":     currentPrice,
			"VWAP":             nissanVWAP,
			"TradingVolume":    nissanTotalVolume,
			"CurrentPriceTime": time.Now().Format(time.RFC3339),
		}
		jsonData, _ := json.Marshal(msg)
		if err := conn.WriteMessage(websocket.TextMessage, jsonData); err != nil {
			break
		}
		fmt.Printf("🌊 モック相場変動: %+v \n", msg)

		// ソフトバンク用の累積を更新（少し違う動きにするためvolumeAddedを変える）
		volSBG := volumeAdded * 1.5
		sbgTotalVolume += volSBG
		sbgSumPriceVolume += currentPrice * volSBG
		var sbgVWAP float64 = currentPrice
		if sbgTotalVolume > 0 {
			sbgVWAP = sbgSumPriceVolume / sbgTotalVolume
		}

		msg2 := map[string]interface{}{
			"Symbol":           "9434",
			"SymbolName":       "softbank",
			"CurrentPrice":     currentPrice,
			"VWAP":             sbgVWAP,
			"TradingVolume":    sbgTotalVolume,
			"CurrentPriceTime": time.Now().Format(time.RFC3339),
		}
		jsonData2, _ := json.Marshal(msg2)
		if err := conn.WriteMessage(websocket.TextMessage, jsonData2); err != nil {
			break
		}
		fmt.Printf("🌊 モック相場変動: %+v \n", msg2)

		tick++
		time.Sleep(1 * time.Second) // 1秒ごとに価格を更新
	}
}

// 2. トークン発行用のダミーハンドラー
func handleToken(w http.ResponseWriter, r *http.Request) {
	fmt.Println("[Mock] 🔑 トークン発行リクエストを受信しました")

	// API仕様通りのJSONを返す
	response := map[string]interface{}{
		"ResultCode": 0,
		"Token":      "mock_token_99999",
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(response)
}

// 1. 固定で返していた建玉データを「書き換え可能な変数」として外に出す
var mockStateMu sync.RWMutex

var mockPositions = []map[string]interface{}{
	{
		"ExecutionID":     "exec_001",
		"Exchange":        1,
		"AccountType":     4,
		"Symbol":          "7201",
		"SymbolName":      "sbg",
		"Side":            "2",
		"MarginTradeType": 3,
		"LeavesQty":       100.0, // 👈 最初は100株持っている
		"HoldQty":         100.0,
		"Price":           4000.0,
	},
}

var mockOrders = []map[string]interface{}{}

// 3. 建玉一覧取得用のダミーハンドラー
func handlePositions(w http.ResponseWriter, r *http.Request) {
	fmt.Println("[Mock] 📦 建玉照会リクエストを受信しました")

	mockStateMu.RLock()
	defer mockStateMu.RUnlock()
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(mockPositions)
}

// cmd/mock/main.go の handleSendOrder 関数を修正
func handleSendOrder(w http.ResponseWriter, r *http.Request) {
	fmt.Println("\n[Mock] 🔫 注文(SendOrder)リクエストを受信しました！")

	// 1. ボットから送られてきた注文データ（JSON）を読み解く
	var req struct {
		Symbol         string  `json:"Symbol"`
		Side           string  `json:"Side"` // "1": 売, "2": 買
		Qty            float64 `json:"Qty"`
		Price          float64 `json:"Price"`
		FrontOrderType int     `json:"FrontOrderType"`
		AccountType    int32   `json:"AccountType"`
		CashMargin     int     `json:"CashMargin"` // 信用区分 (2: 信用新規, 3: 信用返済)
	}

	if err := json.NewDecoder(r.Body).Decode(&req); err == nil {
		actionStr := "不明"
		switch req.Side {
		case "1":
			actionStr = "売"
		case "2":
			actionStr = "買"
		}
		fmt.Printf("[Mock] 注文内容: 【%s】 信用区分(CashMargin): %d, 銘柄: %s, 数量: %.0f株, 価格%.0f\n", actionStr, req.CashMargin, req.Symbol, req.Qty, req.Price)

		// 成行注文 (Price == 0) の場合、最新価格を適用する
		orderPrice := req.Price
		if orderPrice == 0 {
			lastPricesMu.RLock()
			orderPrice = lastPrices[req.Symbol]
			lastPricesMu.RUnlock()
			if orderPrice == 0 {
				orderPrice = 1000.0 // デフォルトのフォールバック価格
			}
		}

		// 2. 建玉の管理
		// 信用区分 CashMargin: 2=信用新規(Entry), 3=信用返済(Exit)
		mockStateMu.Lock()
		if req.CashMargin == 2 {
			// 新規建て（ロング/ショート）
			mockPositions = append(mockPositions, map[string]interface{}{
				"ExecutionID":     fmt.Sprintf("exec_%d", time.Now().UnixNano()),
				"Symbol":          req.Symbol,
				"SymbolName":      "シミュレーション銘柄",
				"LeavesQty":       req.Qty,
				"HoldQty":         req.Qty,
				"Price":           orderPrice,
				"Side":            req.Side, // "2"なら買い建玉(ロング), "1"なら売り建玉(ショート)
				"AccountType":     req.AccountType,
				"MarginTradeType": 3,
			})
			fmt.Printf("[Mock] 📈 %s の新規建玉（Side: %s）が %.0f株 追加されました (価格: %.1f)\n", req.Symbol, req.Side, req.Qty, orderPrice)
		} else if req.CashMargin == 3 {
			// 返済（決済）
			// 買い戻し(Side: "2")なら対象はショート建玉(Side: "1")
			// 転売返済(Side: "1")なら対象はロング建玉(Side: "2")
			targetSide := "2"
			if req.Side == "2" {
				targetSide = "1"
			}

			var newPositions []map[string]interface{}
			qtyToReduce := req.Qty

			for _, pos := range mockPositions {
				posSymbol := pos["Symbol"].(string)
				posSide := pos["Side"].(string)

				if posSymbol == req.Symbol && posSide == targetSide && qtyToReduce > 0 {
					currentQty := pos["LeavesQty"].(float64)
					if currentQty > qtyToReduce {
						pos["LeavesQty"] = currentQty - qtyToReduce
						pos["HoldQty"] = currentQty - qtyToReduce
						qtyToReduce = 0
						newPositions = append(newPositions, pos)
						fmt.Printf("[Mock] 📉 %s の建玉（Side: %s）が %.0f株 に減りました（一部決済）。\n", req.Symbol, targetSide, pos["LeavesQty"])
					} else {
						qtyToReduce -= currentQty
						fmt.Printf("[Mock] 🗑️ %s の建玉（Side: %s）がゼロになったため削除しました（完全決済）。\n", req.Symbol, targetSide)
					}
				} else {
					newPositions = append(newPositions, pos)
				}
			}
			mockPositions = newPositions
		} else {
			// 現物等のフォールバック
			if req.Side == "2" {
				mockPositions = append(mockPositions, map[string]interface{}{
					"ExecutionID":     fmt.Sprintf("exec_%d", time.Now().UnixNano()),
					"Symbol":          req.Symbol,
					"SymbolName":      "シミュレーション銘柄",
					"LeavesQty":       req.Qty,
					"HoldQty":         req.Qty,
					"Price":           orderPrice,
					"Side":            "2",
					"AccountType":     req.AccountType,
					"MarginTradeType": 3,
				})
			}
		}

		// 3. 注文履歴の追加
		uniqueID := fmt.Sprintf("mock_order_%d", time.Now().UnixNano())
		response := map[string]interface{}{
			"Result":  0,
			"OrderId": uniqueID,
		}

		uniqueExID := fmt.Sprintf("mock_order_ex_%d", time.Now().UnixNano())

		mockOrders = append(mockOrders, map[string]interface{}{
			"ID":          uniqueID,
			"Symbol":      req.Symbol,
			"State":       3,
			"Side":        req.Side,
			"CumQty":      req.Qty,
			"OrderQty":    req.Qty,
			"AccountType": req.AccountType,
			"Details": []map[string]interface{}{{
				"Price":        orderPrice,
				"Qty":          req.Qty,
				"ExecutionID":  uniqueExID,
				"ExecutionDay": time.Now().Format(time.RFC3339),
				"RecType":      8,
			}},
		})
		mockStateMu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(response)
	} else {
		fmt.Printf("[Mock] ⚠️ リクエストの解析に失敗しました: %v\n", err)
	}
}

// mock_server/main.go に追記

// 5. 注文照会(Orders)用のダミーハンドラー
func handleOrders(w http.ResponseWriter, r *http.Request) {
	fmt.Println("[Mock] 📋 注文照会(Orders)リクエストを受信しました")

	mockStateMu.RLock()
	defer mockStateMu.RUnlock()
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(mockOrders)
}

// 6. キャンセル(CancelOrder)用のダミーハンドラー
func handleCancelOrder(w http.ResponseWriter, r *http.Request) {
	fmt.Println("[Mock] 🛑 注文取消(Cancel)リクエストを受信しました！")

	var req struct {
		OrderID string `json:"OrderId"` // 取消したい注文の受付番号
	}

	response := map[string]interface{}{
		"Result":  1,
		"OrderId": "",
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err == nil {
		mockStateMu.Lock()
		for i := range mockOrders {
			if id, ok := mockOrders[i]["ID"].(string); ok && id == req.OrderID {
				mockOrders[i]["State"] = 5 // STATE_FINISHED
				details, _ := mockOrders[i]["Details"].([]map[string]interface{})
				details = append(details, map[string]interface{}{
					"RecType":      6, // RECTYPE_CANCELED
					"ExecutionDay": time.Now().Format(time.RFC3339),
				})
				mockOrders[i]["Details"] = details
				break
			}
		}
		mockStateMu.Unlock()

		response = map[string]interface{}{
			"Result":  0,
			"OrderId": req.OrderID,
		}
	} else {
		fmt.Println("[Mock] ⚠️ 注文取消(Cancel)失敗")
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(response)
}

func handleRegister(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Symbols []map[string]interface{} `json:"Symbols"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)

	response := map[string]interface{}{
		"RegistList": req.Symbols,
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(response)
}

func handleUnregisterAll(w http.ResponseWriter, r *http.Request) {
	response := map[string]interface{}{
		"RegistList": []interface{}{},
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(response)
}

func parseSymbolAndExchange(path, prefix string) (string, int) {
	raw := strings.TrimPrefix(path, prefix)
	parts := strings.SplitN(raw, "@", 2)
	sym := parts[0]
	ex := 1
	if len(parts) == 2 {
		if v, err := strconv.Atoi(parts[1]); err == nil {
			ex = v
		}
	}
	return sym, ex
}

func handleSymbol(w http.ResponseWriter, r *http.Request) {
	sym, ex := parseSymbolAndExchange(r.URL.Path, "/kabusapi/symbol/")
	response := map[string]interface{}{
		"Symbol":          sym,
		"SymbolName":      "Mock " + sym,
		"Exchange":        ex,
		"PriceRangeGroup": "10000",
		"UpperLimit":      100000.0,
		"LowerLimit":      1.0,
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(response)
}

func handleBoard(w http.ResponseWriter, r *http.Request) {
	sym, ex := parseSymbolAndExchange(r.URL.Path, "/kabusapi/board/")
	lastPricesMu.RLock()
	price := lastPrices[sym]
	lastPricesMu.RUnlock()
	if price <= 0 {
		price = 1000.0
	}
	response := map[string]interface{}{
		"Symbol":           sym,
		"SymbolName":       "Mock " + sym,
		"Exchange":         ex,
		"CurrentPrice":     price,
		"CurrentPriceTime": time.Now().Format(time.RFC3339),
		"PreviousClose":    price,
		"OpeningPrice":     price,
		"VWAP":             price,
		"TradingVolume":    1000.0,
		"Sell1":            map[string]interface{}{"Price": price + 1, "Qty": 100.0},
		"Buy1":             map[string]interface{}{"Price": price, "Qty": 100.0},
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(response)
}
