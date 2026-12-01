package main

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/xpzouying/headless_browser"
)

func noBrowser() *headless_browser.Browser { return nil }

// take 用不会取消的 ctx 拿名额。
func take() *queuedBrowser {
	b, _ := queueBrowser(context.Background(), noBrowser)
	return b
}

func TestQueueBrowserWaitsForRelease(t *testing.T) {
	first := take()

	got := make(chan *queuedBrowser)
	go func() { got <- take() }()

	select {
	case <-got:
		t.Fatal("第二个浏览器在第一个关闭前就启动了")
	case <-time.After(100 * time.Millisecond):
	}

	first.release()
	select {
	case second := <-got:
		second.release()
	case <-time.After(time.Second):
		t.Fatal("第一个关闭后，第二个仍在排队")
	}
}

func TestQueueBrowserGivesUpWhenCanceled(t *testing.T) {
	// 排队中被取消：立刻放弃。
	held := take()
	ctx, cancel := context.WithCancel(context.Background())
	errc := make(chan error)
	go func() {
		_, err := queueBrowser(ctx, noBrowser)
		errc <- err
	}()
	cancel()
	select {
	case err := <-errc:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("想要 context.Canceled，拿到 %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("请求取消后仍在排队")
	}
	held.release()

	// 已取消且名额空闲：也不能启动。select 随机选分支，多试几次。
	for range 20 {
		if _, err := queueBrowser(ctx, noBrowser); err == nil {
			t.Fatal("请求已取消，仍拿到了浏览器")
		}
	}

	// 取消的请求没有占走名额。
	done := make(chan struct{})
	go func() {
		take().release()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("取消的请求占走了名额")
	}
}

func TestQueueBrowserWatchdog(t *testing.T) {
	defer func(h time.Duration, f func()) { maxBrowserHold, browserStuck = h, f }(maxBrowserHold, browserStuck)
	stuck := make(chan struct{}, 1)
	maxBrowserHold = 50 * time.Millisecond
	browserStuck = func() { stuck <- struct{}{} }

	take().release()
	select {
	case <-stuck:
		t.Fatal("按时归还了，却被当成卡死")
	case <-time.After(150 * time.Millisecond):
	}

	held := take()
	defer held.release()
	select {
	case <-stuck:
	case <-time.After(time.Second):
		t.Fatal("占用超时没有触发 browserStuck")
	}
}

func TestQueueBrowserReleasesWhenLaunchPanics(t *testing.T) {
	func() {
		defer func() { _ = recover() }()
		queueBrowser(context.Background(), func() *headless_browser.Browser { panic("launch failed") })
	}()

	done := make(chan struct{})
	go func() {
		take().release()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("启动 panic 后名额没有归还，后面的请求一直排队")
	}
}
