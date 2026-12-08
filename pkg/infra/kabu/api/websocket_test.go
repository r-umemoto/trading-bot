package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestWSClient_Listen(t *testing.T) {
	// 1. テスト用の WebSocket サーバを起動
	upgrader := websocket.Upgrader{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()

		// テスト用ダミーデータを送信
		dummyMessage := `{"Symbol":"7201","CurrentPrice":4000.0}`
		_ = conn.WriteMessage(websocket.TextMessage, []byte(dummyMessage))

		// クライアント側から切断されるのを待つ
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				break
			}
		}
	}))
	defer server.Close()

	// http:// を ws:// に変換
	wsURL := strings.Replace(server.URL, "http://", "ws://", 1)
	client := NewWSClient(wsURL)

	// 2. テストの実行管理用 Context
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	ch := make(chan PushMessage, 10)

	// 3. 非同期で Listen を開始
	errCh := make(chan error, 1)
	go func() {
		errCh <- client.Listen(ctx, ch)
	}()

	// 4. チャネルからのデータ受信をテスト
	select {
	case msg := <-ch:
		// 送信したダミーデータが正しく Unmarshal されているか検証
		if msg.Symbol != "7201" {
			t.Errorf("expected Symbol 7201, got %s", msg.Symbol)
		}
		if msg.CurrentPrice != 4000.0 {
			t.Errorf("expected CurrentPrice 4000.0, got %f", msg.CurrentPrice)
		}
		// 成功したら Context を即座にキャンセルして Listen を終了させる
		cancel()

	case <-time.After(100 * time.Millisecond):
		t.Fatal("テストタイムアウト: WebSocketメッセージを受信できませんでした")
	}

	// 5. Listen メソッドが正常に（Contextキャンセルで）終了したか確認
	select {
	case err := <-errCh:
		if err != nil && err != context.Canceled {
			t.Errorf("Listen returned unexpected error: %v", err)
		}
	case <-time.After(100 * time.Millisecond):
		t.Error("Listen が Context キャンセル後に即座に終了しませんでした")
	}
}

func TestWSClient_ReadTimeout_DetectsHalfOpenSilentServer(t *testing.T) {
	upgrader := websocket.Upgrader{}
	releaseServer := make(chan struct{})
	defer close(releaseServer)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		// 意図的に ReadMessage を呼ばず（Pongも返さず）、メッセージも送らない無応答状態を再現
		<-releaseServer
	}))
	defer server.Close()

	wsURL := strings.Replace(server.URL, "http://", "ws://", 1)
	client := NewWSClient(wsURL)
	client.ReadTimeout = 120 * time.Millisecond
	client.PingInterval = 40 * time.Millisecond

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	ch := make(chan PushMessage, 1)
	start := time.Now()
	err := client.Listen(ctx, ch)
	if err == nil {
		t.Fatal("expected read timeout error on silent/half-open connection, got nil")
	}
	if time.Since(start) > 1*time.Second {
		t.Fatalf("expected ReadTimeout to trigger promptly, took %v", time.Since(start))
	}
}

func TestWSClient_PingPong_KeepsIdleConnectionAlive(t *testing.T) {
	upgrader := websocket.Upgrader{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		// データメッセージは送らないが、ReadMessage を回すことで gorilla/websocket の標準Pong応答を有効化（昼休み無通信を模擬）
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				break
			}
		}
	}))
	defer server.Close()

	wsURL := strings.Replace(server.URL, "http://", "ws://", 1)
	client := NewWSClient(wsURL)
	client.ReadTimeout = 150 * time.Millisecond
	client.PingInterval = 40 * time.Millisecond

	// ReadTimeout (150ms) より長い 300ms 間、データ無通信でも Pong で接続維持されること
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()

	ch := make(chan PushMessage, 1)
	err := client.Listen(ctx, ch)
	if err != context.DeadlineExceeded {
		t.Fatalf("expected connection to stay alive via Ping/Pong until context deadline, got err=%v", err)
	}
}

func TestWSClient_DialContext_HonorsCanceledContext(t *testing.T) {
	client := NewWSClient("ws://127.0.0.1:1/unreachable")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	ch := make(chan PushMessage, 1)
	if err := client.Listen(ctx, ch); err == nil {
		t.Fatal("expected error when dialing with canceled context")
	}
}
