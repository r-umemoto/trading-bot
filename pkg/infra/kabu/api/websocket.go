// websocket.go
package api

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/gorilla/websocket"
)

const (
	defaultWSHandshakeTimeout = 10 * time.Second
	defaultWSReadTimeout      = 60 * time.Second
	defaultWSPingInterval     = 20 * time.Second
	defaultWSWriteTimeout     = 5 * time.Second
)

// WSClient はWebSocket通信を管理する構造体です
type WSClient struct {
	URL          string
	ReadTimeout  time.Duration // 0 の場合は defaultWSReadTimeout (60s)
	PingInterval time.Duration // 0 の場合は defaultWSPingInterval (20s)
}

// NewWSClient はWebSocketクライアントを生成します
func NewWSClient(url string) *WSClient {
	return &WSClient{
		URL:          url,
		ReadTimeout:  defaultWSReadTimeout,
		PingInterval: defaultWSPingInterval,
	}
}

// PushMessage はWebSocket経由で受信する時価・板情報メッセージです
// REST APIの BoardResponse と共通の構造を持ちます
type PushMessage BoardResponse

// Listen はサーバーに接続し、受信したデータをチャネル(ch)に流し続けます。
// この関数はGoroutineで非同期に実行されることを想定しています。
func (w *WSClient) Listen(ctx context.Context, ch chan<- PushMessage) error {
	readTimeout := w.ReadTimeout
	if readTimeout <= 0 {
		readTimeout = defaultWSReadTimeout
	}
	pingInterval := w.PingInterval
	if pingInterval <= 0 {
		pingInterval = defaultWSPingInterval
	}
	if pingInterval >= readTimeout {
		pingInterval = readTimeout / 2
		if pingInterval <= 0 {
			pingInterval = time.Millisecond
		}
	}

	// 1. サーバーへ接続（Context キャンセル・ハンドシェイクタイムアウト対応）
	slog.Info("WebSocket接続開始", slog.String("url", w.URL))
	dialer := websocket.Dialer{
		Proxy:            http.ProxyFromEnvironment,
		HandshakeTimeout: defaultWSHandshakeTimeout,
	}
	conn, _, err := dialer.DialContext(ctx, w.URL, nil)
	if err != nil {
		return fmt.Errorf("WebSocket接続エラー: %w", err)
	}
	defer conn.Close()
	slog.Info("WebSocket接続成功！価格の監視をスタートします")

	// ハーフオープン切断検知用の ReadDeadline と Pong ハンドラを設定
	if err := conn.SetReadDeadline(time.Now().Add(readTimeout)); err != nil {
		return fmt.Errorf("WebSocket ReadDeadline設定エラー: %w", err)
	}
	conn.SetPongHandler(func(string) error {
		return conn.SetReadDeadline(time.Now().Add(readTimeout))
	})

	// contextキャンセル監視および定期Ping送信用のGoroutine
	done := make(chan struct{})
	defer close(done)
	go func() {
		pingTicker := time.NewTicker(pingInterval)
		defer pingTicker.Stop()
		for {
			select {
			case <-ctx.Done():
				_ = conn.Close()
				return
			case <-done:
				return
			case <-pingTicker.C:
				if err := conn.WriteControl(websocket.PingMessage, nil, time.Now().Add(defaultWSWriteTimeout)); err != nil {
					_ = conn.Close()
					return
				}
			}
		}
	}()

	// 2. データの受信ループ（切断またはReadTimeout超過まで無限ループ）
	for {
		_, message, err := conn.ReadMessage()
		if err != nil {
			select {
			case <-ctx.Done():
				return ctx.Err()
			default:
				return fmt.Errorf("WebSocket読み取りエラー (切断されました): %w", err)
			}
		}
		// メッセージ受信ごとに ReadDeadline を延長
		_ = conn.SetReadDeadline(time.Now().Add(readTimeout))

		// 3. 受け取ったJSONを構造体に変換
		var pushMsg PushMessage
		if err := json.Unmarshal(message, &pushMsg); err != nil {
			slog.Warn("WebSocket JSONパースエラー", slog.Any("error", err))
			continue // エラーが起きても止まらずに次のデータを待つ
		}

		// 4. 解析したデータをチャネルを通じてメインロジックへ送る
		select {
		case <-ctx.Done():
			return ctx.Err()
		case ch <- pushMsg:
		}
	}
}
