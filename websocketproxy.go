// Package websocketproxy is a reverse proxy for WebSocket connections.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/gorilla/websocket"
	"github.com/treeder/gotils/v2"
)

const (
	maxWSMessageBytes    = 5 * 1024 * 1024 // 5 MiB per WebSocket message
	maxWSCloseReasonBytes = 123            // RFC 6455: 125-byte control frame payload minus 2-byte status code
	wsWriteTimeout       = 10 * time.Second
	defaultMaxWSConns    = 512
)

// truncateCloseReason trims s to at most maxBytes on a valid UTF-8 rune boundary.
func truncateCloseReason(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	n := maxBytes
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

var (
	// DefaultUpgrader specifies the parameters for upgrading an HTTP
	// connection to a WebSocket connection.
	DefaultUpgrader = &websocket.Upgrader{
		ReadBufferSize:  1024,
		WriteBufferSize: 1024,
		// Resolve cross-domain problems
		CheckOrigin: func(r *http.Request) bool {
			return true
		},
	}

	// DefaultDialer is a dialer with a bounded handshake timeout.
	DefaultDialer = &websocket.Dialer{
		Proxy:            http.ProxyFromEnvironment,
		HandshakeTimeout: 10 * time.Second,
	}
)

type safeWSConn struct {
	*websocket.Conn
	writeMu sync.Mutex
}

func (c *safeWSConn) WriteMessage(messageType int, data []byte) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	_ = c.Conn.SetWriteDeadline(time.Now().Add(wsWriteTimeout))
	return c.Conn.WriteMessage(messageType, data)
}

// WebsocketProxy is an HTTP Handler that takes an incoming WebSocket
// connection and proxies it to another server.
type WebsocketProxy struct {
	// Director, if non-nil, is a function that may copy additional request
	// headers from the incoming WebSocket connection into the output headers
	// which will be forwarded to another server.
	Director func(incoming *http.Request, out http.Header)

	// Backend returns the backend URL which the proxy uses to reverse proxy
	// the incoming WebSocket connection. Request is the initial incoming and
	// unmodified request.
	Backend func(*http.Request) *url.URL

	// Upgrader specifies the parameters for upgrading a incoming HTTP
	// connection to a WebSocket connection. If nil, DefaultUpgrader is used.
	Upgrader *websocket.Upgrader

	// Dialer contains options for connecting to the backend WebSocket server.
	// If nil, DefaultDialer is used.
	Dialer *websocket.Dialer

	// MaxConns limits concurrent WebSocket connections (0 uses defaultMaxWSConns).
	MaxConns int64

	activeConns int64

	Transport *myTransport
}

// NewProxy returns a new Websocket reverse proxy that rewrites the
// URL's to the scheme, host and base path provider in target.
func NewProxy(target *url.URL) *WebsocketProxy {
	backend := func(r *http.Request) *url.URL {
		// Shallow copy
		u := *target
		u.Fragment = r.URL.Fragment
		u.Path = r.URL.Path
		u.RawQuery = r.URL.RawQuery
		return &u
	}
	return &WebsocketProxy{Backend: backend, MaxConns: defaultMaxWSConns}
}

// ServeHTTP implements the http.Handler that proxies WebSocket connections.
func (w *WebsocketProxy) ServeHTTP(rw http.ResponseWriter, req *http.Request) {
	ctx := req.Context()
	if w.Backend == nil {
		gotils.L(ctx).Error().Print("webproxy backend function is not defined")
		http.Error(rw, "internal server error (code: 1)", http.StatusInternalServerError)
		return
	}

	maxConns := w.MaxConns
	if maxConns <= 0 {
		maxConns = defaultMaxWSConns
	}
	if cur := atomic.AddInt64(&w.activeConns, 1); cur > maxConns {
		atomic.AddInt64(&w.activeConns, -1)
		http.Error(rw, http.StatusText(http.StatusServiceUnavailable), http.StatusServiceUnavailable)
		return
	}
	defer atomic.AddInt64(&w.activeConns, -1)

	backendURL := w.Backend(req)
	if backendURL == nil {
		gotils.L(ctx).Error().Print("websocketproxy: backend URL is nil")
		http.Error(rw, "internal server error (code: 2)", http.StatusInternalServerError)
		return
	}

	dialer := w.Dialer
	if w.Dialer == nil {
		dialer = DefaultDialer
	}

	// Pass headers from the incoming request to the dialer to forward them to
	// the final destinations.
	requestHeader := http.Header{}
	if origin := req.Header.Get("Origin"); origin != "" {
		requestHeader.Add("Origin", origin)
	}
	for _, prot := range req.Header[http.CanonicalHeaderKey("Sec-WebSocket-Protocol")] {
		requestHeader.Add("Sec-WebSocket-Protocol", prot)
	}
	for _, cookie := range req.Header[http.CanonicalHeaderKey("Cookie")] {
		requestHeader.Add("Cookie", cookie)
	}
	if req.Host != "" {
		requestHeader.Set("Host", req.Host)
	}

	if clientIP, _, err := net.SplitHostPort(req.RemoteAddr); err == nil {
		if prior, ok := req.Header["X-Forwarded-For"]; ok {
			clientIP = strings.Join(prior, ", ") + ", " + clientIP
		}
		requestHeader.Set("X-Forwarded-For", clientIP)
	}

	requestHeader.Set("X-Forwarded-Proto", "http")
	if req.TLS != nil {
		requestHeader.Set("X-Forwarded-Proto", "https")
	}

	if w.Director != nil {
		w.Director(req, requestHeader)
	}

	rawBackend, resp, err := dialer.Dial(backendURL.String(), requestHeader)
	if err != nil {
		gotils.L(ctx).Error().Printf("websocketproxy:%s", err)
		if resp != nil {
			if err := copyResponse(rw, resp); err != nil {
				gotils.L(ctx).Error().Printf("websocketproxy: couldn't write response after failed remote backend handshake %s", err)
			}
		} else {
			http.Error(rw, http.StatusText(http.StatusServiceUnavailable), http.StatusServiceUnavailable)
		}
		return
	}
	rawBackend.SetReadLimit(maxWSMessageBytes)
	connBackend := &safeWSConn{Conn: rawBackend}
	defer connBackend.Close()

	upgrader := w.Upgrader
	if w.Upgrader == nil {
		upgrader = DefaultUpgrader
	}

	upgradeHeader := http.Header{}
	if hdr := resp.Header.Get("Sec-Websocket-Protocol"); hdr != "" {
		upgradeHeader.Set("Sec-Websocket-Protocol", hdr)
	}
	if hdr := resp.Header.Get("Set-Cookie"); hdr != "" {
		upgradeHeader.Set("Set-Cookie", hdr)
	}

	rawPub, err := upgrader.Upgrade(rw, req, upgradeHeader)
	if err != nil {
		gotils.L(ctx).Error().Printf("websocketproxy: couldn't upgrade %s", err)
		return
	}
	rawPub.SetReadLimit(maxWSMessageBytes)
	connPub := &safeWSConn{Conn: rawPub}
	defer connPub.Close()

	errClient := make(chan error, 1)
	errBackend := make(chan error, 1)
	replicateWebsocketConn := func(ctx context.Context, ip string, limit bool, dst, src *safeWSConn, errc chan error) {
		for {
			msgType, msg, err := src.ReadMessage()
			if err != nil {
				m := websocket.FormatCloseMessage(websocket.CloseNormalClosure, truncateCloseReason(fmt.Sprintf("%v", err), maxWSCloseReasonBytes))
				if e, ok := err.(*websocket.CloseError); ok {
					if e.Code != websocket.CloseNoStatusReceived && e.Code != websocket.CloseAbnormalClosure {
						m = websocket.FormatCloseMessage(e.Code, truncateCloseReason(e.Text, maxWSCloseReasonBytes))
					}
				}
				_ = dst.WriteMessage(websocket.CloseMessage, m)
				errc <- err
				break
			}
			if limit && len(msg) > 0 {
				methods, res, err := parseMessage(msg, ip)
				if err != nil {
					_ = src.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, truncateCloseReason(fmt.Sprintf("%v", err), maxWSCloseReasonBytes)))
					errc <- err
					break
				}
				ctx = gotils.With(ctx, "remoteIp", ip)
				ctx = gotils.With(ctx, "methods", methods)
				if len(methods) > 0 {
					_, resp := w.Transport.block(ctx, res)
					if resp != nil {
						errMsg := "request blocked"
						if er, ok := resp.(ErrResponse); ok {
							errMsg = er.Error.Message
						}
						_ = src.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.ClosePolicyViolation, truncateCloseReason(errMsg, maxWSCloseReasonBytes)))
						errc <- errors.New(errMsg)
						break
					}
				}
			}
			if len(msg) == 0 { // workaround for empty message and a wrong type
				if limit {
					msgType = websocket.PingMessage
				} else {
					msgType = websocket.PongMessage
				}
			}
			err = dst.WriteMessage(msgType, msg)
			if err != nil {
				errc <- err
				break
			}
		}
	}
	ip := getIP(req)
	go replicateWebsocketConn(ctx, ip, true, connBackend, connPub, errBackend)
	go replicateWebsocketConn(ctx, ip, false, connPub, connBackend, errClient)

	var message string
	select {
	case err = <-errClient:
		message = "websocketproxy: Error when copying from backend to client: %v"
	case err = <-errBackend:
		message = "websocketproxy: Error when copying from client to backend: %v"
	}
	if e, ok := err.(*websocket.CloseError); !ok || (e.Code != websocket.CloseNormalClosure && e.Code != websocket.CloseGoingAway) {
		gotils.L(ctx).Error().Printf("%s %s", message, err)
	}
}

func copyHeader(dst, src http.Header) {
	for k, vv := range src {
		for _, v := range vv {
			dst.Add(k, v)
		}
	}
}

func copyResponse(rw http.ResponseWriter, resp *http.Response) error {
	copyHeader(rw.Header(), resp.Header)
	rw.WriteHeader(resp.StatusCode)
	defer resp.Body.Close()

	_, err := io.Copy(rw, resp.Body)
	return err
}
