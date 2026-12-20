package main

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/sirupsen/logrus"
	"github.com/xpzouying/xiaohongshu-mcp/xiaohongshu"
)

const received = "message.received"

type pendingEvent struct {
	At       int64
	Attempts int
	Next     time.Time
}

type subscription struct {
	ID, URL           string
	Key               []byte
	Previous          []byte
	RotateUntil       time.Time
	Verified, Expires time.Time
	Start             int64
	Seen              map[string]int64
	Claimed           map[string]int64
	Pending           map[string]pendingEvent
}

// 每个实例只服务一个账号和一个接管任务。
type eventServer struct {
	mu                        sync.Mutex
	account, peer, host, path string
	primary, fallback         deliveryService
	cancelDelivery            context.CancelFunc
	box                       cipher.AEAD
	client                    *http.Client
	sub                       *subscription
}

type deliveryService struct {
	url, token string
}

func deliveryFromEnv(prefix string) (deliveryService, error) {
	d := deliveryService{os.Getenv(prefix + "_URL"), os.Getenv(prefix + "_TOKEN")}
	if d.url == "" && d.token == "" {
		return d, nil
	}
	u, err := url.Parse(d.url)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Fragment != "" || u.RawQuery != "" || d.token == "" {
		return deliveryService{}, errors.New(prefix + " 投递服务配置无效")
	}
	return d, nil
}

func newEvents(token string) (*eventServer, error) {
	path := os.Getenv("MCP_EVENTS_FILE")
	if path == "" {
		return nil, nil
	}
	e := &eventServer{path: path, account: os.Getenv("MCP_EVENTS_ACCOUNT"), peer: os.Getenv("MCP_EVENTS_PEER"), host: os.Getenv("MCP_EVENTS_HOST"), client: webhookClient()}
	key, err := base64.StdEncoding.DecodeString(os.Getenv("MCP_EVENTS_KEY"))
	if err != nil || len(key) != 32 || token == "" || e.account == "" || e.host == "" {
		return nil, errors.New("MCP Events 配置不完整")
	}
	if e.primary, err = deliveryFromEnv("MCP_EVENTS_DISPATCH"); err != nil {
		return nil, err
	}
	if e.fallback, err = deliveryFromEnv("MCP_EVENTS_FALLBACK"); err != nil {
		return nil, err
	}
	if e.fallback.url != "" && (e.primary.url == "" || e.primary.url == e.fallback.url || e.primary.token == e.fallback.token) {
		return nil, errors.New("备用投递服务需要独立入口和凭证")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	e.box, err = cipher.NewGCMWithRandomNonce(block)
	if err != nil {
		return nil, err
	}
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return e, nil
	}
	if err != nil {
		return nil, err
	}
	plain, err := e.box.Open(nil, nil, raw, e.scope())
	if err != nil {
		return nil, err
	}
	return e, json.Unmarshal(plain, &e.sub)
}

func (e *eventServer) scope() []byte { return []byte(e.account + "\x00" + e.peer + "\x00" + e.host) }

// 先原子落盘，再发布内存状态。失败时保留上一版游标和待投递队列。
func (e *eventServer) save(s *subscription) error {
	plain, err := json.Marshal(s)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(e.path), ".events-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(e.box.Seal(nil, nil, plain, e.scope()))
	if err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if err = os.Rename(f.Name(), e.path); err != nil {
		return err
	}
	if s == nil && e.cancelDelivery != nil {
		e.cancelDelivery()
	}
	e.sub = s
	return nil
}

// 发送前持久化占位，送达不明时也不自动补发。
func (e *eventServer) claim(peer string, at int64) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	if at <= 0 || e.sub == nil || !time.Now().Before(e.sub.Expires) ||
		e.sub.Seen[peer] != at || e.sub.Claimed[peer] >= at {
		return false
	}
	s := *e.sub
	s.Claimed = maps.Clone(s.Claimed)
	if s.Claimed == nil {
		s.Claimed = make(map[string]int64)
	}
	s.Claimed[peer] = at
	return e.save(&s) == nil
}

func (e *eventServer) run(ctx context.Context) {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		e.poll(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (e *eventServer) poll(ctx context.Context) {
	defer func() {
		if recover() != nil {
			logrus.Warn("私信事件检查中断")
		}
	}()
	e.mu.Lock()
	s := e.sub
	e.mu.Unlock()
	if s == nil {
		return
	}
	if !time.Now().Before(s.Expires) {
		e.mu.Lock()
		defer e.mu.Unlock()
		if e.sub == s && e.save(nil) != nil {
			logrus.Warn("清理过期订阅失败")
		}
		return
	}
	chats := e.readChats(ctx)
	if chats == nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 105*time.Second)
	defer cancel()
	if err := e.process(ctx, s, chats, time.Now().UTC()); err != nil {
		logrus.Warn("私信事件状态保存失败")
	}
}

// 在联网投递前释放浏览器名额，避免等待冷启动时占用标签页。
func (e *eventServer) readChats(ctx context.Context) []xiaohongshu.Chat {
	ctx, cancel := context.WithTimeout(ctx, 50*time.Second)
	defer cancel()
	page, done, err := openReadPage(ctx, 1)
	if err != nil {
		logrus.Warn("私信事件页面不可用")
		return nil
	}
	defer done()
	list, err := xiaohongshu.NewChatAction(page).List(ctx)
	if err != nil {
		logrus.Warn("私信事件列表不可用")
		return nil
	}
	user, err := xiaohongshu.NewLogin(page).CurrentUser(ctx)
	if err != nil || user.UserID != e.account {
		logrus.Warn("私信事件账号未确认")
		return nil
	}
	return list.Chats
}

// 单个轮询协程按序投递。等待回调时允许取消订阅和登记回复。
func (e *eventServer) deliverLocked(ctx context.Context, s *subscription, id string, body []byte) int {
	ctx, cancel := context.WithDeadline(ctx, s.Expires)
	e.cancelDelivery = cancel
	e.mu.Unlock()
	defer func() {
		cancel()
		e.mu.Lock()
		e.cancelDelivery = nil
	}()
	status, _ := e.post(ctx, s, id, body)
	return status
}

func eventID(account, peer string, at int64) string {
	return fmt.Sprintf("evt_%x", sha256.Sum256([]byte(fmt.Sprintf("%s/%s/%d", account, peer, at))))
}

// 只处理新未读会话。连续来信合并到最新时间，已读或人工接手后停止重试。
func (e *eventServer) process(ctx context.Context, current *subscription, chats []xiaohongshu.Chat, now time.Time) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.sub != current || !now.Before(current.Expires) {
		return nil
	}
	s := *current
	s.Seen = maps.Clone(current.Seen)
	s.Pending = maps.Clone(current.Pending)
	dirty := false
	ready := map[string]bool{}
	for _, c := range chats {
		id, at := c.UserID, c.LastMillis
		if id == "" || id == e.account || e.peer != "" && id != e.peer || at <= s.Start || at > now.UnixMilli() || at < s.Seen[id] {
			continue
		}
		if at > s.Seen[id] {
			dirty = true
			s.Seen[id] = at
			delete(s.Pending, id)
			if c.Unread > 0 {
				s.Pending[id] = pendingEvent{At: at}
			}
		}
		p, ok := s.Pending[id]
		if !ok {
			continue
		}
		if c.Unread <= 0 || s.Claimed[id] >= at {
			delete(s.Pending, id)
			dirty = true
			continue
		}
		if !now.Before(p.Next) {
			ready[id] = true
		}
	}
	if dirty {
		if err := e.save(&s); err != nil {
			return err
		}
	}
	for id := range ready {
		if ctx.Err() != nil || !time.Now().Before(s.Expires) {
			break
		}
		p := s.Pending[id]
		eid := eventID(e.account, id, p.At)
		body, _ := json.Marshal(map[string]any{"eventId": eid, "timestamp": time.UnixMilli(p.At).UTC(), "name": received, "cursor": nil, "data": map[string]any{"user_id": id, "last_message_ms": p.At}})
		before := e.sub
		status := e.deliverLocked(ctx, before, eid, body)
		logrus.Infof("私信事件投递 id=%s attempt=%d http=%d", eid[:12], p.Attempts+1, status)
		if e.sub != before {
			if e.sub == nil || e.sub.ID != before.ID || e.sub.Start != before.Start || e.sub.Pending[id] != p {
				return nil
			}
			// 续订或并发登记回复后，从最新快照确认这次投递。
			s = *e.sub
		}
		if status == 410 {
			return e.save(nil)
		}
		next := s
		next.Pending = maps.Clone(s.Pending)
		delete(next.Pending, id)
		p.Attempts++
		if (status == 0 || status == 408 || status == 429 || status >= 500) && p.Attempts < 8 {
			p.Next = now.Add(time.Minute << (p.Attempts - 1))
			next.Pending[id] = p
		} else if status < 200 || status >= 300 {
			logrus.Warnf("私信事件投递终止 HTTP %d", status)
		}
		if err := e.save(&next); err != nil {
			return err
		}
		s = next
	}
	return nil
}
