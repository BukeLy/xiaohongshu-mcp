//go:build integration

package xiaohongshu

import (
	"context"
	"testing"
	"time"

	"github.com/go-rod/rod"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// 本地页面模拟私信输入栏：回车发送，发出后清空输入框并追加自己的气泡。
func TestSubmitChatMessageLocal(t *testing.T) {
	b := newSearchFixtureBrowser(t)
	const content = "你好，书已经寄出 hello 👋"
	for _, tc := range []struct {
		name, script, wantErr string
	}{
		{"正常发送", "", ""},
		{"没有输入框", "editor.remove()", "没有私信输入框"},
		{"输入框会截断内容", "editor.oninput = () => { if (editor.innerText.length > 4) editor.innerText = editor.innerText.slice(0, 4) }", "不一致"},
		{"回车后没有新消息", "editor.onkeydown = e => e.preventDefault()", "没有出现新消息"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			page := b.MustPage("about:blank")
			page.MustSetDocumentContent(`
				<div id="list"><div class="chat-item__bubble--me">上一条</div></div>
				<div class="xhs-im-input-bar-editor" contenteditable="true" style="margin:60px;width:300px;height:40px"></div>`)
			page.MustEval(`script => {
				const editor = document.querySelector('.xhs-im-input-bar-editor');
				editor.onkeydown = e => {
					if (e.key !== 'Enter') return;
					e.preventDefault();
					const bubble = document.createElement('div');
					bubble.className = 'chat-item__bubble--me';
					bubble.textContent = editor.innerText;
					document.getElementById('list').append(bubble);
					editor.innerText = '';
				};
				new Function('editor', script)(editor);
			}`, tc.script)

			err := submitChatMessage(t.Context(), page, content)
			bubbles := page.MustElements(".chat-item__bubble--me")
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				assert.Len(t, bubbles, 1)
				return
			}
			require.NoError(t, err)
			require.Len(t, bubbles, 2)
			assert.Equal(t, content, bubbles[1].MustText())
		})
	}
}

// 新会话不请求历史记录，要靠会话列表判断；已有会话即使历史记录来得慢也不能当成新会话。
func TestChatHistoryLocal(t *testing.T) {
	b := newSearchFixtureBrowser(t)
	const chatWindow = `<span class="xhs-im-chat-window__header-name">甲</span>`
	loadChats := `<script>fetch('https://edith.xiaohongshu.com` + apiChats + `')</script>`
	loadHistory := `<script>setTimeout(() => fetch('https://edith.xiaohongshu.com` + apiChatHistory + `'), 2500)</script>`
	for _, tc := range []struct {
		name, body, inList string
		want               []string
		wantErr            string
	}{
		{"没聊过的人", chatWindow + loadChats, chatMe, nil, ""},
		{"已有会话但历史记录来得慢", chatWindow + loadChats + loadHistory, chatPeer, []string{"你好"}, ""},
		{"会话没有打开", loadChats, chatMe, nil, "context deadline exceeded"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			page := b.MustPage()
			router := page.HijackRequests()
			router.MustAdd("*", func(h *rod.Hijack) {
				h.Response.SetHeader("Content-Type", "application/json", "Access-Control-Allow-Origin", "*")
				switch h.Request.URL().Path {
				case apiChats:
					h.Response.SetBody(`{"success":true,"data":{"total":1,"chats":[{"chat_user_id":"` + tc.inList + `"}]}}`)
				case apiChatHistory:
					h.Response.SetBody(`{"success":true,"data":{"out_message_list":[{"store_id":1,"sender_id":"` + chatPeer + `","content":"{\"content_type\":1,\"content\":\"你好\"}"}]}}`)
				default:
					h.Response.SetHeader("Content-Type", "text/html; charset=utf-8")
					h.Response.SetBody("<!doctype html><meta charset=utf-8><body>" + tc.body)
				}
			})
			go router.Run()
			defer func() { _ = router.Stop() }()

			ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
			defer cancel()
			history, err := NewChatAction(page).History(ctx, chatPeer)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, "甲", history.Nickname)
			var got []string
			for _, m := range history.Messages {
				got = append(got, m.Text)
			}
			assert.Equal(t, tc.want, got)
		})
	}
}
