package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sync"
	"time"
)

const defaultTokenRefreshCooldown = 5 * time.Second

// KabuClient はkabuステーションAPIと通信するためのクライアント構造体です
type KabuClient struct {
	BaseURL              string
	Token                string
	ApiPassword          string
	HTTPClient           *http.Client
	TokenRefreshCooldown time.Duration // HTTP 401時の自動トークン再取得クールダウン（0の場合は5秒）
	tokenMu              sync.RWMutex
	refreshMu            sync.Mutex
	lastRefreshAt        time.Time
}

// NewKabuClient は新しいAPIクライアントを生成するコンストラクタです
func NewKabuClient(config Config) *KabuClient {
	return &KabuClient{
		BaseURL: config.APIURL,
		HTTPClient: &http.Client{
			Timeout: 10 * time.Second, // タイムアウトをデフォルトでDI
		},
		ApiPassword: config.Password,
	}
}

func (c *KabuClient) setToken(token string) {
	c.tokenMu.Lock()
	c.Token = token
	c.tokenMu.Unlock()
}

func (c *KabuClient) getToken() string {
	c.tokenMu.RLock()
	token := c.Token
	c.tokenMu.RUnlock()
	return token
}

// doRequest はすべてのAPI呼び出しの基盤となる内部メソッドです。
// ここでURLの結合と、共通ヘッダー（トークンなど）のセットを必ず行います。
// 稼働中にトークンが失効（HTTP 401）した場合は、クールダウン・排他制御付きで自動的にトークンを再取得し1回だけリトライします。
func (c *KabuClient) doRequest(ctx context.Context, method, endpoint string, body io.Reader) (*http.Response, error) {
	if ctx == nil {
		ctx = context.Background()
	}

	var bodyBytes []byte
	if body != nil {
		var err error
		bodyBytes, err = io.ReadAll(body)
		if err != nil {
			return nil, err
		}
	}

	sendOnce := func() (*http.Response, string, error) {
		var bodyReader io.Reader
		if bodyBytes != nil {
			bodyReader = bytes.NewReader(bodyBytes)
		}
		req, err := http.NewRequestWithContext(ctx, method, c.BaseURL+endpoint, bodyReader)
		if err != nil {
			return nil, "", err
		}
		req.Header.Set("Content-Type", "application/json")
		usedToken := c.getToken()
		if usedToken != "" {
			req.Header.Set("X-API-KEY", usedToken)
		}
		resp, err := c.HTTPClient.Do(req)
		return resp, usedToken, err
	}

	resp, usedToken, err := sendOnce()
	if err != nil {
		return nil, err
	}

	if resp.StatusCode == http.StatusUnauthorized && endpoint != "/token" && c.ApiPassword != "" {
		if c.refreshTokenIfNeeded(ctx, usedToken) {
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			resp, _, err = sendOnce()
			return resp, err
		}
	}

	return resp, nil
}

// refreshTokenIfNeeded は HTTP 401 検知時に排他制御・クールダウン付きでトークンを再取得します。
// リトライ可能な新トークンが確保できた場合に true を返します。
func (c *KabuClient) refreshTokenIfNeeded(ctx context.Context, failedToken string) bool {
	c.refreshMu.Lock()
	defer c.refreshMu.Unlock()

	// 他のゴルーチンが既に別トークンへ更新済みなら /token を叩かずにリトライを許可する
	if cur := c.getToken(); cur != "" && cur != failedToken {
		return true
	}

	cooldown := c.TokenRefreshCooldown
	if cooldown <= 0 {
		cooldown = defaultTokenRefreshCooldown
	}
	if !c.lastRefreshAt.IsZero() && time.Since(c.lastRefreshAt) < cooldown {
		return false
	}

	c.lastRefreshAt = time.Now()
	if err := c.GetTokenContext(ctx); err != nil {
		slog.Warn("⚠️ HTTP 401 検知後のトークン自動再取得に失敗しました", slog.Any("error", err))
		return false
	}
	slog.Info("🔑 HTTP 401 を検知したため API トークンを自動再取得しました")
	return true
}

// KabuAPIError はkabuステーションAPIが正常コード(200)以外を返した際のエラー情報です
type KabuAPIError struct {
	StatusCode int
	Body       string
	Code       int    // APIから返されるエラーコード (例: 8)
	Message    string // APIから返されるエラーメッセージ
}

func (e *KabuAPIError) Error() string {
	if e.Code != 0 {
		return fmt.Sprintf("APIエラー (Status: %d, Code: %d): %s", e.StatusCode, e.Code, e.Message)
	}
	return fmt.Sprintf("APIエラー (Status: %d): %s", e.StatusCode, e.Body)
}

// IsClientError は HTTP 400 系のエラー、またはカブコムのエラーコード 8 (決済指定内容誤り) など、
// クライアント起因のエラーで即時失敗とすべきエラーであるかを判定します。
func (e *KabuAPIError) IsClientError() bool {
	// Status が 400, 401, 403, 422, 429 の場合はクライアントエラー
	if e.StatusCode == http.StatusBadRequest ||
		e.StatusCode == http.StatusUnauthorized ||
		e.StatusCode == http.StatusForbidden ||
		e.StatusCode == http.StatusUnprocessableEntity ||
		e.StatusCode == http.StatusTooManyRequests {
		return true
	}

	// 確定的なエラーコード（8: 決済指定内容誤り, 21: 可能額不足, 4004001: 該当注文なし）
	if e.Code == 8 || e.Code == 21 || e.Code == 4004001 {
		return true
	}

	return false
}

// IsRejected returns true if this error represents a definitive reject.
// Implements domain.RejectError.
// HTTP 429 (レート制限) および HTTP 401 (認証トークン失効) は一時的・再試行可能エラーのため
// 確定拒絶とはせず、FailSendingOrder（墓標退避＋クールダウン）へフォールバックさせる。
func (e *KabuAPIError) IsRejected() bool {
	if e.StatusCode == http.StatusTooManyRequests || e.StatusCode == http.StatusUnauthorized {
		return false
	}
	return e.IsClientError()
}

// IsPositionMissing returns true if this error is due to missing target positions (Code 8).
func (e *KabuAPIError) IsPositionMissing() bool {
	return e.Code == 8
}

// DecodeResponse はHTTPレスポンスのステータスコードをチェックし、正常であればJSONデコードを行います
func (c *KabuClient) DecodeResponse(resp *http.Response, out interface{}) error {
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))

		var errResp struct {
			Code    int    `json:"Code"`
			Message string `json:"Message"`
		}
		_ = json.Unmarshal(body, &errResp) // パース失敗時はデフォルト値 (Code: 0, Message: "")

		return &KabuAPIError{
			StatusCode: resp.StatusCode,
			Body:       string(body),
			Code:       errResp.Code,
			Message:    errResp.Message,
		}
	}

	if out == nil {
		return nil
	}

	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return fmt.Errorf("レスポンス解析エラー: %v", err)
	}

	return nil
}
