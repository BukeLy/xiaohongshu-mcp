package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/xpzouying/xiaohongshu-mcp/xiaohongshu"
)

type hookTransport func(*http.Request) (*http.Response, error)

func (f hookTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestEventLifecycle(t *testing.T) {
	t.Setenv("MCP_EVENTS_FALLBACK_URL", "")
	t.Setenv("MCP_EVENTS_FALLBACK_TOKEN", "")
	t.Setenv("MCP_EVENTS_DISPATCH_URL", "")
	t.Setenv("MCP_EVENTS_DISPATCH_TOKEN", "")
	key := bytes.Repeat([]byte{7}, 32)
	encoded := base64.StdEncoding.EncodeToString(key)
	t.Setenv("MCP_EVENTS_FILE", filepath.Join(t.TempDir(), "events"))
	t.Setenv("MCP_EVENTS_KEY", encoded)
	t.Setenv("MCP_EVENTS_ACCOUNT", "owner")
	t.Setenv("MCP_EVENTS_PEER", "peer")
	t.Setenv("MCP_EVENTS_HOST", "receiver.example")
	_, err := newEvents("")
	require.Error(t, err)
	var ids []string
	verified := false
	status := 503
	var e *eventServer
	var router http.Handler
	restart := func() {
		e, err = newEvents("token")
		require.NoError(t, err)
		e.client.Transport = hookTransport(func(r *http.Request) (*http.Response, error) {
			b, err := io.ReadAll(r.Body)
			require.NoError(t, err)
			id := r.Header.Get("webhook-id")
			mac := hmac.New(sha256.New, key)
			mac.Write([]byte(id + "." + r.Header.Get("webhook-timestamp") + "."))
			mac.Write(b)
			require.Equal(t, "v1,"+base64.StdEncoding.EncodeToString(mac.Sum(nil)), r.Header.Get("webhook-signature"))
			require.NotEmpty(t, r.Header.Get("X-MCP-Subscription-Id"))
			res := &http.Response{StatusCode: status, Body: http.NoBody}
			if strings.HasPrefix(id, "verify_") {
				res.StatusCode = 200
				if verified {
					res.Body = io.NopCloser(bytes.NewReader(b))
				}
			} else {
				require.NotContains(t, string(b), "private")
				require.Contains(t, string(b), received)
				ids = append(ids, id)
			}
			return res, nil
		})
		app := NewAppServer(NewXiaohongshuService(), "token")
		app.events = e
		router = setupRoutes(app)
	}
	restart()
	rpc := func(method string, p object) string {
		b, _ := json.Marshal(object{"jsonrpc": "2.0", "id": 1, "method": method, "params": p})
		req := httptest.NewRequest("POST", "/mcp", bytes.NewReader(b))
		req.Header.Set("Authorization", "Bearer token")
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		require.Equal(t, 200, w.Code)
		return w.Body.String()
	}
	require.Contains(t, rpc("initialize", object{"protocolVersion": "2025-11-25", "clientInfo": object{"name": "test", "version": "1"}, "capabilities": object{}}), `"events":{}`)
	require.Contains(t, rpc("events/list", object{}), received)
	d := object{"mode": "webhook", "url": "https://receiver.example/hook", "secret": "whsec_" + encoded}
	p := object{"name": received, "delivery": d}
	require.Contains(t, rpc("events/subscribe", p), "-32015")
	require.Nil(t, e.sub)
	verified = true
	require.Contains(t, rpc("events/subscribe", p), "refreshBefore")
	raw, err := os.ReadFile(e.path)
	require.NoError(t, err)
	require.NotContains(t, string(raw), "receiver.example")
	now := time.Now().UTC().Add(time.Second)
	c := xiaohongshu.Chat{UserID: "peer", LastMillis: now.UnixMilli(), LastMessage: "private", Unread: 1}
	run := func() {
		require.NoError(t, e.process(t.Context(), e.sub, []xiaohongshu.Chat{c, {UserID: "other", LastMillis: now.UnixMilli(), Unread: 1}}, now))
	}
	at := c.LastMillis
	c.LastMillis = e.sub.Start
	run()
	require.Empty(t, ids)
	c.LastMillis = at
	run()
	restart()
	run()
	require.Len(t, ids, 1)
	now = now.Add(time.Minute)
	status = 200
	run()
	run()
	require.Len(t, ids, 2)
	require.Equal(t, ids[0], ids[1])
	require.True(t, e.claim("peer", at))
	restart()
	require.False(t, e.claim("peer", at))
	require.False(t, e.claim("other", at))
	c.LastMillis++
	status = 503
	run()
	c.Unread = 0
	now = now.Add(time.Minute)
	run()
	require.Empty(t, e.sub.Pending)
	require.Len(t, ids, 3)
	c.LastMillis++
	c.Unread = 1
	run()
	require.Len(t, e.sub.Pending, 1)
	delete(d, "secret")
	for range 2 {
		require.Contains(t, rpc("events/unsubscribe", p), `"result":{}`)
	}
	restart()
	require.Nil(t, e.sub)
}

func TestCallbackBoundary(t *testing.T) {
	for _, ip := range []string{"::1", "::ffff:127.0.0.1", "169.254.169.254", "10.0.0.1", "100.64.1.1", "fc00::1", "192.0.2.1"} {
		require.False(t, publicDestination(netip.MustParseAddr(ip)))
	}
	for _, u := range []string{"http://example.org", "https://example.org@localhost", "https://example.org:80", "https://example.org.evil"} {
		require.False(t, validCallback(u, "example.org"))
	}
}

func TestEventRefreshAndExpiry(t *testing.T) {
	t.Setenv("MCP_EVENTS_FALLBACK_URL", "")
	t.Setenv("MCP_EVENTS_FALLBACK_TOKEN", "")
	t.Setenv("MCP_EVENTS_FILE", filepath.Join(t.TempDir(), "events"))
	t.Setenv("MCP_EVENTS_ACCOUNT", "owner")
	t.Setenv("MCP_EVENTS_PEER", "peer")
	t.Setenv("MCP_EVENTS_HOST", "receiver.example")
	t.Setenv("MCP_EVENTS_DISPATCH_URL", "")
	t.Setenv("MCP_EVENTS_DISPATCH_TOKEN", "")
	t.Setenv("MCP_EVENTS_KEY", base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{1}, 32)))
	e, err := newEvents("token")
	require.NoError(t, err)
	var verifications int
	var signatures []string
	status := http.StatusRequestEntityTooLarge
	e.client.Transport = hookTransport(func(r *http.Request) (*http.Response, error) {
		if strings.HasPrefix(r.Header.Get("webhook-id"), "verify_") {
			verifications++
			return &http.Response{StatusCode: 200, Body: r.Body}, nil
		}
		signatures = append(signatures, r.Header.Get("webhook-signature"))
		return &http.Response{StatusCode: status, Body: http.NoBody}, nil
	})
	var p eventParams
	p.Name = received
	p.Delivery.Mode = "webhook"
	p.Delivery.URL = "https://receiver.example/dm"
	p.Delivery.Secret = base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{2}, 32))
	result, fail := e.change(t.Context(), "events/subscribe", p)
	require.Nil(t, fail)
	start := e.sub.Start
	p.Delivery.Secret = base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{3}, 32))
	ttl := int64(120000)
	p.TTL = &ttl
	refresh, fail := e.change(t.Context(), "events/subscribe", p)
	require.Nil(t, fail)
	require.Equal(t, result["id"], refresh["id"])
	require.Equal(t, 1, verifications)
	require.Equal(t, start, e.sub.Start)
	require.LessOrEqual(t, time.Until(e.sub.Expires), 2*time.Minute)

	c := xiaohongshu.Chat{UserID: "peer", LastMillis: start + 1, Unread: 1}
	now := time.UnixMilli(start + 10)
	run := func(when time.Time) { require.NoError(t, e.process(t.Context(), e.sub, []xiaohongshu.Chat{c}, when)) }
	run(now)
	require.Empty(t, e.sub.Pending)
	run(now.Add(time.Minute))
	require.Len(t, signatures, 1)
	require.Len(t, strings.Fields(signatures[0]), 2)
	c.LastMillis++
	run(e.sub.Expires)
	require.Len(t, signatures, 1)
	t.Setenv("MCP_EVENTS_ACCOUNT", "other")
	_, err = newEvents("token")
	require.Error(t, err)
	status = http.StatusGone
	run(now)
	require.Nil(t, e.sub)
}

func TestEventDispatch(t *testing.T) {
	t.Setenv("MCP_EVENTS_FALLBACK_URL", "")
	t.Setenv("MCP_EVENTS_FALLBACK_TOKEN", "")
	t.Setenv("MCP_EVENTS_FILE", filepath.Join(t.TempDir(), "events"))
	t.Setenv("MCP_EVENTS_ACCOUNT", "owner")
	t.Setenv("MCP_EVENTS_HOST", "receiver.example")
	t.Setenv("MCP_EVENTS_KEY", base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{1}, 32)))
	t.Setenv("MCP_EVENTS_DISPATCH_TOKEN", "dispatch-token")
	for _, invalid := range []string{"", "http://dispatch.example", "https://user@dispatch.example", "https://dispatch.example/send?token=abc"} {
		t.Setenv("MCP_EVENTS_DISPATCH_URL", invalid)
		_, err := newEvents("upstream")
		require.Error(t, err)
	}
	const endpoint = "https://dispatch.example:8443/deliver"
	t.Setenv("MCP_EVENTS_DISPATCH_URL", endpoint)
	e, err := newEvents("upstream")
	require.NoError(t, err)
	s := &subscription{ID: "sub", URL: "https://receiver.example/subscribe", Key: bytes.Repeat([]byte{3}, 32)}
	body := []byte(`{"type":"verification","challenge":"test"}`)
	calls := 0
	e.client.Transport = hookTransport(func(r *http.Request) (*http.Response, error) {
		calls++
		require.Equal(t, endpoint, r.URL.String())
		require.Equal(t, s.URL, r.Header.Get("X-MCP-Callback"))
		require.Equal(t, "Bearer dispatch-token", r.Header.Get("Authorization"))
		require.Equal(t, "sub", r.Header.Get("X-MCP-Subscription-ID"))
		require.NotEmpty(t, r.Header.Get("webhook-signature"))
		b, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		require.Equal(t, body, b)
		return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(body))}, nil
	})
	status, resp := e.post(t.Context(), s, "id", body)
	require.Equal(t, 200, status)
	require.Equal(t, body, resp)
	s.URL = "https://untrusted.example/subscribe"
	status, _ = e.post(t.Context(), s, "id", body)
	require.Zero(t, status)
	require.Equal(t, 1, calls)
	t.Setenv("MCP_EVENTS_FALLBACK_URL", "https://backup.example/deliver")
	_, err = newEvents("upstream")
	require.Error(t, err)
	t.Setenv("MCP_EVENTS_FALLBACK_TOKEN", "dispatch-token")
	_, err = newEvents("upstream")
	require.Error(t, err)
	t.Setenv("MCP_EVENTS_FALLBACK_TOKEN", "backup-token")
	_, err = newEvents("upstream")
	require.NoError(t, err)
}

func TestColdFallbackDelivery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := &eventServer{host: "receiver.example", client: webhookClient(), primary: deliveryService{"https://primary.example/deliver", "first"}, fallback: deliveryService{"https://backup.example/deliver", "second"}}
		s := &subscription{ID: "sub", URL: "https://receiver.example/subscribe", Key: bytes.Repeat([]byte{3}, 32)}
		body := []byte(`{"name":"message.received"}`)
		start := time.Now()
		var signatures []string
		probes := 0
		e.client.Transport = hookTransport(func(r *http.Request) (*http.Response, error) {
			if r.Method == http.MethodGet {
				probes++
				require.Equal(t, "https://backup.example/health", r.URL.String())
				require.Empty(t, r.Header.Get("Authorization"))
				require.Empty(t, r.Header.Get("X-MCP-Callback"))
				require.Empty(t, r.Header.Get("webhook-signature"))
				require.Nil(t, r.Body)
				if probes <= 2 {
					<-r.Context().Done()
					return nil, r.Context().Err()
				}
				time.Sleep(7 * time.Second)
				return &http.Response{StatusCode: 200, Body: http.NoBody}, nil
			}
			require.Equal(t, "event", r.Header.Get("webhook-id"))
			require.Equal(t, s.URL, r.Header.Get("X-MCP-Callback"))
			b, err := io.ReadAll(r.Body)
			require.NoError(t, err)
			require.Equal(t, body, b)
			signatures = append(signatures, r.Header.Get("webhook-signature"))
			if len(signatures) == 1 {
				require.Equal(t, e.primary.url, r.URL.String())
				require.Equal(t, "Bearer first", r.Header.Get("Authorization"))
				<-r.Context().Done()
				return nil, r.Context().Err()
			}
			require.Equal(t, e.fallback.url, r.URL.String())
			require.Equal(t, "Bearer second", r.Header.Get("Authorization"))
			require.NoError(t, r.Context().Err())
			return &http.Response{StatusCode: 204, Body: http.NoBody}, nil
		})
		status, _ := e.post(t.Context(), s, "event", body)
		require.Equal(t, 204, status)
		require.Equal(t, 3, probes)
		require.Equal(t, 60*time.Second, time.Since(start))
		require.Len(t, signatures, 2)
		require.NotEqual(t, signatures[0], signatures[1])
		for _, code := range []int{200, 400, 401, 403, 410, 413, 429, 503} {
			calls := 0
			e.client.Transport = hookTransport(func(r *http.Request) (*http.Response, error) {
				if r.Method == http.MethodGet {
					return &http.Response{StatusCode: 200, Body: http.NoBody}, nil
				}
				calls++
				if calls == 1 {
					return &http.Response{StatusCode: code, Body: http.NoBody}, nil
				}
				return &http.Response{StatusCode: 204, Body: http.NoBody}, nil
			})
			status, _ = e.post(t.Context(), s, "event", body)
			if code == 503 {
				require.Equal(t, 2, calls)
				require.Equal(t, 204, status)
			} else {
				require.Equal(t, 1, calls)
				require.Equal(t, code, status)
			}
		}
	})
}

func TestUnsubscribeCancelsPendingDelivery(t *testing.T) {
	t.Setenv("MCP_EVENTS_FILE", filepath.Join(t.TempDir(), "events"))
	t.Setenv("MCP_EVENTS_ACCOUNT", "owner")
	t.Setenv("MCP_EVENTS_PEER", "peer")
	t.Setenv("MCP_EVENTS_HOST", "receiver.example")
	t.Setenv("MCP_EVENTS_KEY", base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{3}, 32)))
	t.Setenv("MCP_EVENTS_DISPATCH_URL", "https://primary.example/dispatch")
	t.Setenv("MCP_EVENTS_DISPATCH_TOKEN", "first")
	t.Setenv("MCP_EVENTS_FALLBACK_URL", "https://backup.example/dispatch")
	t.Setenv("MCP_EVENTS_FALLBACK_TOKEN", "second")
	e, err := newEvents("token")
	require.NoError(t, err)
	var p eventParams
	p.Name = received
	p.Delivery.Mode = "webhook"
	p.Delivery.URL = "https://receiver.example/callback"
	p.Delivery.Secret = base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{1}, 32))
	e.client.Transport = hookTransport(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Body: r.Body}, nil
	})
	_, failure := e.change(t.Context(), "events/subscribe", p)
	require.Nil(t, failure)
	started := make(chan struct{})
	done := make(chan error, 1)
	calls := 0
	e.client.Transport = hookTransport(func(r *http.Request) (*http.Response, error) {
		calls++
		if calls == 1 {
			close(started)
		}
		<-r.Context().Done()
		return nil, r.Context().Err()
	})
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	now := time.Now().Add(time.Second)
	go func() {
		done <- e.process(ctx, e.sub, []xiaohongshu.Chat{{UserID: "peer", LastMillis: now.UnixMilli(), Unread: 1}}, now)
	}()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("未开始投递")
	}
	_, failure = e.change(ctx, "events/unsubscribe", p)
	require.Nil(t, failure)
	require.NoError(t, <-done)
	require.NoError(t, ctx.Err())
	require.Equal(t, 1, calls)
	require.Nil(t, e.sub)
}

func TestEventDiscovery(t *testing.T) {
	app := NewAppServer(NewXiaohongshuService(), "token")
	app.events = &eventServer{}
	router := setupRoutes(app)
	for _, method := range []string{"server/discover", "events/list"} {
		t.Run(method, func(t *testing.T) {
			params := object{"_meta": object{
				"io.modelcontextprotocol/protocolVersion":    "2026-07-28",
				"io.modelcontextprotocol/clientCapabilities": object{},
				"io.modelcontextprotocol/clientInfo":         object{"name": "client", "version": "1"},
			}}
			body, err := json.Marshal(object{"jsonrpc": "2.0", "method": method, "id": "discovery", "params": params})
			require.NoError(t, err)
			post := func(token string) *httptest.ResponseRecorder {
				req := httptest.NewRequest("POST", "/mcp", bytes.NewReader(body))
				req.Header.Set("Authorization", "Bearer "+token)
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("Accept", "application/json, text/event-stream")
				req.Header.Set("MCP-Protocol-Version", "2026-07-28")
				req.Header.Set("Mcp-Method", method)
				w := httptest.NewRecorder()
				router.ServeHTTP(w, req)
				return w
			}
			require.Equal(t, http.StatusUnauthorized, post("other").Code)
			w := post("token")
			require.Equal(t, http.StatusOK, w.Code, w.Body.String())
			var response struct {
				ID     string
				Result struct {
					Capabilities object
					ResultType   string
					Events       []struct{ Name string }
				}
			}
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &response))
			require.Equal(t, "discovery", response.ID)
			require.Equal(t, "complete", response.Result.ResultType)
			if method == "server/discover" {
				require.Contains(t, response.Result.Capabilities, "events")
				require.Contains(t, response.Result.Capabilities, "tools")
			} else {
				require.Len(t, response.Result.Events, 1)
				require.Equal(t, received, response.Result.Events[0].Name)
			}
		})
	}
}
