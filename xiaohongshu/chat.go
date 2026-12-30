package xiaohongshu

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/input"
	"github.com/go-rod/rod/lib/proto"
	"github.com/xpzouying/xiaohongshu-mcp/humanize"
)

// 网页端「消息」页，以及页面加载时自己请求的接口。
const (
	urlChat = "https://www.xiaohongshu.com/chat"

	apiChats       = "/api/im/web/v3/chats"
	apiChatUnread  = "/api/im/web/chat/get_unread"
	apiChatHistory = "/api/im/web/messages/history"

	chatEditorSelector = ".xhs-im-input-bar-editor"
	chatNameSelector   = ".xhs-im-chat-window__header-name"
	chatMineSelector   = ".chat-item__bubble--me"
)

// Chat 一个私聊会话。
type Chat struct {
	LastMillis  int64  `json:"last_message_ms,omitempty"`
	UserID      string `json:"user_id"`
	Nickname    string `json:"nickname"`
	LastMessage string `json:"last_message"`
	LastTime    string `json:"last_time"`
	Unread      int    `json:"unread"`
}

// ChatList 私聊会话列表，不含群聊。
type ChatList struct {
	Total int    `json:"total"`
	Chats []Chat `json:"chats"`
}

// ChatMessage 一条私信。非文字消息的 Text 是小红书给的摘要，如「[笔记]」。
type ChatMessage struct {
	FromMe  bool   `json:"from_me"`
	Type    string `json:"type"`
	Text    string `json:"text"`
	Time    string `json:"time"`
	Revoked bool   `json:"revoked,omitempty"`

	seq int // 会话内递增的序号
}

// ChatHistory 与某人的最近私信，按时间从旧到新；没聊过时 Messages 为空。
type ChatHistory struct {
	LatestSeq int           `json:"latest_seq,omitempty"`
	UserID    string        `json:"user_id"`
	Nickname  string        `json:"nickname"`
	Messages  []ChatMessage `json:"messages"`
}

// ChatAction 私信相关动作。
type ChatAction struct {
	page *rod.Page
}

func NewChatAction(page *rod.Page) *ChatAction {
	return &ChatAction{page: page}
}

// List 读取私聊会话列表，不打开会话，不影响未读标记。
func (a *ChatAction) List(ctx context.Context) (*ChatList, error) {
	bodies, err := captureAPIs(ctx, a.page, urlChat, apiChats, apiChatUnread)
	if err != nil {
		return nil, err
	}
	return buildChatList(bodies[apiChats], bodies[apiChatUnread])
}

// History 打开与 userID 的会话，读取最近一页私信。页面会把该会话标为已读。
// 没聊过的人也能打开，此时没有历史记录。
func (a *ChatAction) History(ctx context.Context, userID string) (*ChatHistory, error) {
	if !userIDPattern.MatchString(userID) {
		return nil, fmt.Errorf("user_id 格式不对: %q", userID)
	}
	page := a.page.Context(ctx)
	pg := page.Timeout(creatorPageTimeout)
	defer pg.CancelTimeout()

	if err := (proto.NetworkEnable{}).Call(pg); err != nil {
		return nil, fmt.Errorf("开启网络监听失败: %w", err)
	}
	got, stop := watchCreatorStatsResponses(pg, []string{apiChats, apiChatHistory})
	defer stop()

	// openUid 是主页「发消息」按钮用的参数；/chat/<id> 只能打开已有会话。
	if err := pg.Navigate(urlChat + "?openUid=" + userID); err != nil {
		return nil, fmt.Errorf("打开会话失败: %w", err)
	}

	// 已有会话一定会请求历史记录，新会话不会，要靠会话列表区分。
	known, total := map[string]bool{}, -1
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case r := <-got:
			if r.err != nil {
				return nil, fmt.Errorf("读取私信失败: %w", r.err)
			}
			if r.path == apiChatHistory {
				history, err := buildChatHistory(userID, r.body)
				if err != nil {
					return nil, err
				}
				history.Nickname = chatNickname(pg)
				return history, nil
			}
			chats, err := buildChatList(r.body, nil)
			if err != nil {
				return nil, err
			}
			total = chats.Total
			for _, c := range chats.Chats {
				known[c.UserID] = true
			}
		case <-ticker.C:
			if blocked := CheckPageBlocked(pg); blocked != nil {
				return nil, blocked
			}
			if total < 0 || len(known) < total || known[userID] {
				continue
			}
			if name := chatNickname(pg); name != "" {
				return &ChatHistory{UserID: userID, Nickname: name, Messages: []ChatMessage{}}, nil
			}
		case <-pg.GetContext().Done():
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			return nil, fmt.Errorf("会话没有打开，用户可能不存在或不能私信: %s", userID)
		}
	}
}

// chatNickname 读取当前会话窗口顶部的对方昵称，会话没打开时为空。
func chatNickname(page *rod.Page) string {
	found, elem, err := page.Has(chatNameSelector)
	if err != nil || !found {
		return ""
	}
	name, err := elem.Text()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(name)
}

// Send 给 userID 发一条文字私信，没聊过的人也可以。重新读取历史记录确认送达后才算成功，
// 返回发送后的会话。
func (a *ChatAction) Send(ctx context.Context, userID, content string) (*ChatHistory, error) {
	return a.SendReply(ctx, userID, content, 0, 0, "")
}

func (h *ChatHistory) canReply(seq int) bool {
	if len(h.Messages) == 0 {
		return false
	}
	last := h.Messages[len(h.Messages)-1]
	return seq > 0 && last.seq == seq && !last.FromMe && !last.Revoked && last.Type == "text"
}

func (a *ChatAction) SendReply(ctx context.Context, userID, content string, at int64, seq int, account string) (*ChatHistory, error) {
	content = strings.TrimSpace(content)
	if content == "" {
		return nil, fmt.Errorf("私信内容不能为空")
	}
	// 输入框按回车就发送，带换行会被拆成几条。
	if strings.ContainsAny(content, "\r\n") {
		return nil, fmt.Errorf("私信内容不能换行")
	}

	// 列表时间与历史消息时间来自不同接口，分别核对列表时间和会话序号。
	if at != 0 || seq != 0 {
		list, err := a.List(ctx)
		if err != nil || at <= 0 || seq <= 0 || !slices.ContainsFunc(list.Chats, func(c Chat) bool { return c.UserID == userID && c.LastMillis == at }) {
			return nil, fmt.Errorf("会话已变化，已停止回复")
		}
	}
	before, err := a.History(ctx, userID)
	if err != nil {
		return nil, err
	}
	if at != 0 {
		user, err := NewLogin(a.page).CurrentUser(ctx)
		if err != nil || account == "" || user.UserID != account || !before.canReply(seq) {
			return nil, fmt.Errorf("账号或最新来信不匹配，已停止回复")
		}
	}
	if err := submitChatMessage(ctx, a.page, content); err != nil {
		return nil, err
	}
	after, err := a.History(ctx, userID)
	if err != nil {
		return nil, fmt.Errorf("私信已提交，但读取历史记录失败，请先用 get_chat_messages 核对，不要直接重发: %w", err)
	}
	if chatMessageSent(before, after, content) {
		return after, nil
	}
	return nil, fmt.Errorf("私信未确认送达（对方可能限制了陌生人私信），请先用 get_chat_messages 核对，不要直接重发")
}

// submitChatMessage 在已打开的会话里输入并按回车发送，等自己的气泡出现。
func submitChatMessage(ctx context.Context, page *rod.Page, content string) error {
	pg := page.Context(ctx).Timeout(time.Minute)
	defer pg.CancelTimeout()

	if _, err := pg.Timeout(10 * time.Second).Element(chatEditorSelector); err != nil {
		return fmt.Errorf("没有私信输入框，可能不能给对方发私信: %w", err)
	}
	// 重新取一次：上面的元素带着 10 秒时限，不能继续用。
	editor, err := pg.Element(chatEditorSelector)
	if err != nil {
		return fmt.Errorf("查找私信输入框失败: %w", err)
	}

	humanize.Delay(ctx, humanize.BeforeClick)
	if err := humanize.Click(editor); err != nil {
		return fmt.Errorf("点击私信输入框失败: %w", err)
	}
	if err := humanize.Type(ctx, editor, content); err != nil {
		return fmt.Errorf("输入私信失败: %w", err)
	}
	typed, err := editor.Text()
	if err != nil {
		return fmt.Errorf("读取私信输入框失败: %w", err)
	}
	if !sameChatText(typed, content) {
		return fmt.Errorf("输入框内容与要发送的不一致，已中止: %q", typed)
	}

	mine, err := pg.Elements(chatMineSelector)
	if err != nil {
		return fmt.Errorf("读取会话内容失败: %w", err)
	}
	humanize.Delay(ctx, humanize.BeforeSubmit)
	if err := pg.Keyboard.Type(input.Enter); err != nil {
		return fmt.Errorf("发送私信失败: %w", err)
	}

	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); {
		now, err := pg.Elements(chatMineSelector)
		if err == nil && len(now) > len(mine) {
			humanize.Delay(ctx, humanize.AfterInteract)
			return nil
		}
		select {
		case <-pg.GetContext().Done():
			return pg.GetContext().Err()
		case <-time.After(300 * time.Millisecond):
		}
	}
	return fmt.Errorf("按下发送后没有出现新消息，请先用 get_chat_messages 核对，不要直接重发")
}

// sameChatText 比较时忽略空白差异：富文本框会把空格换成 nbsp。
func sameChatText(a, b string) bool {
	return strings.Join(strings.Fields(a), " ") == strings.Join(strings.Fields(b), " ")
}

// chatMessageSent 报告 after 里有没有 before 之后由自己发出的同内容消息。
func chatMessageSent(before, after *ChatHistory, content string) bool {
	last := 0
	for _, m := range before.Messages {
		last = max(last, m.seq)
	}
	return slices.ContainsFunc(after.Messages, func(m ChatMessage) bool {
		return m.FromMe && m.seq > last && sameChatText(m.Text, content)
	})
}

// buildChatList 解析会话列表；unreadBody 为 nil 时不填未读数。
func buildChatList(chatsBody, unreadBody []byte) (*ChatList, error) {
	var chats struct {
		Total int `json:"total"`
		Chats []struct {
			UserID      string `json:"chat_user_id"`
			LastMessage string `json:"last_msg_content"`
			LastTime    int64  `json:"last_msg_time"`
			Info        struct {
				Nickname string `json:"nickname"`
			} `json:"info"`
		} `json:"chats"`
	}
	if err := apiData(chatsBody, apiChats, &chats); err != nil {
		return nil, err
	}
	var unread struct {
		Users map[string]int `json:"user_chat_unread_counts"`
	}
	if unreadBody != nil {
		if err := apiData(unreadBody, apiChatUnread, &unread); err != nil {
			return nil, err
		}
	}

	list := &ChatList{Total: chats.Total, Chats: make([]Chat, 0, len(chats.Chats))}
	for _, c := range chats.Chats {
		list.Chats = append(list.Chats, Chat{
			UserID: c.UserID, Nickname: c.Info.Nickname,
			LastMessage: c.LastMessage, LastTime: chatTime(c.LastTime),
			Unread: unread.Users[c.UserID], LastMillis: c.LastTime,
		})
	}
	return list, nil
}

func buildChatHistory(userID string, body []byte) (*ChatHistory, error) {
	var data struct {
		Messages []struct {
			Content    string `json:"content"`
			CreatedAt  int64  `json:"created_at"`
			SenderID   string `json:"sender_id"`
			ReceiverID string `json:"receiver_id"`
			StoreID    int    `json:"store_id"`
			Revoked    bool   `json:"revoked"`
		} `json:"out_message_list"`
	}
	if err := apiData(body, apiChatHistory, &data); err != nil {
		return nil, err
	}

	history := &ChatHistory{UserID: userID, Messages: make([]ChatMessage, 0, len(data.Messages))}
	for _, m := range data.Messages {
		// 防止读到别人的会话。
		if m.SenderID != userID && m.ReceiverID != userID {
			return nil, fmt.Errorf("返回的私信不属于 %s，页面可能打开了别的会话", userID)
		}
		msg := ChatMessage{
			FromMe: m.SenderID != userID, Time: chatTime(m.CreatedAt), Revoked: m.Revoked, seq: m.StoreID,
		}
		msg.Type, msg.Text = parseChatContent(m.Content)
		history.Messages = append(history.Messages, msg)
		history.LatestSeq = max(history.LatestSeq, m.StoreID)
	}
	slices.SortFunc(history.Messages, func(a, b ChatMessage) int { return cmp.Compare(a.seq, b.seq) })
	return history, nil
}

// parseChatContent 解开消息体。content 本身是一段 JSON，非文字消息只取摘要。
func parseChatContent(raw string) (kind, text string) {
	var c struct {
		Type    int    `json:"content_type"`
		Content string `json:"content"`
		Summary string `json:"front_chain"`
	}
	if err := json.Unmarshal([]byte(raw), &c); err != nil {
		return "unknown", raw
	}
	switch c.Type {
	case 1:
		return "text", c.Content
	case 3:
		return "card", c.Summary
	case 4:
		return "notice", c.Summary
	}
	return fmt.Sprintf("other(%d)", c.Type), c.Summary
}

func chatTime(ms int64) string {
	if ms <= 0 {
		return ""
	}
	return time.UnixMilli(ms).In(cst).Format("2006-01-02 15:04")
}
