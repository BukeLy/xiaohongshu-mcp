package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"time"

	"github.com/sirupsen/logrus"
)

type object = map[string]any
type eventParams struct {
	Name      string
	Arguments map[string]json.RawMessage
	Delivery  struct{ Mode, URL, Secret string }
	TTL       *int64 `json:"ttlMs"`
	Cursor    *string
}

func eventCatalog() object {
	fields := object{"user_id": object{"type": "string"}, "last_message_ms": object{"type": "integer"}}
	return object{"events": []object{{
		"name": received, "description": "新的未读私信。先确认账号，用 list_chats 核对范围，仅读相关会话。回复前重新核对最新来信，send_chat_message 必须传入事件的 last_message_ms 作为 reply_to_ms，以及 get_chat_messages 的 latest_seq 作为 reply_to_seq。已人工回复或不确定时不要发送。",
		"delivery": []string{"webhook"}, "inputSchema": object{"type": "object", "properties": object{}, "additionalProperties": false},
		"payloadSchema": object{"type": "object", "properties": fields, "required": []string{"user_id", "last_message_ms"}, "additionalProperties": false},
	}}}
}

func (e *eventServer) change(ctx context.Context, method string, p eventParams) (object, object) {
	invalid := object{"code": -32602, "message": "Invalid event parameters"}
	d := p.Delivery
	if p.Name != received || len(p.Arguments) != 0 || !validCallback(d.URL, e.host) || p.Cursor != nil {
		return nil, invalid
	}
	id := fmt.Sprintf("sub_%x", sha256.Sum256([]byte(string(e.scope())+"\x00"+received+"\x00"+d.URL)))
	e.mu.Lock()
	defer e.mu.Unlock()
	failed := object{"code": -32603, "message": "Cannot persist subscription"}
	if method == "events/unsubscribe" {
		if e.sub != nil && e.sub.ID == id {
			if e.save(nil) != nil {
				return nil, failed
			}
			logrus.Info("私信事件订阅已取消")
		}
		return object{}, nil
	}
	key, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(d.Secret, "whsec_"))
	if d.Mode != "webhook" || err != nil || len(key) < 16 || len(key) > 128 {
		return nil, invalid
	}
	now := time.Now().UTC()
	s := subscription{ID: id, URL: d.URL, Key: key, Start: now.UnixMilli(), Seen: map[string]int64{}, Pending: map[string]pendingEvent{}}
	if e.sub != nil && now.Before(e.sub.Expires) {
		if e.sub.ID != id {
			return nil, object{"code": -32602, "message": "An active subscription already exists"}
		}
		s = *e.sub
		if !bytes.Equal(key, s.Key) {
			s.Previous = s.Key
			s.RotateUntil = now.Add(5 * time.Minute)
			s.Key = key
		}
	}
	if now.Sub(s.Verified) > time.Hour {
		challenge := rand.Text()
		body, _ := json.Marshal(object{"type": "verification", "challenge": challenge})
		status, data := e.post(ctx, &s, "verify_"+rand.Text(), body)
		var echo struct{ Challenge string }
		if status < 200 || status >= 300 || json.Unmarshal(data, &echo) != nil || subtle.ConstantTimeCompare([]byte(challenge), []byte(echo.Challenge)) != 1 {
			logrus.Warnf("私信事件回调验证失败 http=%d", status)
			reason := "challenge_failed"
			if status == 0 {
				reason = "connection_refused"
			}
			return nil, object{"code": -32015, "message": "Callback verification failed", "data": object{"reason": reason}}
		}
		s.Verified = now
	}
	ttl := 24 * time.Hour
	if p.TTL != nil {
		ttl = time.Duration(max(int64(60000), min(*p.TTL, ttl.Milliseconds()))) * time.Millisecond
	}
	s.Expires = now.Add(ttl)
	if e.save(&s) != nil {
		return nil, failed
	}
	logrus.Infof("私信事件订阅已保存 expires=%s", s.Expires.Format(time.RFC3339))
	return object{"id": id, "refreshBefore": s.Expires, "cursor": nil, "truncated": false}, nil
}

// SDK 尚未注册 Events。扩展两种协议的能力发现，普通工具请求交给原处理器。
func (e *eventServer) wrap(next http.Handler) http.Handler {
	if e == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" {
			next.ServeHTTP(w, r)
			return
		}
		const limit = 128 << 10
		raw, err := io.ReadAll(io.LimitReader(r.Body, limit+1))
		if err != nil {
			w.WriteHeader(400)
			return
		}
		r.Body = io.NopCloser(io.MultiReader(bytes.NewReader(raw), r.Body))
		var req struct {
			JSONRPC, Method string
			ID, Params      json.RawMessage
		}
		if len(raw) > limit || json.Unmarshal(raw, &req) != nil || req.JSONRPC != "2.0" || len(req.ID) == 0 {
			next.ServeHTTP(w, r)
			return
		}
		out := object{"jsonrpc": "2.0", "id": req.ID}
		switch req.Method {
		case "initialize", "server/discover":
			rec := httptest.NewRecorder()
			next.ServeHTTP(rec, r)
			for k, v := range rec.Header() {
				w.Header()[k] = v
			}
			var msg object
			decoder := json.NewDecoder(rec.Body)
			decoder.UseNumber()
			original := rec.Body.Bytes()
			if rec.Code != 200 || decoder.Decode(&msg) != nil {
				w.WriteHeader(rec.Code)
				w.Write(original)
				return
			}
			result, _ := msg["result"].(object)
			caps, _ := result["capabilities"].(object)
			if caps == nil {
				w.Write(original)
				return
			}
			caps["events"] = object{}
			w.Header().Del("Content-Length")
			json.NewEncoder(w).Encode(msg)
			return
		case "events/list":
			out["result"] = eventCatalog()
		case "events/subscribe", "events/unsubscribe":
			var p eventParams
			if json.Unmarshal(req.Params, &p) != nil {
				out["error"] = object{"code": -32602, "message": "Invalid parameters"}
			} else if result, failure := e.change(r.Context(), req.Method, p); failure != nil {
				out["error"] = failure
			} else {
				out["result"] = result
			}
		default:
			next.ServeHTTP(w, r)
			return
		}
		if result, ok := out["result"].(object); ok && r.Header.Get("MCP-Protocol-Version") == "2026-07-28" {
			result["resultType"] = "complete"
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(out)
	})
}
