//go:build integration

package main

import (
	"testing"
	"time"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/launcher"
	"github.com/go-rod/rod/lib/proto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/xpzouying/headless_browser"
)

// 用本机 Chrome 打开空白页，不访问网络。
func TestChromeTabsLocal(t *testing.T) {
	bin, ok := launcher.LookPath()
	if !ok {
		t.Skip("未找到本地浏览器")
	}
	c := chromeTabs{headless_browser.New(headless_browser.WithChromeBinPath(bin))}
	defer c.Close()

	var pages []*rod.Page
	for range maxPages {
		page, err := c.openTab()
		require.NoError(t, err)
		pages = append(pages, page)
	}
	for i, page := range pages {
		got := page.MustEval(`() => new Promise(resolve => {
			const timer = setTimeout(() => resolve('停止渲染'), 2000);
			requestAnimationFrame(() => { clearTimeout(timer); resolve(document.visibilityState); });
		})`).Str()
		assert.Equal(t, "visible", got, "第 %d 个标签页", i+1)
	}

	// 页面弹出的新标签页要跟着一起关，别的页面不受影响。
	_, err := proto.RuntimeEvaluate{Expression: `window.open('about:blank#popup')`, UserGesture: true}.Call(pages[0])
	require.NoError(t, err)
	tabs := func() (n int) {
		targets, err := proto.TargetGetTargets{}.Call(pages[1].Browser())
		require.NoError(t, err)
		for _, target := range targets.TargetInfos {
			if target.Type == proto.TargetTargetInfoTypePage {
				n++
			}
		}
		return n
	}
	before := tabs()
	require.NoError(t, c.closeTab(pages[0]))
	assert.Eventually(t, func() bool { return tabs() == before-2 }, 3*time.Second, 50*time.Millisecond)
	assert.Equal(t, 2, pages[1].MustEval(`() => 1 + 1`).Int())
}
