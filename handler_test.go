package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestGetIP(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/", nil)
	req.RemoteAddr = "10.0.0.1:54321"
	if got := getIP(req); got != "10.0.0.1" {
		t.Fatalf("RemoteAddr: got %q, want 10.0.0.1", got)
	}

	req.Header.Set("X-Forwarded-For", "203.0.113.5, 198.51.100.2, 10.0.0.1")
	if got := getIP(req); got != "203.0.113.5" {
		t.Fatalf("X-Forwarded-For: got %q, want 203.0.113.5", got)
	}

	req.Header.Set("CF-Connecting-IP", "192.0.2.9")
	if got := getIP(req); got != "192.0.2.9" {
		t.Fatalf("CF-Connecting-IP: got %q, want 192.0.2.9", got)
	}
}

func TestMatcher_ExactAndRegex(t *testing.T) {
	m, err := newMatcher([]string{"eth_call", "eth_getLogs", "^clique_get.*$"})
	if err != nil {
		t.Fatal(err)
	}
	if !m.MatchAnyRule("eth_call") {
		t.Fatal("expected eth_call to match")
	}
	if m.MatchAnyRule("eth_callExtra") {
		t.Fatal("exact rule eth_call should not match eth_callExtra")
	}
	if !m.MatchAnyRule("clique_getSigners") {
		t.Fatal("expected regex rule to match clique_getSigners")
	}
	if m.MatchAnyRule("") {
		t.Fatal("empty method should not match")
	}
}

func TestLimiters_EvictStale(t *testing.T) {
	ls := &limiters{
		rpm:      600,
		visitors: make(map[string]*visitorEntry),
	}
	ls.AllowVisitor(ModifiedRequest{RemoteAddr: "1.1.1.1"})
	ls.AllowVisitor(ModifiedRequest{RemoteAddr: "2.2.2.2"})

	// Age out 1.1.1.1 only.
	ls.Lock()
	ls.visitors["1.1.1.1"].lastSeen = time.Now().Add(-20 * time.Minute).UnixNano()
	ls.Unlock()

	ls.evictStale(time.Now().Add(-10 * time.Minute))

	ls.RLock()
	_, hasOld := ls.visitors["1.1.1.1"]
	_, hasFresh := ls.visitors["2.2.2.2"]
	ls.RUnlock()
	if hasOld {
		t.Fatal("expected stale visitor 1.1.1.1 to be evicted")
	}
	if !hasFresh {
		t.Fatal("expected fresh visitor 2.2.2.2 to remain")
	}
}

func TestBlockRangeLimit(t *testing.T) {
	tr := &myTransport{
		blockRangeLimit: 100,
	}
	tr.matcher, _ = newMatcher([]string{"eth_getLogs"})
	tr.limiters = limiters{
		rpm:      10000,
		visitors: make(map[string]*visitorEntry),
	}
	tr.latestBlock.observe(50000000)

	// Omitted fromBlock should default to latest (1-block range), NOT 0..latest.
	_, resp := tr.block(context.Background(), []ModifiedRequest{{
		ID:         json.RawMessage("1"),
		Path:       "eth_getLogs",
		RemoteAddr: "1.2.3.4",
		Params:     []json.RawMessage{json.RawMessage(`{"toBlock":"latest"}`)},
	}})
	if resp != nil {
		t.Fatalf("expected omitted fromBlock to be allowed, got %#v", resp)
	}

	// Reversed range (fromBlock > toBlock) must not underflow and trigger limit.
	_, resp = tr.block(context.Background(), []ModifiedRequest{{
		ID:         json.RawMessage("2"),
		Path:       "eth_getLogs",
		RemoteAddr: "1.2.3.4",
		Params:     []json.RawMessage{json.RawMessage(`{"fromBlock":"0x200","toBlock":"0x100"}`)},
	}})
	if resp != nil {
		t.Fatalf("expected reversed range to not underflow, got %#v", resp)
	}

	// Excessive range (0x0..0x64 => 101 blocks > 100) must be blocked.
	code, resp := tr.block(context.Background(), []ModifiedRequest{{
		ID:         json.RawMessage("3"),
		Path:       "eth_getLogs",
		RemoteAddr: "1.2.3.4",
		Params:     []json.RawMessage{json.RawMessage(`{"fromBlock":"0x0","toBlock":"0x64"}`)},
	}})
	if code != http.StatusBadRequest || resp == nil {
		t.Fatalf("expected 101-block range to be blocked with 400, got code=%d resp=%#v", code, resp)
	}

	// Batch of two distant 10-block ranges sums to 20 <= 100 (allowed, unlike bounding-box union).
	_, resp = tr.block(context.Background(), []ModifiedRequest{
		{
			ID:         json.RawMessage("4"),
			Path:       "eth_getLogs",
			RemoteAddr: "1.2.3.4",
			Params:     []json.RawMessage{json.RawMessage(`{"fromBlock":"0x1","toBlock":"0xa"}`)},
		},
		{
			ID:         json.RawMessage("5"),
			Path:       "eth_getLogs",
			RemoteAddr: "1.2.3.4",
			Params:     []json.RawMessage{json.RawMessage(`{"fromBlock":"0x100000","toBlock":"0x100009"}`)},
		},
	})
	if resp != nil {
		t.Fatalf("expected distant small batch ranges to be allowed, got %#v", resp)
	}

	// Batch whose summed ranges exceed limit (60 + 60 = 120 > 100) is blocked.
	code, resp = tr.block(context.Background(), []ModifiedRequest{
		{
			ID:         json.RawMessage("6"),
			Path:       "eth_getLogs",
			RemoteAddr: "1.2.3.4",
			Params:     []json.RawMessage{json.RawMessage(`{"fromBlock":"0x0","toBlock":"0x3b"}`)},
		},
		{
			ID:         json.RawMessage("7"),
			Path:       "eth_getLogs",
			RemoteAddr: "1.2.3.4",
			Params:     []json.RawMessage{json.RawMessage(`{"fromBlock":"0x100","toBlock":"0x13b"}`)},
		},
	})
	if code != http.StatusBadRequest || resp == nil {
		t.Fatalf("expected batch exceeding summed limit to be blocked, got code=%d resp=%#v", code, resp)
	}
}

func TestRoundTrip_BodyLimitAndCaching(t *testing.T) {
	var hits int32
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(&hits, 1)
		body, _ := io.ReadAll(r.Body)
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		_ = json.Unmarshal(body, &req)
		w.Header().Set("Content-Type", "application/json")
		switch req.Method {
		case "eth_blockNumber":
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":` + string(req.ID) + `,"result":"0x335decd"}`))
		case "eth_getTransactionReceipt":
			// First call returns null (pending), must NOT be cached.
			if n == 2 {
				_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":` + string(req.ID) + `,"result":null}`))
				return
			}
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":` + string(req.ID) + `,"result":{"blockHash":"0xabc","status":"0x1"}}`))
		default:
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":` + string(req.ID) + `,"error":{"code":-32000,"message":"boom"}}`))
		}
	}))
	defer backend.Close()

	cfg := &ConfigData{
		Port:  "0",
		URL:   backend.URL,
		WSURL: "ws" + strings.TrimPrefix(backend.URL, "http"),
		Allow: []string{"eth_blockNumber", "eth_getTransactionReceipt", "eth_call"},
		RPM:   1000,
	}
	srv, err := cfg.NewServer()
	if err != nil {
		t.Fatal(err)
	}
	defer srv.stopCleanup()

	call := func(payload string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/", bytes.NewBufferString(payload))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept-Encoding", "gzip")
		req.RemoteAddr = "1.2.3.4:1234"
		rec := httptest.NewRecorder()
		srv.RPCProxy(rec, req)
		return rec
	}

	// First eth_blockNumber: MISS -> hits backend.
	rec1 := call(`{"jsonrpc":"2.0","id":10,"method":"eth_blockNumber","params":[]}`)
	if rec1.Code != http.StatusOK || rec1.Header().Get("X-Cache") != "MISS" {
		t.Fatalf("expected 200 MISS, got code=%d cache=%q body=%s", rec1.Code, rec1.Header().Get("X-Cache"), rec1.Body.String())
	}

	// Second eth_blockNumber with different ID: HIT -> rewrites ID and does NOT hit backend.
	rec2 := call(`{"jsonrpc":"2.0","id":"abc","method":"eth_blockNumber","params":[]}`)
	if rec2.Code != http.StatusOK || rec2.Header().Get("X-Cache") != "HIT" {
		t.Fatalf("expected 200 HIT, got code=%d cache=%q body=%s", rec2.Code, rec2.Header().Get("X-Cache"), rec2.Body.String())
	}
	if !strings.Contains(rec2.Body.String(), `"id":"abc"`) || !strings.Contains(rec2.Body.String(), `"0x335decd"`) {
		t.Fatalf("unexpected cached body: %s", rec2.Body.String())
	}
	if atomic.LoadInt32(&hits) != 1 {
		t.Fatalf("expected backend hits=1, got %d", atomic.LoadInt32(&hits))
	}
	if got := srv.latestBlock.cachedNum(); got != 0x335decd {
		t.Fatalf("expected latestBlock observed as 0x335decd, got 0x%x", got)
	}

	// Null receipt must NOT be cached.
	rec3 := call(`{"jsonrpc":"2.0","id":11,"method":"eth_getTransactionReceipt","params":["0x123"]}`)
	if rec3.Code != http.StatusOK || !strings.Contains(rec3.Body.String(), `"result":null`) {
		t.Fatalf("unexpected null receipt response: %d %s", rec3.Code, rec3.Body.String())
	}
	// Next call for same tx hash hits backend again and gets mined receipt -> cached.
	rec4 := call(`{"jsonrpc":"2.0","id":12,"method":"eth_getTransactionReceipt","params":["0x123"]}`)
	if rec4.Code != http.StatusOK || rec4.Header().Get("X-Cache") != "MISS" || !strings.Contains(rec4.Body.String(), `"blockHash":"0xabc"`) {
		t.Fatalf("expected mined receipt MISS, got %d %q %s", rec4.Code, rec4.Header().Get("X-Cache"), rec4.Body.String())
	}
	rec5 := call(`{"jsonrpc":"2.0","id":13,"method":"eth_getTransactionReceipt","params":["0x123"]}`)
	if rec5.Code != http.StatusOK || rec5.Header().Get("X-Cache") != "HIT" {
		t.Fatalf("expected mined receipt HIT, got %d %q %s", rec5.Code, rec5.Header().Get("X-Cache"), rec5.Body.String())
	}

	// Oversized request body (>5 MiB) returns 413.
	huge := `{"jsonrpc":"2.0","id":99,"method":"eth_call","params":["` + strings.Repeat("a", maxRequestBodyBytes+10) + `"]}`
	recHuge := call(huge)
	if recHuge.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413 for oversized body, got %d", recHuge.Code)
	}
}

func TestCachePolicyAndCloseReasonTruncation(t *testing.T) {
	// Near-MaxUint64 block number must NOT overflow into long 5-minute TTL.
	_, ttl := cachePolicy(ModifiedRequest{
		Path:   "eth_getBlockByNumber",
		Params: []json.RawMessage{json.RawMessage(`"0xffffffffffffffff"`), json.RawMessage(`false`)},
	}, 1000)
	if ttl != 3*time.Second {
		t.Fatalf("expected 3s TTL for huge block number, got %v", ttl)
	}

	// Finalized block (< latest - 16) gets 5m TTL.
	_, ttl = cachePolicy(ModifiedRequest{
		Path:   "eth_getBlockByNumber",
		Params: []json.RawMessage{json.RawMessage(`"0x10"`), json.RawMessage(`false`)},
	}, 1000)
	if ttl != 5*time.Minute {
		t.Fatalf("expected 5m TTL for finalized block, got %v", ttl)
	}

	// Dynamic tags on clique_getSigners get short 5s TTL.
	for _, tag := range []string{`"latest"`, `"pending"`, `"safe"`, `"finalized"`} {
		_, ttl = cachePolicy(ModifiedRequest{
			Path:   "clique_getSigners",
			Params: []json.RawMessage{json.RawMessage(tag)},
		}, 1000)
		if ttl != 5*time.Second {
			t.Fatalf("expected 5s TTL for clique_getSigners(%s), got %v", tag, ttl)
		}
	}

	// RFC 6455 close reason truncation respects 123-byte limit and UTF-8 rune boundaries.
	longReason := strings.Repeat("é", 100) // 200 bytes
	trimmed := truncateCloseReason(longReason, maxWSCloseReasonBytes)
	if len(trimmed) > maxWSCloseReasonBytes {
		t.Fatalf("expected len <= %d, got %d", maxWSCloseReasonBytes, len(trimmed))
	}
	if len(trimmed) != 122 {
		t.Fatalf("expected rune-aligned length 122, got %d", len(trimmed))
	}
}

