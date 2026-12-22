package api

type ExchangeType int32

// ExchageType は後方互換性のための型エイリアスです。新規コードでは ExchangeType を使用してください。
type ExchageType = ExchangeType

const (
	EXCHANGE_TYPE_TOSHO     ExchangeType = 1
	EXCHANGE_TYPE_TOSHO_PLS ExchangeType = 27
	EXCHANGE_TYPE_TOSHO_SOR ExchangeType = 9
)

type Side string

const (
	SIDE_BUY  Side = "2"
	SIDE_SELL Side = "1"
)

// product: "0":すべて, "1":現物, "2":信用, "3":先物, "4":オプション
type ProductType string

const (
	ProductAll    ProductType = "0" // すべて (0)
	ProductCash   ProductType = "1" // 現物（1）
	ProductMargin ProductType = "2" // 信用 (2)
	ProductFuture ProductType = "3" // 先物（3）
	ProductOption ProductType = "4" // オプション（4）
)
