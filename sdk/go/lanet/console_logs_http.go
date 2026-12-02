package lanet

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"time"
)

// consoleLogStreams 限制同时在线的 SSE 日志订阅连接数（最多 8 个），防止慢连接占满协程。
var consoleLogStreams = make(chan struct{}, 8)

// registerLogRoutes 注册控制台日志接口（均受会话认证中间件保护）：
//   - GET  /api/logs        ：控制台默认使用的按需快照接口（一次拉取最新最多 1000 行）；
//   - GET  /api/logs/stream ：兼容保留的 SSE 增量流式订阅接口（受 8 并发上限与逐写超时约束）；
//   - POST /api/logs/clear  ：仅清空控制台内存缓存，不动磁盘日志文件。
func (c *Client) registerLogRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/logs", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusOK, processConsoleLogs.recent())
	})
	mux.HandleFunc("GET /api/logs/stream", c.apiLogStream)
	mux.HandleFunc("POST /api/logs/clear", func(w http.ResponseWriter, r *http.Request) {
		processConsoleLogs.clear()
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	})
}

func (c *Client) apiLogStream(w http.ResponseWriter, r *http.Request) {
	cursor, err := strconv.ParseUint(r.URL.Query().Get("cursor"), 10, 64)
	if r.URL.Query().Get("cursor") == "" {
		err = nil
	}
	if err != nil {
		http.Error(w, "invalid cursor", http.StatusBadRequest)
		return
	}
	generation, err := strconv.ParseUint(r.URL.Query().Get("generation"), 10, 64)
	if r.URL.Query().Get("generation") == "" {
		err = nil
	}
	if err != nil {
		http.Error(w, "invalid generation", http.StatusBadRequest)
		return
	}
	select {
	case consoleLogStreams <- struct{}{}:
		defer func() { <-consoleLogStreams }()
	default:
		http.Error(w, "too many log streams", http.StatusTooManyRequests)
		return
	}
	ctx, cancel := c.mergeCtx(r.Context())
	defer cancel()
	controller := http.NewResponseController(w)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Accel-Buffering", "no")
	// Per-write deadlines stop slow/disconnected readers without imposing a
	// lifetime timeout on healthy SSE sessions. Clear the deadline on return.
	defer controller.SetWriteDeadline(time.Time{})
	send := func(payload string) bool {
		if ctx.Err() != nil {
			return false
		}
		_ = controller.SetWriteDeadline(time.Now().Add(5 * time.Second))
		if _, err := fmt.Fprint(w, payload); err != nil {
			return false
		}
		return controller.Flush() == nil
	}
	if !send(": connected\n\n") {
		return
	}
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	lastHeartbeat := time.Now()
	for {
		batch := processConsoleLogs.batch(cursor, generation)
		if batch.Reset || len(batch.Records) > 0 {
			data, err := json.Marshal(batch)
			if err != nil || !send("event: logs\ndata: "+string(data)+"\n\n") {
				return
			}
			cursor, generation = batch.Cursor, batch.Generation
			lastHeartbeat = time.Now()
		} else if time.Since(lastHeartbeat) >= 15*time.Second {
			if !send(": heartbeat\n\n") {
				return
			}
			lastHeartbeat = time.Now()
		}
		// Always yield between batches; even initial history is never dumped in
		// one response write. Cancellation and Close interrupt this wait.
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
