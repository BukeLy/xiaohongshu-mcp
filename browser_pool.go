package main

import (
	"context"
	"fmt"
	"os"
	"runtime/debug"
	"sync"
	"time"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/proto"
	"github.com/sirupsen/logrus"
	"github.com/xpzouying/headless_browser"
	"github.com/xpzouying/xiaohongshu-mcp/browser"
	"github.com/xpzouying/xiaohongshu-mcp/configs"
	"github.com/xpzouying/xiaohongshu-mcp/cookies"
	"golang.org/x/sync/semaphore"
)

// 读操作共用一个常驻 Chrome，各开一个标签页并行；
// 写操作（发布、评论、点赞、私信）和登录仍各开一个全新的 Chrome，逐个执行，免得上次残留的草稿混进来。

// maxPages 同时打开的页面上限。实测 Chrome 本体约 88 MB，每页 110–150 MB（2026-12-17，容器上限 1 GiB）。
const maxPages = 3

var (
	pageSlots = semaphore.NewWeighted(maxPages)
	writeSlot = semaphore.NewWeighted(1)
)

// maxBrowserHold 一次占用名额的上限，超过就当卡死。正常最慢的操作（加载全部评论、发视频）约 10 分钟。
var maxBrowserHold = 30 * time.Minute

// browserStuck 占用超时时调用：打出全部 goroutine 栈后退出，靠容器重启恢复。
// 只还名额不行：卡住的 Chrome 还占着内存，再起一个，1 GiB 的容器扛不住。
var browserStuck = func() {
	debug.SetTraceback("all")
	panic(fmt.Sprintf("浏览器占用超过 %s 未归还，退出重启", maxBrowserHold))
}

// holdSlots 排队拿 n 个页面名额，写操作还要先拿写名额。先到先得，返回的函数用来归还。
// 请求在排队时已取消就放弃：客户端早已超时重试，再执行会让发布、评论重复。
func holdSlots(ctx context.Context, n int64, write bool) (func(), error) {
	if write {
		if err := writeSlot.Acquire(ctx, 1); err != nil {
			return nil, fmt.Errorf("排队等浏览器时请求已取消: %w", err)
		}
	}
	if err := pageSlots.Acquire(ctx, n); err != nil {
		if write {
			writeSlot.Release(1)
		}
		return nil, fmt.Errorf("排队等浏览器时请求已取消: %w", err)
	}
	watchdog := time.AfterFunc(maxBrowserHold, browserStuck)
	return sync.OnceFunc(func() {
		watchdog.Stop()
		pageSlots.Release(n)
		if write {
			writeSlot.Release(1)
		}
	}), nil
}

// queuedBrowser 写操作和登录独用的 Chrome，关闭时归还名额。
// 调用方不要再 defer page.Close()：Close 会连页面一起关掉，而 rod 的 Page.Close
// 用不带超时的 ctx 等 TargetDestroyed，页面卡住时会永远等下去，名额就还不回来（2026-12-01 线上实测）。
type queuedBrowser struct {
	*headless_browser.Browser
	release func()
}

func (b *queuedBrowser) Close() {
	defer b.release()
	b.Browser.Close()
}

func newBrowser(ctx context.Context) (*queuedBrowser, error) {
	return queueBrowser(ctx, launchBrowser)
}

// queueBrowser 拿到名额再启动；启动 panic 时归还名额，否则后面的请求会永远等下去。
func queueBrowser(ctx context.Context, launch func() *headless_browser.Browser) (*queuedBrowser, error) {
	release, err := holdSlots(ctx, 1, true)
	if err != nil {
		return nil, err
	}
	launched := false
	defer func() {
		if !launched {
			release()
		}
	}()
	b := launch()
	launched = true

	return &queuedBrowser{Browser: b, release: release}, nil
}

func launchBrowser() *headless_browser.Browser {
	return browser.NewBrowser(configs.IsHeadless(),
		browser.WithFingerprintSeed(configs.FingerprintSeed()),
		browser.WithProxy(configs.Proxy()),
	)
}

const (
	sharedBrowserMaxAge = 30 * time.Minute // 到时更换，免得内存越用越多
	pageCloseTimeout    = 10 * time.Second
)

// sharedBrowserIdle 空闲这么久就关掉常驻 Chrome，把内存还给系统。
var sharedBrowserIdle = 5 * time.Minute

// tabBrowser 常驻 Chrome 用到的操作，测试里可替换。
type tabBrowser interface {
	openTab() (*rod.Page, error)
	closeTab(*rod.Page) error
	Close()
}

type sharedBrowser struct {
	tabBrowser
	refs      int // 正在使用的页面数
	startedAt time.Time
	cookiesAt time.Time
	idle      *time.Timer
}

// tabPool 管理读操作共用的 Chrome。
type tabPool struct {
	launch    func() tabBrowser
	cookiesAt func() time.Time // cookies 文件的修改时间，变了说明重新登录过

	mu  sync.Mutex
	cur *sharedBrowser
}

var readPool = &tabPool{
	launch:    func() tabBrowser { return chromeTabs{launchBrowser()} },
	cookiesAt: cookiesModTime,
}

// openReadPage 给读操作开一个页面，用完调用返回的函数。slots 是占用的名额数，吃内存的操作多占。
func openReadPage(ctx context.Context, slots int64) (*rod.Page, func(), error) {
	return readPool.open(ctx, slots)
}

func (p *tabPool) open(ctx context.Context, slots int64) (*rod.Page, func(), error) {
	release, err := holdSlots(ctx, slots, false)
	if err != nil {
		return nil, nil, err
	}
	opened := false
	defer func() {
		if !opened {
			release()
		}
	}()

	// 常驻的 Chrome 可能已经崩溃，换一个再试一次。
	for range 2 {
		b := p.acquire()
		page, openErr := b.openTab()
		if openErr != nil {
			err = openErr
			logrus.Warnf("常驻浏览器开页失败，更换: %v", openErr)
			p.put(b, true)
			continue
		}
		opened = true
		return page, sync.OnceFunc(func() {
			defer release()
			closeErr := b.closeTab(page)
			if closeErr != nil {
				logrus.Warnf("页面关不掉，更换浏览器: %v", closeErr)
			}
			p.put(b, closeErr != nil)
		}), nil
	}
	return nil, nil, fmt.Errorf("打开页面失败: %w", err)
}

// acquire 取常驻 Chrome，没有或该更换时新起一个；旧的等它手上的页面用完再关。
func (p *tabPool) acquire() *sharedBrowser {
	p.mu.Lock()
	defer p.mu.Unlock()

	cookiesAt := p.cookiesAt()
	if b := p.cur; b != nil && (time.Since(b.startedAt) > sharedBrowserMaxAge || !b.cookiesAt.Equal(cookiesAt)) {
		p.retire(b)
	}
	if p.cur == nil {
		p.cur = &sharedBrowser{tabBrowser: p.launch(), startedAt: time.Now(), cookiesAt: cookiesAt}
	}
	b := p.cur
	b.refs++
	if b.idle != nil {
		b.idle.Stop()
	}
	return b
}

// put 归还 Chrome；broken 表示它有问题，不再给后面的请求用。
func (p *tabPool) put(b *sharedBrowser, broken bool) {
	p.mu.Lock()
	defer p.mu.Unlock()

	if broken && p.cur == b {
		p.cur = nil
	}
	b.refs--
	if b.refs > 0 {
		return
	}
	if p.cur != b {
		go closeSharedBrowser(b)
		return
	}
	b.idle = time.AfterFunc(sharedBrowserIdle, func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		if b.refs == 0 && p.cur == b {
			p.retire(b)
		}
	})
}

// retire 不再使用 b，没有页面在用就关掉。调用时须持有锁。
func (p *tabPool) retire(b *sharedBrowser) {
	p.cur = nil
	if b.refs == 0 {
		go closeSharedBrowser(b)
	}
}

// closeSharedBrowser 关不掉的 Chrome 会一直占内存，同样按卡死处理。
func closeSharedBrowser(b tabBrowser) {
	watchdog := time.AfterFunc(maxBrowserHold, browserStuck)
	defer watchdog.Stop()
	defer func() {
		if r := recover(); r != nil {
			logrus.Warnf("关闭常驻浏览器出错: %v", r)
		}
	}()
	b.Close()
}

func cookiesModTime() time.Time {
	info, err := os.Stat(cookies.GetCookiesFilePath())
	if err != nil {
		return time.Time{}
	}
	return info.ModTime()
}

// chromeTabs 真实的常驻 Chrome。
type chromeTabs struct{ *headless_browser.Browser }

func (c chromeTabs) openTab() (page *rod.Page, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("%v", r)
		}
	}()
	page = c.NewPage()
	// 后台标签页默认不可见、停止渲染，懒加载和动画都不动；这条指令让它保持前台状态。
	if err := (proto.EmulationSetFocusEmulationEnabled{Enabled: true}).Call(page); err != nil {
		return nil, err
	}
	return page, nil
}

// closeTab 关掉页面和它弹出的新标签页。不用 page.Close()，原因见 queuedBrowser。
func (c chromeTabs) closeTab(page *rod.Page) error {
	ctx, cancel := context.WithTimeout(context.Background(), pageCloseTimeout)
	defer cancel()
	b := page.Browser().Context(ctx)

	targets, err := (proto.TargetGetTargets{}).Call(b)
	if err != nil {
		return err
	}
	for _, t := range targets.TargetInfos {
		if t.TargetID != page.TargetID && t.OpenerID != page.TargetID {
			continue
		}
		if _, err := (proto.TargetCloseTarget{TargetID: t.TargetID}).Call(b); err != nil {
			return err
		}
	}
	return nil
}
