package lanet

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestConsoleHTTPGuard(t *testing.T) {
	for _, addr := range []string{"127.0.0.1", "localhost:abc", "localhost:65536"} {
		c := &Client{cfg: Config{ConsoleAddr: addr}}
		if err := c.startConsole(); err == nil {
			c.consoleSrv.Close()
			t.Fatalf("不应接受错误地址 %q", addr)
		}
	}
	c := &Client{cfg: Config{ConsoleAddr: "127.0.0.1:0", ConsoleExtra: map[string]http.HandlerFunc{
		"POST /test": http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) }),
	}}}
	if err := c.startConsole(); err != nil {
		t.Fatal(err)
	}
	defer c.consoleSrv.Close()
	for origin, want := range map[string]int{c.consoleURL: 204, "https://other.invalid": 403} {
		r := httptest.NewRequest("POST", c.consoleURL+"/test", nil)
		r.Header.Set("Origin", origin)
		w := httptest.NewRecorder()
		c.consoleSrv.Handler.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("来源 %s 返回 %d，期望 %d", origin, w.Code, want)
		}
	}
}
