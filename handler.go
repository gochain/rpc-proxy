package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5/middleware"
	"github.com/gochain/gochain/v3/goclient"
	"github.com/gochain/gochain/v3/rpc"
	"github.com/treeder/gotils/v2"
)

const (
	maxRequestBodyBytes = 5 * 1024 * 1024 // 5 MiB, matches GoChain RPC limit
)

var errRequestBodyTooLarge = errors.New("request body too large")

type myTransport struct {
	blockRangeLimit uint64 // 0 means none
	base            http.RoundTripper
	cache           *responseCache

	matcher
	limiters

	latestBlock
}

func newPooledTransport() *http.Transport {
	return &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   10 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          256,
		MaxIdleConnsPerHost:   128,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
		ResponseHeaderTimeout: 30 * time.Second,
	}
}

func (t *myTransport) baseTransport() http.RoundTripper {
	if t.base != nil {
		return t.base
	}
	return http.DefaultTransport
}

type ModifiedRequest struct {
	Path       string
	RemoteAddr string // Original IP, not CloudFlare or load balancer.
	ID         json.RawMessage
	Params     []json.RawMessage
}

func isBatch(msg []byte) bool {
	for _, c := range msg {
		if c == 0x20 || c == 0x09 || c == 0x0a || c == 0x0d {
			continue
		}
		return c == '['
	}
	return false
}

// getIP returns the original IP address from the request, checking special headers before falling back to RemoteAddr.
func getIP(r *http.Request) string {
	if ip := strings.TrimSpace(r.Header.Get("CF-Connecting-IP")); ip != "" {
		return ip
	}
	if ip := r.Header.Get("X-Forwarded-For"); ip != "" {
		// Trim off any others: A.B.C.D[, X.X.X.X, Y.Y.Y.Y]
		if first := strings.TrimSpace(strings.SplitN(ip, ",", 2)[0]); first != "" {
			return first
		}
	}
	if ip, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return ip
	}
	return r.RemoteAddr
}

func parseRequests(r *http.Request) (string, []string, []ModifiedRequest, bool, error) {
	var res []ModifiedRequest
	var methods []string
	var batch bool
	ip := getIP(r)
	if r.Body != nil {
		body, err := io.ReadAll(io.LimitReader(r.Body, maxRequestBodyBytes+1))
		r.Body.Close()
		if err != nil {
			r.Body = io.NopCloser(bytes.NewBuffer(body))
			return "", nil, nil, false, fmt.Errorf("failed to read body: %v", err)
		}
		if len(body) > maxRequestBodyBytes {
			r.Body = io.NopCloser(bytes.NewReader(nil))
			return "", nil, nil, false, errRequestBodyTooLarge
		}
		r.Body = io.NopCloser(bytes.NewBuffer(body)) // must be done, even when err
		if len(bytes.TrimSpace(body)) > 0 {
			batch = isBatch(body)
			methods, res, err = parseMessage(body, ip)
			if err != nil {
				return "", nil, nil, batch, err
			}
		}
	}
	if len(res) == 0 {
		methods = append(methods, r.URL.Path)
		res = append(res, ModifiedRequest{
			Path:       r.URL.Path,
			RemoteAddr: ip,
		})
	}
	return ip, methods, res, batch, nil
}

func parseMessage(body []byte, ip string) (methods []string, res []ModifiedRequest, err error) {
	type rpcRequest struct {
		ID     json.RawMessage   `json:"id"`
		Method string            `json:"method"`
		Params []json.RawMessage `json:"params"`
	}
	if isBatch(body) {
		var arr []rpcRequest
		err := json.Unmarshal(body, &arr)
		if err != nil {
			return nil, nil, fmt.Errorf("failed to parse JSON batch request: %v", err)
		}
		for _, t := range arr {
			methods = append(methods, t.Method)
			res = append(res, ModifiedRequest{
				ID:         t.ID,
				Path:       t.Method,
				RemoteAddr: ip,
				Params:     t.Params,
			})
		}
	} else {
		var t rpcRequest
		err := json.Unmarshal(body, &t)
		if err != nil {
			return nil, nil, fmt.Errorf("failed to parse JSON request: %v", err)
		}
		methods = append(methods, t.Method)
		res = append(res, ModifiedRequest{
			ID:         t.ID,
			Path:       t.Method,
			RemoteAddr: ip,
			Params:     t.Params,
		})
	}
	return methods, res, nil
}

const (
	jsonRPCTimeout       = -32000
	jsonRPCUnavailable   = -32601
	jsonRPCInvalidParams = -32602
	jsonRPCInternal      = -32603
)

type ErrResponse struct {
	Version string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Error   struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

func jsonRPCError(id json.RawMessage, jsonCode int, msg string) interface{} {
	if len(bytes.TrimSpace(id)) == 0 {
		id = json.RawMessage("null")
	}
	resp := ErrResponse{
		Version: "2.0",
		ID:      id,
	}
	resp.Error.Code = jsonCode
	resp.Error.Message = msg
	return resp
}

func jsonRPCUnauthorized(id json.RawMessage, method string) interface{} {
	return jsonRPCError(id, jsonRPCUnavailable, "You are not authorized to make this request: "+method)
}

func jsonRPCLimit(id json.RawMessage) interface{} {
	return jsonRPCError(id, jsonRPCTimeout, "You hit the request limit")
}

func jsonRPCBlockRangeLimit(id json.RawMessage, blocks, limit uint64) interface{} {
	return jsonRPCError(id, jsonRPCInvalidParams, fmt.Sprintf("Requested range of blocks (%d) is larger than limit (%d).", blocks, limit))
}

// jsonRPCResponse returns a JSON response containing v, or a plaintext generic
// response for this httpCode and an error when JSON marshalling fails.
func jsonRPCResponse(httpCode int, v interface{}) (*http.Response, error) {
	body, err := json.Marshal(v)
	if err != nil {
		return &http.Response{
			Body:       io.NopCloser(strings.NewReader(http.StatusText(httpCode))),
			StatusCode: httpCode,
			Header:     make(http.Header),
		}, fmt.Errorf("failed to serialize JSON: %v", err)
	}
	hdr := make(http.Header)
	hdr.Set("Content-Type", "application/json")
	return &http.Response{
		Body:          io.NopCloser(bytes.NewReader(body)),
		StatusCode:    httpCode,
		ContentLength: int64(len(body)),
		Header:        hdr,
	}, nil
}

type multiReadCloser struct {
	io.Reader
	io.Closer
}

func (t *myTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	ctx := req.Context()
	if reqID := middleware.GetReqID(req.Context()); reqID != "" {
		ctx = gotils.With(ctx, "requestID", reqID)
	}

	ip, methods, parsedRequests, batch, err := parseRequests(req)
	if err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, errRequestBodyTooLarge) {
			status = http.StatusRequestEntityTooLarge
		}
		gotils.L(ctx).Error().Printf("Failed to parse requests: %v", err)
		resp, err := jsonRPCResponse(status, jsonRPCError(json.RawMessage("1"), jsonRPCInvalidParams, err.Error()))
		if err != nil {
			gotils.L(ctx).Error().Printf("Failed to construct invalid params response: %v", err)
		}
		return resp, nil
	}

	ctx = gotils.With(ctx, "remoteIp", ip)
	ctx = gotils.With(ctx, "methods", methods)
	errorCode, resp := t.block(ctx, parsedRequests)
	if resp != nil {
		resp, err := jsonRPCResponse(errorCode, resp)
		if err != nil {
			gotils.L(ctx).Error().Printf("Failed to construct a response: %v", err)
		}
		return resp, nil
	}

	// Serve single cacheable JSON-RPC POST requests from in-memory cache when available.
	var cacheKey string
	var cacheTTL time.Duration
	var cacheMethod string
	if t.cache != nil && !batch && req.Method == http.MethodPost && len(parsedRequests) == 1 {
		cacheMethod = parsedRequests[0].Path
		cacheKey, cacheTTL = cachePolicy(parsedRequests[0], t.latestBlock.cachedNum())
		if cacheKey != "" && cacheTTL > 0 {
			if cachedResult, ok := t.cache.Get(cacheKey); ok {
				if payload, err := buildCachedRPCResponse(parsedRequests[0].ID, cachedResult); err == nil {
					hdr := make(http.Header)
					hdr.Set("Content-Type", "application/json")
					hdr.Set("X-Cache", "HIT")
					return &http.Response{
						StatusCode:    http.StatusOK,
						Header:        hdr,
						Body:          io.NopCloser(bytes.NewReader(payload)),
						ContentLength: int64(len(payload)),
					}, nil
				}
			}
			// Request uncompressed JSON from local backend so we can inspect/cache the payload.
			req.Header.Del("Accept-Encoding")
		}
	}

	req.Host = req.RemoteAddr // workaround for CloudFlare
	backendResp, err := t.baseTransport().RoundTrip(req)
	if err != nil || backendResp == nil {
		return backendResp, err
	}

	if cacheKey != "" && cacheTTL > 0 {
		backendResp.Header.Set("X-Cache", "MISS")
		if backendResp.StatusCode == http.StatusOK &&
			backendResp.Header.Get("Content-Encoding") == "" &&
			(backendResp.ContentLength < 0 || backendResp.ContentLength <= defaultCacheMaxBodySize) {
			buf, readErr := io.ReadAll(io.LimitReader(backendResp.Body, defaultCacheMaxBodySize+1))
			if readErr == nil && len(buf) <= defaultCacheMaxBodySize {
				backendResp.Body.Close()
				backendResp.Body = io.NopCloser(bytes.NewReader(buf))
				if result, ok := extractCacheableResult(cacheMethod, buf); ok {
					t.cache.Set(cacheKey, result, cacheTTL)
					if cacheMethod == "eth_blockNumber" {
						if num, ok := parseHexBlockParam(result); ok {
							t.latestBlock.observe(num)
						}
					}
				}
			} else {
				// Response exceeded cacheable cap or hit read error; stream remainder unchanged.
				backendResp.Body = &multiReadCloser{
					Reader: io.MultiReader(bytes.NewReader(buf), backendResp.Body),
					Closer: backendResp.Body,
				}
			}
		}
	}

	return backendResp, nil
}

// block returns a response only if the request should be blocked, otherwise it returns nil if allowed.
func (t *myTransport) block(ctx context.Context, parsedRequests []ModifiedRequest) (int, interface{}) {
	var totalBlocks uint64
	for _, parsedRequest := range parsedRequests {
		ctx = gotils.With(ctx, "ip", parsedRequest.RemoteAddr)
		if allowed, _ := t.AllowVisitor(parsedRequest); !allowed {
			gotils.L(ctx).Info().Print("Request blocked: Rate limited")
			return http.StatusTooManyRequests, jsonRPCLimit(parsedRequest.ID)
		}

		if !t.MatchAnyRule(parsedRequest.Path) {
			return http.StatusMethodNotAllowed, jsonRPCUnauthorized(parsedRequest.ID, parsedRequest.Path)
		}
		if t.blockRangeLimit > 0 && parsedRequest.Path == "eth_getLogs" {
			r, invalid, err := t.parseRange(ctx, parsedRequest)
			if err != nil {
				return http.StatusInternalServerError, jsonRPCError(parsedRequest.ID, jsonRPCInternal, err.Error())
			} else if invalid != nil {
				gotils.L(ctx).Info().Printf("Request blocked: Invalid params: %v", invalid)
				return http.StatusBadRequest, jsonRPCError(parsedRequest.ID, jsonRPCInvalidParams, invalid.Error())
			}
			if r != nil {
				if r.exceeds(t.blockRangeLimit) {
					l := r.len()
					gotils.L(ctx).Info().Println("Request blocked: Exceeds block range limit, range:", l, "limit:", t.blockRangeLimit)
					return http.StatusBadRequest, jsonRPCBlockRangeLimit(parsedRequest.ID, l, t.blockRangeLimit)
				}
				l := r.len()
				if l > t.blockRangeLimit-totalBlocks {
					gotils.L(ctx).Info().Println("Request blocked: Batch exceeds block range limit, range:", totalBlocks+l, "limit:", t.blockRangeLimit)
					return http.StatusBadRequest, jsonRPCBlockRangeLimit(parsedRequest.ID, totalBlocks+l, t.blockRangeLimit)
				}
				totalBlocks += l
			}
		}
	}
	return 0, nil
}

type blockRange struct{ start, end uint64 }

func (b blockRange) len() uint64 {
	if b.end < b.start {
		return 0
	}
	if b.end-b.start == ^uint64(0) {
		return ^uint64(0)
	}
	return b.end - b.start + 1
}

func (b blockRange) exceeds(limit uint64) bool {
	if limit == 0 || b.end < b.start {
		return false
	}
	return b.end-b.start >= limit
}

// parseRange returns a block range if one exists, or an error if the request is invalid.
func (t *myTransport) parseRange(ctx context.Context, request ModifiedRequest) (r *blockRange, invalid, internal error) {
	if len(request.Params) == 0 {
		return nil, nil, nil
	}
	type filterQuery struct {
		BlockHash *string          `json:"blockHash"`
		FromBlock *rpc.BlockNumber `json:"fromBlock"`
		ToBlock   *rpc.BlockNumber `json:"toBlock"`
	}
	var fq filterQuery
	err := json.Unmarshal(request.Params[0], &fq)
	if err != nil {
		return nil, err, nil
	}
	if fq.BlockHash != nil {
		return nil, nil, nil
	}

	resolveBound := func(bn *rpc.BlockNumber) (uint64, error) {
		// Per Ethereum JSON-RPC spec, omitted fromBlock/toBlock both default to "latest".
		if bn == nil || *bn < 0 {
			return t.latestBlock.get(ctx)
		}
		return uint64(*bn), nil
	}

	start, err := resolveBound(fq.FromBlock)
	if err != nil {
		return nil, nil, err
	}
	end, err := resolveBound(fq.ToBlock)
	if err != nil {
		return nil, nil, err
	}

	return &blockRange{start: start, end: end}, nil, nil
}

type latestBlock struct {
	url    string
	client *goclient.Client

	mu sync.RWMutex // Protects everything below.

	next chan struct{} // Set when an update is running, and closed when the next result is available.

	num uint64
	err error
	at  *time.Time // When num and err were set.
}

func (l *latestBlock) cachedNum() uint64 {
	l.mu.RLock()
	num := l.num
	l.mu.RUnlock()
	return num
}

func (l *latestBlock) observe(num uint64) {
	now := time.Now()
	l.mu.Lock()
	if num >= l.num {
		l.num = num
		l.err = nil
		l.at = &now
	}
	l.mu.Unlock()
}

func (l *latestBlock) get(ctx context.Context) (uint64, error) {
	l.mu.RLock()
	next, num, err, at := l.next, l.num, l.err, l.at
	l.mu.RUnlock()
	if at != nil && time.Since(*at) < 5*time.Second {
		return num, err
	}
	if next == nil {
		// No update in progress, so try to trigger one.
		next, num, err = l.update()
	}
	if next != nil {
		// Wait on update to complete.
		select {
		case <-ctx.Done():
			return 0, ctx.Err()
		case <-next:
		}
		l.mu.RLock()
		num = l.num
		err = l.err
		l.mu.RUnlock()
	}

	return num, err
}

// update updates (num, err, at). Only one instance may run at a time, and its
// spot is reserved by setting next, which is closed when the operation completes.
// Returns a chan to wait on if another instance is already running. Otherwise
// returns num and err if the operation is complete.
func (l *latestBlock) update() (chan struct{}, uint64, error) {
	l.mu.Lock()
	if next := l.next; next != nil {
		// Someone beat us to it, return their next chan.
		l.mu.Unlock()
		return next, 0, nil
	}
	next := make(chan struct{})
	l.next = next
	client := l.client
	l.mu.Unlock()

	var latest uint64
	var err error
	if client == nil {
		client, err = goclient.Dial(l.url)
	}
	if err == nil {
		callCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		var lBig *big.Int
		lBig, err = client.LatestBlockNumber(callCtx)
		cancel()
		if err == nil {
			latest = lBig.Uint64()
		} else {
			// Reset broken client so the next update re-dials cleanly.
			client = nil
		}
	}
	now := time.Now()

	l.mu.Lock()
	l.client = client
	if err == nil {
		l.num = latest
	}
	l.err = err
	l.at = &now
	l.next = nil
	l.mu.Unlock()

	close(next)

	return nil, latest, err
}
