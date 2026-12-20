package xiaohongshu

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	chatPeer = "aaaaaaaaaaaaaaaaaaaaaaaa"
	chatMe   = "bbbbbbbbbbbbbbbbbbbbbbbb"
)

// 响应结构按 2026-12 网页端「消息」页实测接口裁剪，内容为虚构。
func TestReplyRequiresLatestInbound(t *testing.T) {
	h := ChatHistory{Messages: []ChatMessage{{Type: "text", seq: 42}}}
	require.True(t, h.canReply(42))
	require.False(t, h.canReply(41))
	h.Messages = append(h.Messages, ChatMessage{FromMe: true, Type: "text", seq: 43})
	require.False(t, h.canReply(42))
	require.False(t, h.canReply(43))
}

func TestBuildChatList(t *testing.T) {
	list, err := buildChatList(
		[]byte(`{"success":true,"data":{"total":2,"chats":[
			{"chat_user_id":"`+chatPeer+`","info":{"nickname":"甲"},"last_msg_content":"你好","last_msg_time":1797510600000},
			{"chat_user_id":"`+chatMe+`","info":{"nickname":"乙"},"last_msg_content":"在吗"}]}}`),
		[]byte(`{"success":true,"data":{"user_chat_unread_counts":{"`+chatPeer+`":3}}}`))
	require.NoError(t, err)
	assert.Equal(t, &ChatList{Total: 2, Chats: []Chat{
		{UserID: chatPeer, Nickname: "甲", LastMessage: "你好", LastTime: "2026-12-17 20:30", Unread: 3, LastMillis: 1797510600000},
		{UserID: chatMe, Nickname: "乙", LastMessage: "在吗"},
	}}, list)
}

func TestBuildChatHistory(t *testing.T) {
	history, err := buildChatHistory(chatPeer, []byte(`{"success":true,"data":{"out_message_list":[
		{"store_id":3,"sender_id":"`+chatMe+`","receiver_id":"`+chatPeer+`","created_at":1797510600000,"content":"{\"content_type\":1,\"content\":\"收到\",\"front_chain\":\"收到\"}"},
		{"store_id":1,"sender_id":"`+chatPeer+`","receiver_id":"`+chatMe+`","content":"{\"content_type\":4,\"content\":\"{}\",\"front_chain\":\"系统提示\"}"},
		{"store_id":2,"sender_id":"`+chatPeer+`","receiver_id":"`+chatMe+`","revoked":true,"content":"{\"content_type\":14,\"content\":\"{}\",\"front_chain\":\"[卡片]\"}"}]}}`))
	require.NoError(t, err)
	assert.Equal(t, 3, history.LatestSeq)
	assert.Equal(t, []ChatMessage{
		{Type: "notice", Text: "系统提示", seq: 1},
		{Type: "other(14)", Text: "[卡片]", Revoked: true, seq: 2},
		{FromMe: true, Type: "text", Text: "收到", Time: "2026-12-17 20:30", seq: 3},
	}, history.Messages)
}

func TestBuildChatHistoryRejectsOtherChat(t *testing.T) {
	_, err := buildChatHistory(chatPeer, []byte(`{"success":true,"data":{"out_message_list":[
		{"store_id":1,"sender_id":"cccccccccccccccccccccccc","receiver_id":"`+chatMe+`","content":"{}"}]}}`))
	require.ErrorContains(t, err, "不属于")
}

func TestChatMessageSent(t *testing.T) {
	old := ChatMessage{FromMe: true, Text: "你好", seq: 5}
	before := &ChatHistory{Messages: []ChatMessage{old}}
	after := func(m ChatMessage) *ChatHistory { return &ChatHistory{Messages: []ChatMessage{old, m}} }

	assert.False(t, chatMessageSent(before, before, "你好"), "以前发过同样内容，不能当成这次发送成功")
	assert.False(t, chatMessageSent(before, after(ChatMessage{Text: "你好", seq: 6}), "你好"), "对方恰好回了同样内容，也不算")
	assert.True(t, chatMessageSent(before, after(ChatMessage{FromMe: true, Text: "你\u00a0好", seq: 6}), "你 好"))
	assert.True(t, chatMessageSent(&ChatHistory{}, before, "你好"), "新会话的第一条")
}

func TestChatRejectsBadInput(t *testing.T) {
	a := NewChatAction(nil) // 校验不通过就不该碰页面
	_, err := a.Send(t.Context(), chatPeer, " \n ")
	assert.ErrorContains(t, err, "不能为空")
	_, err = a.Send(t.Context(), chatPeer, "第一行\n第二行")
	assert.ErrorContains(t, err, "不能换行")
	_, err = a.Send(t.Context(), "../notification", "你好")
	assert.ErrorContains(t, err, "user_id 格式不对")
}
