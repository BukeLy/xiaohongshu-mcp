package main

import (
	"bytes"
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
	"time"

	"github.com/stretchr/testify/require"
	"github.com/xpzouying/xiaohongshu-mcp/xiaohongshu"
)

type hookTransport func(*http.Request) (*http.Response, error)

func (f hookTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestEventLifecycle(t *testing.T) {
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
