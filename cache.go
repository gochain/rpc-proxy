package main

import (
	"bytes"
	"container/list"
	"encoding/json"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	defaultCacheMaxEntries  = 4096
	defaultCacheMaxBodySize = 64 * 1024 // 64 KiB max per cached JSON-RPC result
)

type cacheEntry struct {
	key       string
	result    json.RawMessage
	expiresAt time.Time
	elem      *list.Element
}

// responseCache is a bounded, TTL-aware LRU cache for JSON-RPC "result" payloads.
type responseCache struct {
	mu         sync.Mutex
	maxEntries int
	entries    map[string]*cacheEntry
	lru        *list.List // front = MRU, back = LRU
}

func newResponseCache(maxEntries int) *responseCache {
	if maxEntries <= 0 {
		maxEntries = defaultCacheMaxEntries
	}
	return &responseCache{
		maxEntries: maxEntries,
		entries:    make(map[string]*cacheEntry),
		lru:        list.New(),
	}
}

func (c *responseCache) Get(key string) (json.RawMessage, bool) {
	if c == nil {
		return nil, false
	}
	now := time.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[key]
	if !ok {
		return nil, false
	}
	if now.After(e.expiresAt) {
		c.lru.Remove(e.elem)
		delete(c.entries, key)
		return nil, false
	}
	c.lru.MoveToFront(e.elem)
	return e.result, true
}

func (c *responseCache) Set(key string, result json.RawMessage, ttl time.Duration) {
	if c == nil || ttl <= 0 || len(result) == 0 || len(result) > defaultCacheMaxBodySize {
		return
	}
	// Copy result bytes so caller buffers can be reused safely.
	stored := append(json.RawMessage(nil), result...)
	exp := time.Now().Add(ttl)

	c.mu.Lock()
	defer c.mu.Unlock()
	if e, ok := c.entries[key]; ok {
		e.result = stored
		e.expiresAt = exp
		c.lru.MoveToFront(e.elem)
		return
	}
	for len(c.entries) >= c.maxEntries {
		back := c.lru.Back()
		if back == nil {
			break
		}
		old := back.Value.(*cacheEntry)
		c.lru.Remove(back)
		delete(c.entries, old.key)
	}
	e := &cacheEntry{
		key:       key,
		result:    stored,
		expiresAt: exp,
	}
	e.elem = c.lru.PushFront(e)
	c.entries[key] = e
}

// cachePolicy returns the cache key and TTL for a single cacheable JSON-RPC request.
// Returns ("", 0) if the request should not be cached.
func cachePolicy(req ModifiedRequest, latestBlock uint64) (string, time.Duration) {
	key := buildCacheKey(req.Path, req.Params)
	switch req.Path {
	case "eth_chainId", "net_version":
		return key, 1 * time.Hour
	case "web3_clientVersion":
		return key, 5 * time.Minute
	case "net_listening":
		return key, 5 * time.Second
	case "eth_blockNumber":
		return key, 2 * time.Second
	case "eth_gasPrice", "eth_totalSupply", "eth_syncing":
		return key, 3 * time.Second
	case "clique_getSigners", "clique_getVoters":
		if len(req.Params) == 0 || isLatestParam(req.Params[0]) {
			return key, 5 * time.Second
		}
		return key, 30 * time.Second
	case "eth_getTransactionByHash", "eth_getTransactionReceipt", "eth_getBlockByHash":
		// Only non-null responses are stored (checked on write).
		return key, 60 * time.Second
	case "eth_getBlockByNumber":
		if len(req.Params) == 0 || isDynamicBlockTag(req.Params[0]) {
			return key, 2 * time.Second
		}
		if num, ok := parseHexBlockParam(req.Params[0]); ok && latestBlock > 16 && num+16 < latestBlock {
			return key, 5 * time.Minute
		}
		return key, 3 * time.Second
	default:
		return "", 0
	}
}

func buildCacheKey(method string, params []json.RawMessage) string {
	if len(params) == 0 {
		return method
	}
	var sb strings.Builder
	sb.WriteString(method)
	for _, p := range params {
		sb.WriteByte('|')
		var buf bytes.Buffer
		if json.Compact(&buf, p) == nil {
			sb.Write(buf.Bytes())
		} else {
			sb.Write(bytes.TrimSpace(p))
		}
	}
	return sb.String()
}

func isLatestParam(raw json.RawMessage) bool {
	s := strings.ToLower(strings.Trim(strings.TrimSpace(string(raw)), `"`))
	return s == "" || s == "null" || s == "latest"
}

func isDynamicBlockTag(raw json.RawMessage) bool {
	s := strings.ToLower(strings.Trim(strings.TrimSpace(string(raw)), `"`))
	switch s {
	case "", "null", "latest", "pending", "safe", "finalized":
		return true
	default:
		return false
	}
}

func parseHexBlockParam(raw json.RawMessage) (uint64, bool) {
	s := strings.Trim(strings.TrimSpace(string(raw)), `"`)
	if strings.HasPrefix(s, "0x") || strings.HasPrefix(s, "0X") {
		n, err := strconv.ParseUint(s[2:], 16, 64)
		return n, err == nil
	}
	return 0, false
}

// extractCacheableResult extracts the raw "result" field from a JSON-RPC 2.0 response
// if there is no error and the result is non-null (and, for tx/receipt lookups, mined).
func extractCacheableResult(method string, body []byte) (json.RawMessage, bool) {
	var env struct {
		Error  json.RawMessage `json:"error"`
		Result json.RawMessage `json:"result"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		return nil, false
	}
	if len(env.Error) > 0 && string(bytes.TrimSpace(env.Error)) != "null" {
		return nil, false
	}
	trimmed := bytes.TrimSpace(env.Result)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, false
	}
	// Never cache pending (unmined) transactions or blocks without a blockHash.
	if method == "eth_getTransactionByHash" || method == "eth_getTransactionReceipt" {
		var meta struct {
			BlockHash *string `json:"blockHash"`
		}
		if err := json.Unmarshal(trimmed, &meta); err != nil || meta.BlockHash == nil || *meta.BlockHash == "" {
			return nil, false
		}
	}
	return trimmed, true
}

func buildCachedRPCResponse(id, result json.RawMessage) ([]byte, error) {
	if len(bytes.TrimSpace(id)) == 0 {
		id = json.RawMessage("null")
	}
	return json.Marshal(struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Result  json.RawMessage `json:"result"`
	}{
		JSONRPC: "2.0",
		ID:      id,
		Result:  result,
	})
}
