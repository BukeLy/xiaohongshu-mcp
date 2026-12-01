package main

import (
	"testing"
	"time"
)

func TestRecentWrites(t *testing.T) {
	var r recentWrites
	key := writeKey("comment", "feed1", "你好")

	if r.seen(key) {
		t.Fatal("没执行过，却判成重复")
	}
	r.add(key)
	if !r.seen(key) {
		t.Fatal("刚执行过，重试没被拦下")
	}
	if r.seen(writeKey("comment", "feed1", "你好！")) || r.seen(writeKey("comment", "feed2", "你好")) {
		t.Fatal("内容或目标不同，不该判成重复")
	}

	// 过期：放行，并在下次 add 时清掉。
	r.done[key] = time.Now().Add(-dedupWindow)
	if r.seen(key) {
		t.Fatal("超过去重窗口，仍判成重复")
	}
	r.add(writeKey("comment", "feed2", "x"))
	if _, ok := r.done[key]; ok {
		t.Fatal("过期记录没有清掉")
	}
}
