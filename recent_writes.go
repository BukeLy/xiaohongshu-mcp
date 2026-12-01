package main

import (
	"strings"
	"sync"
	"time"

	"github.com/sirupsen/logrus"
)

// dedupWindow 内同样的写操作只执行一次。
// 客户端（ChatGPT、Claude connector）超时断开后会重试，而服务端原请求还在跑，
// 不拦就会发出两篇笔记、两条评论。客户端的超时我们改不了，只能在这里拦。
const dedupWindow = 30 * time.Minute

const dupMessage = "30 分钟内已发过同样内容，判定为重试，未重复执行"

// recentWrites 记最近成功的写操作。
// 必须在拿到浏览器名额之后查：重试排在原请求后面，轮到它时原请求已经记下。
// shortcut: 只存内存，服务重启就清空；需要跨重启时再落盘。
type recentWrites struct {
	mu   sync.Mutex
	done map[string]time.Time
}

// seen 报告 key 是否在 dedupWindow 内成功执行过。
func (r *recentWrites) seen(key string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()

	t, ok := r.done[key]
	if ok && time.Since(t) < dedupWindow {
		logrus.Warnf("重复的写请求，跳过: %q", key)
		return true
	}
	return false
}

// add 记下一次成功的写操作，顺手清掉过期记录。
func (r *recentWrites) add(key string) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.done == nil {
		r.done = map[string]time.Time{}
	}
	for k, t := range r.done {
		if time.Since(t) >= dedupWindow {
			delete(r.done, k)
		}
	}
	r.done[key] = time.Now()
}

func writeKey(parts ...string) string { return strings.Join(parts, "\x00") }
