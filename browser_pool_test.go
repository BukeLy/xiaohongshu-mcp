package main

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-rod/rod"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeTabs struct {
	openErr, closeErr error
	closed            atomic.Bool
}

func (f *fakeTabs) openTab() (*rod.Page, error) { return new(rod.Page), f.openErr }
func (f *fakeTabs) closeTab(*rod.Page) error    { return f.closeErr }
func (f *fakeTabs) Close()                      { f.closed.Store(true) }

// fakePool 依次启动 tabs 里的浏览器，返回已启动的数量。
func fakePool(tabs ...*fakeTabs) (*tabPool, *atomic.Int32) {
	var launched atomic.Int32
	return &tabPool{
		launch:    func() tabBrowser { return tabs[launched.Add(1)-1] },
		cookiesAt: func() time.Time { return time.Time{} },
	}, &launched
}

func mustOpen(t *testing.T, p *tabPool, slots int64) func() {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	_, done, err := p.open(ctx, slots)
	require.NoError(t, err)
	return done
}

// assertBlocked 确认此刻拿不到名额。
func assertBlocked(t *testing.T, p *tabPool, slots int64) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	_, _, err := p.open(ctx, slots)
	require.ErrorIs(t, err, context.DeadlineExceeded)
}

// assertAllSlotsFree 能独占说明名额全部归还了。
func assertAllSlotsFree(t *testing.T) {
	t.Helper()
	p, _ := fakePool(&fakeTabs{})
	mustOpen(t, p, maxPages)()
	take().release()
}

func assertClosed(t *testing.T, f *fakeTabs) {
	t.Helper()
	assert.Eventually(t, f.closed.Load, time.Second, 5*time.Millisecond)
}

func TestReadPagesShareOneBrowser(t *testing.T) {
	p, launched := fakePool(&fakeTabs{})
	var dones []func()
	for range maxPages {
		dones = append(dones, mustOpen(t, p, 1))
	}
	assertBlocked(t, p, 1)

	dones[0]()
	dones[0] = mustOpen(t, p, 1)
	for _, done := range dones {
		done()
		done() // 重复归还不能多还名额
	}
	assert.EqualValues(t, 1, launched.Load())
	assertAllSlotsFree(t)
}

func TestHeavyReadRunsAlone(t *testing.T) {
	p, _ := fakePool(&fakeTabs{})
	light := mustOpen(t, p, 1)
	assertBlocked(t, p, maxPages)
	light()

	heavy := mustOpen(t, p, maxPages)
	assertBlocked(t, p, 1)
	heavy()
	assertAllSlotsFree(t)
}

func TestWriteDoesNotBlockReads(t *testing.T) {
	p, _ := fakePool(&fakeTabs{})
	write := take()
	mustOpen(t, p, 1)()

	// 排队中的写操作也不能挡住读操作。
	ctx, cancel := context.WithCancel(t.Context())
	var wg sync.WaitGroup
	wg.Go(func() {
		_, err := queueBrowser(ctx, noBrowser)
		assert.ErrorIs(t, err, context.Canceled)
	})
	time.Sleep(50 * time.Millisecond)
	mustOpen(t, p, 1)()

	cancel()
	wg.Wait()
	write.release()
	assertAllSlotsFree(t)
}

func TestReloginReplacesBrowser(t *testing.T) {
	before, after := &fakeTabs{}, &fakeTabs{}
	p, launched := fakePool(before, after)
	done := mustOpen(t, p, 1)

	p.cookiesAt = func() time.Time { return time.Unix(1, 0) }
	mustOpen(t, p, 1)()
	assert.EqualValues(t, 2, launched.Load())
	assert.False(t, before.closed.Load(), "还有页面在用，不能关")

	done()
	assertClosed(t, before)
	assert.False(t, after.closed.Load())
}

func TestCrashedBrowserIsReplaced(t *testing.T) {
	crashed := &fakeTabs{openErr: errors.New("crashed")}
	p, launched := fakePool(crashed, &fakeTabs{})
	mustOpen(t, p, 1)()
	assert.EqualValues(t, 2, launched.Load())
	assertClosed(t, crashed)

	// 换了也开不了：报错并归还名额。
	p, _ = fakePool(crashed, crashed)
	_, _, err := p.open(t.Context(), 1)
	require.ErrorContains(t, err, "crashed")
	assertAllSlotsFree(t)
}

func TestStuckPageRetiresBrowser(t *testing.T) {
	stuck := &fakeTabs{closeErr: errors.New("timeout")}
	p, launched := fakePool(stuck, &fakeTabs{})
	mustOpen(t, p, 1)()
	assertClosed(t, stuck)
	mustOpen(t, p, 1)()
	assert.EqualValues(t, 2, launched.Load())
}

func TestIdleBrowserIsClosed(t *testing.T) {
	defer func(d time.Duration) { sharedBrowserIdle = d }(sharedBrowserIdle)
	sharedBrowserIdle = 50 * time.Millisecond

	tabs := &fakeTabs{}
	p, _ := fakePool(tabs, &fakeTabs{})
	mustOpen(t, p, 1)()
	busy := mustOpen(t, p, 1)
	time.Sleep(100 * time.Millisecond)
	assert.False(t, tabs.closed.Load(), "又有页面在用了，不能关")

	busy()
	assertClosed(t, tabs)
	mustOpen(t, p, 1)()
}

func TestLaunchPanicReturnsSlots(t *testing.T) {
	p := &tabPool{
		launch:    func() tabBrowser { panic("launch failed") },
		cookiesAt: func() time.Time { return time.Time{} },
	}
	assert.Panics(t, func() { _, _, _ = p.open(t.Context(), 1) })
	assertAllSlotsFree(t)
}
