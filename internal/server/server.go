// Package server accepts AHP WebSocket connections: it checks the upgrade,
// frames JSON-RPC, answers protocol errors, and queues each connection's
// writes so the host never blocks on a slow client.
package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"

	"github.com/cdupuis/sbx-ahp/internal/config"
	"github.com/cdupuis/sbx-ahp/internal/host"
)

const (
	readLimit             = 8 << 20
	queueMaxMessages      = 1000
	queueMaxBytes         = 32 << 20
	writeTimeout          = 10 * time.Second
	handshakeTimeout      = 10 * time.Second
	pingInterval          = 30 * time.Second
	pongTimeout           = 30 * time.Second
	authFailureDelay      = 500 * time.Millisecond
	closeHandshakeTimeout = 5 * time.Second
	maxDelayedFailure     = 32
)

// Options configure a Server.
type Options struct {
	Host         *host.Host
	Tokens       *TokenStore
	AllowOrigins []string // normalized
	// AllowQueryToken also accepts the token as the tkn query parameter.
	AllowQueryToken bool
	MaxClients      int
	Logger          *slog.Logger
}

// Server is the HTTP handler of the AHP endpoint.
type Server struct {
	opts    Options
	log     *slog.Logger
	clients atomic.Int64
	delayed atomic.Int64
	authLog rateLimitedLog
	wg      sync.WaitGroup
}

// New returns a Server.
func New(opts Options) *Server {
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.DiscardHandler)
	}
	return &Server{opts: opts, log: opts.Logger}
}

// HTTPServer wraps the handler with the request limits sbx-ahp requires.
func (s *Server) HTTPServer() *http.Server {
	return &http.Server{
		Handler:           s,
		ReadHeaderTimeout: 10 * time.Second,
		MaxHeaderBytes:    16 << 10,
		IdleTimeout:       60 * time.Second,
		ErrorLog:          slog.NewLogLogger(s.log.Handler(), slog.LevelDebug),
	}
}

// Wait blocks until every connection has ended.
func (s *Server) Wait() { s.wg.Wait() }

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/ahp" || r.Method != http.MethodGet {
		http.NotFound(w, r)
		return
	}
	presented, hasBearer := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !hasBearer && s.opts.AllowQueryToken {
		if q := r.URL.Query().Get("tkn"); q != "" {
			presented, hasBearer = q, true
		}
	}
	ok, available := s.opts.Tokens.check(presented)
	if !available {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	if !hasBearer || !ok {
		s.authLog.log(s.log, r.RemoteAddr)
		if s.delayed.Add(1) <= maxDelayedFailure {
			t := time.NewTimer(authFailureDelay)
			select {
			case <-t.C:
			case <-r.Context().Done():
				t.Stop()
			}
		}
		s.delayed.Add(-1)
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	if origin := r.Header.Get("Origin"); origin != "" {
		n, err := config.NormalizeOrigin(origin)
		if err != nil || !slices.Contains(s.opts.AllowOrigins, n) {
			s.log.Info("Refused a connection from a disallowed origin", "remote", r.RemoteAddr, "origin", origin)
			w.WriteHeader(http.StatusForbidden)
			return
		}
	}
	for {
		n := s.clients.Load()
		if n >= int64(s.opts.MaxClients) {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if s.clients.CompareAndSwap(n, n+1) {
			break
		}
	}
	ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
	if err != nil {
		s.clients.Add(-1)
		s.log.Debug("WebSocket upgrade failed", "remote", r.RemoteAddr, "error", err)
		return
	}
	ws.SetReadLimit(readLimit)
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		defer s.clients.Add(-1)
		s.serve(ws, r.RemoteAddr)
	}()
}

// rateLimitedLog logs authentication failures at most once a second, with
// the number of failures it left out.
type rateLimitedLog struct {
	mu         sync.Mutex
	last       time.Time
	suppressed int
}

func (l *rateLimitedLog) log(log *slog.Logger, remote string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	if now.Sub(l.last) < time.Second {
		l.suppressed++
		return
	}
	log.Info("Refused a connection without a valid token", "remote", remote, "suppressed", l.suppressed)
	l.last, l.suppressed = now, 0
}

// conn is one WebSocket connection. It implements host.Peer.
type conn struct {
	ws     *websocket.Conn
	remote string
	log    *slog.Logger
	ctx    context.Context
	cancel context.CancelFunc

	mu      sync.Mutex
	queue   [][]byte
	bytes   int
	wake    chan struct{}
	closing *closeRequest
	ready   atomic.Bool
}

type closeRequest struct {
	code   websocket.StatusCode
	reason string
	now    bool // drop the queue
}

func (c *conn) RemoteAddr() string { return c.remote }

func (c *conn) Initialized() { c.ready.Store(true) }

func (c *conn) Send(msg []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closing != nil {
		return
	}
	if len(c.queue) > 0 && (len(c.queue) >= queueMaxMessages || c.bytes+len(msg) > queueMaxBytes) {
		c.log.Warn("Client is too slow; closing its connection", "remote", c.remote, "queued", len(c.queue), "queued_bytes", c.bytes)
		c.closing = &closeRequest{code: websocket.StatusPolicyViolation, reason: "outbound queue overflow", now: true}
		c.signal()
		return
	}
	c.queue = append(c.queue, msg)
	c.bytes += len(msg)
	c.signal()
}

func (c *conn) Close(code websocket.StatusCode, reason string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closing == nil {
		c.closing = &closeRequest{code: code, reason: reason}
	}
	c.signal()
}

func (c *conn) closeNow(code websocket.StatusCode, reason string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closing == nil || !c.closing.now {
		c.closing = &closeRequest{code: code, reason: reason, now: true}
	}
	c.signal()
}

func (c *conn) signal() {
	select {
	case c.wake <- struct{}{}:
	default:
	}
}

func (s *Server) serve(ws *websocket.Conn, remote string) {
	ctx, cancel := context.WithCancel(context.Background())
	c := &conn{ws: ws, remote: remote, log: s.log, ctx: ctx, cancel: cancel, wake: make(chan struct{}, 1)}
	s.log.Info("Connection opened", "remote", remote)
	hc := s.opts.Host.Open(c)

	writerDone := make(chan struct{})
	go func() { c.writeLoop(); close(writerDone) }()
	go c.keepalive()
	handshake := time.AfterFunc(handshakeTimeout, func() {
		if !c.ready.Load() {
			c.closeNow(websocket.StatusPolicyViolation, "initialize or reconnect not received in time")
		}
	})
	defer handshake.Stop()

	s.readLoop(c, hc)
	hc.Close()
	c.mu.Lock()
	closing := c.closing != nil
	c.mu.Unlock()
	if closing {
		select {
		case <-writerDone:
		case <-time.After(closeHandshakeTimeout):
		}
	}
	cancel()
	ws.CloseNow()
	s.log.Info("Connection closed", "remote", remote)
}

func (c *conn) writeLoop() {
	for {
		c.mu.Lock()
		var msg []byte
		var closing *closeRequest
		switch {
		case c.closing != nil && (c.closing.now || len(c.queue) == 0):
			closing = c.closing
		case len(c.queue) > 0:
			msg = c.queue[0]
			c.queue[0] = nil
			c.queue = c.queue[1:]
			c.bytes -= len(msg)
		}
		c.mu.Unlock()
		if closing != nil {
			_ = c.ws.Close(closing.code, closing.reason)
			c.cancel()
			return
		}
		if msg == nil {
			select {
			case <-c.wake:
				continue
			case <-c.ctx.Done():
				return
			}
		}
		wctx, cancel := context.WithTimeout(c.ctx, writeTimeout)
		err := c.ws.Write(wctx, websocket.MessageText, msg)
		cancel()
		if err != nil {
			if c.ctx.Err() == nil {
				c.log.Info("Write to client failed; closing", "remote", c.remote, "error", err)
			}
			_ = c.ws.Close(websocket.StatusPolicyViolation, "write timed out")
			c.cancel()
			return
		}
	}
}

func (c *conn) keepalive() {
	t := time.NewTicker(pingInterval)
	defer t.Stop()
	for {
		select {
		case <-c.ctx.Done():
			return
		case <-t.C:
		}
		pctx, cancel := context.WithTimeout(c.ctx, pongTimeout)
		err := c.ws.Ping(pctx)
		cancel()
		if err != nil && c.ctx.Err() == nil {
			c.log.Info("Client did not answer a ping; closing", "remote", c.remote)
			c.closeNow(websocket.StatusPolicyViolation, "ping timeout")
			return
		}
	}
}

type probe struct {
	ID     json.RawMessage  `json:"id"`
	Method *string          `json:"method"`
	Params json.RawMessage  `json:"params"`
	Result json.RawMessage  `json:"result"`
	Error  *json.RawMessage `json:"error"`
}

type protocolError struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Error   struct {
		Code    int32  `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

func protocolErrorMessage(id json.RawMessage, code int32, message string) []byte {
	if len(id) == 0 {
		id = json.RawMessage("null")
	}
	e := protocolError{JSONRPC: "2.0", ID: id}
	e.Error.Code, e.Error.Message = code, message
	b, _ := json.Marshal(e)
	return b
}

func (s *Server) readLoop(c *conn, hc *host.Conn) {
	for {
		typ, data, err := c.ws.Read(c.ctx)
		if err != nil {
			var ce websocket.CloseError
			if !errors.As(err, &ce) && c.ctx.Err() == nil {
				s.log.Debug("Read from client ended", "remote", c.remote, "error", err)
			}
			return
		}
		if typ != websocket.MessageText {
			c.closeNow(websocket.StatusUnsupportedData, "binary frames are not supported")
			return
		}
		s.handleFrame(c, hc, data)
	}
}

func (s *Server) handleFrame(c *conn, hc *host.Conn, data []byte) {
	trimmed := bytes.TrimLeft(data, " \t\r\n")
	if len(trimmed) > 0 && trimmed[0] == '[' {
		if json.Valid(trimmed) {
			c.Send(protocolErrorMessage(nil, -32600, "batches are not supported; send one message per frame"))
			return
		}
	}
	var p probe
	if err := json.Unmarshal(data, &p); err != nil {
		c.Send(protocolErrorMessage(nil, -32700, "parse error"))
		c.Close(websocket.StatusInvalidFramePayloadData, "parse error")
		return
	}
	if p.Method == nil {
		if p.Result != nil || p.Error != nil {
			s.log.Debug("Dropped a JSON-RPC response from a client", "remote", c.remote)
			return
		}
		c.Send(protocolErrorMessage(p.ID, -32600, "invalid request"))
		return
	}
	var id *uint64
	if len(p.ID) > 0 && string(p.ID) != "null" {
		var n uint64
		if err := json.Unmarshal(p.ID, &n); err != nil {
			c.Send(protocolErrorMessage(p.ID, -32600, "request ids must be numbers"))
			return
		}
		id = &n
	}
	method := *p.Method
	if method == "dispatchAction" && id != nil {
		c.Send(protocolErrorMessage(p.ID, -32600, "dispatchAction is a notification"))
		return
	}
	var params struct {
		Channel *string `json:"channel"`
	}
	if len(p.Params) > 0 {
		_ = json.Unmarshal(p.Params, &params)
	}
	if params.Channel == nil && method != "ping" {
		if id == nil {
			s.log.Debug("Dropped a notification without params.channel", "method", method)
			return
		}
		c.Send(protocolErrorMessage(p.ID, -32602, "params.channel is required"))
		return
	}
	in := host.Inbound{ID: id, Method: method, Params: p.Params}
	if params.Channel != nil {
		in.Channel = *params.Channel
	}
	hc.Handle(in)
}
