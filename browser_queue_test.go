package main

import (
	"testing"
	"time"

	"github.com/xpzouying/headless_browser"
)

func noBrowser() *headless_browser.Browser { return nil }

func TestQueueBrowserWaitsForRelease(t *testing.T) {
	first := queueBrowser(noBrowser)

	got := make(chan *queuedBrowser)
	go func() { got <- queueBrowser(noBrowser) }()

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

func TestQueueBrowserWatchdog(t *testing.T) {
	defer func(h time.Duration, f func()) { maxBrowserHold, browserStuck = h, f }(maxBrowserHold, browserStuck)
	stuck := make(chan struct{}, 1)
	maxBrowserHold = 50 * time.Millisecond
	browserStuck = func() { stuck <- struct{}{} }

	queueBrowser(noBrowser).release()
	select {
	case <-stuck:
		t.Fatal("按时归还了，却被当成卡死")
	case <-time.After(150 * time.Millisecond):
	}

	held := queueBrowser(noBrowser)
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
		queueBrowser(func() *headless_browser.Browser { panic("launch failed") })
	}()

	done := make(chan struct{})
	go func() {
		queueBrowser(noBrowser).release()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("启动 panic 后名额没有归还，后面的请求一直排队")
	}
}
