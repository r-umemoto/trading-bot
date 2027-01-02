package logger

import (
	"bufio"
	"errors"
	"io"
	"sync"
	"sync/atomic"
	"time"
)

var (
	// ErrClosed はAsyncWriterが既にクローズされている場合に返されるエラーです。
	ErrClosed = errors.New("async writer is closed")
)

// AsyncWriter はバックグラウンドgoroutineでバッファリング書き込みを行う非同期io.WriteCloserです。
// メインの処理ループをディスクI/Oから完全に分離し、超低遅延でのロギングを実現します。
type AsyncWriter struct {
	underlying io.Writer
	queue      chan []byte
	done       chan struct{}
	mu         sync.RWMutex
	closed     bool
	closeOnce  sync.Once
	flushReq   chan chan struct{}
	dropped    atomic.Uint64
	lastErrMu  sync.Mutex
	lastErr    error
}

func (aw *AsyncWriter) recordErr(err error) {
	if err == nil {
		return
	}
	aw.lastErrMu.Lock()
	if aw.lastErr == nil {
		aw.lastErr = err
	}
	aw.lastErrMu.Unlock()
}

// NewAsyncWriter は指定されたバッファサイズで非同期Writerを生成します。
// bufferSize: キューの最大行数（推奨: 4096〜16384）
func NewAsyncWriter(w io.Writer, bufferSize int) *AsyncWriter {
	if bufferSize <= 0 {
		bufferSize = 4096
	}

	aw := &AsyncWriter{
		underlying: w,
		queue:      make(chan []byte, bufferSize),
		done:       make(chan struct{}),
		flushReq:   make(chan chan struct{}),
	}

	go aw.worker()

	return aw
}

// Write はログバイト列をキューに非同期送信して即時リターンします。
// キューが満杯の場合はメインループの遅延を防ぐためドロップし、DroppedCount を加算します。
// 呼び出し元のスライス再利用に備えて内部でメモリコピーを行います。
func (aw *AsyncWriter) Write(p []byte) (n int, err error) {
	aw.mu.RLock()
	defer aw.mu.RUnlock()
	if aw.closed {
		return 0, ErrClosed
	}

	// 呼び出し元のバッファ再利用によるデータ競合を防ぐためコピー
	data := make([]byte, len(p))
	copy(data, p)

	select {
	case aw.queue <- data:
	default:
		aw.dropped.Add(1)
	}
	return len(p), nil
}

// DroppedCount はキュー満杯によりドロップされたログ書き込み件数を返します。
func (aw *AsyncWriter) DroppedCount() uint64 {
	return aw.dropped.Load()
}

// worker はバックグラウンドでチャネルを監視し、bufio経由で一括書き込みおよび定期フラッシュを行います。
func (aw *AsyncWriter) worker() {
	defer close(aw.done)

	// 64KBのメモリバッファリングでシステムコール回数を激減させる
	bw := bufio.NewWriterSize(aw.underlying, 64*1024)

	// 一定時間書き込みが途切れた場合でも最大200ms以内にディスクへフラッシュ
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()

	flushAndClose := func() {
		aw.recordErr(bw.Flush())
		if closer, ok := aw.underlying.(io.Closer); ok {
			aw.recordErr(closer.Close())
		}
	}

	for {
		select {
		case data, ok := <-aw.queue:
			if !ok {
				// キューがクローズされた場合は残りを全て吐き出して終了
				flushAndClose()
				return
			}
			_, err := bw.Write(data)
			aw.recordErr(err)

			// キュー内にまだデータがあれば一気に書き出す（ドレイン処理）
			draining := true
			for draining {
				select {
				case nextData, ok := <-aw.queue:
					if !ok {
						flushAndClose()
						return
					}
					_, err := bw.Write(nextData)
					aw.recordErr(err)
				default:
					draining = false
				}
			}

		case <-ticker.C:
			aw.recordErr(bw.Flush())

		case resp := <-aw.flushReq:
			// キューに残っているデータを全てbwに書き出してからFlushする
			draining := true
			for draining {
				select {
				case nextData, ok := <-aw.queue:
					if !ok {
						flushAndClose()
						close(resp)
						return
					}
					_, err := bw.Write(nextData)
					aw.recordErr(err)
				default:
					draining = false
				}
			}
			aw.recordErr(bw.Flush())
			close(resp)
		}
	}
}

// Flush は現在キューに入っているすべてのデータを下流Writerに同期フラッシュします。
func (aw *AsyncWriter) Flush() error {
	aw.mu.RLock()
	if aw.closed {
		aw.mu.RUnlock()
		return ErrClosed
	}

	resp := make(chan struct{})
	select {
	case aw.flushReq <- resp:
		aw.mu.RUnlock()
	case <-aw.done:
		aw.mu.RUnlock()
		return ErrClosed
	}
	select {
	case <-resp:
		return nil
	case <-aw.done:
		return nil
	}
}

// Close はキューを閉じ、残存するすべてのログデータをディスクへフラッシュした後に終了します。
// 下流のWriterがio.Closerを実装している場合はそのClose()も呼び出します。
func (aw *AsyncWriter) Close() error {
	aw.closeOnce.Do(func() {
		aw.mu.Lock()
		aw.closed = true
		close(aw.queue)
		aw.mu.Unlock()
		<-aw.done
	})
	aw.lastErrMu.Lock()
	defer aw.lastErrMu.Unlock()
	return aw.lastErr
}
