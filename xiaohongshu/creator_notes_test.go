package xiaohongshu

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// 响应结构按 2026-12 「笔记管理」实测接口裁剪，内容为虚构。
func TestMyNoteListAdd(t *testing.T) {
	list := &MyNoteList{}
	require.NoError(t, list.add([]byte(`{"success":true,"data":{"page":1,
		"tags":[{"id":"special.note_time_desc","notes_count":4},{"id":"special.video","notes_count":1}],
		"notes":[
			{"id":"a","xsec_token":"t","display_title":"已发布的","type":"normal","tab_status":1,"permission_code":0,"time":"2026-12-10 17:16","sticky":true,"view_count":51,"likes":5,"comments_count":4,"collected_count":1,"shared_count":2},
			{"id":"b","display_title":"定时的","tab_status":4,"schedule_post_time":1797510600000}]}}`)))
	assert.Equal(t, 4, list.Total)
	assert.False(t, list.Complete)
	assert.Equal(t, MyNote{
		NoteID: "a", XsecToken: "t", Title: "已发布的", Type: "normal", Status: "已发布", Visibility: "公开可见",
		Time: "2026-12-10 17:16", Pinned: true, Views: 51, Likes: 5, Comments: 4, Collects: 1, Shares: 2,
	}, list.Notes[0])
	assert.Equal(t, "定时发布", list.Notes[1].Status)
	assert.Equal(t, "2026-12-17 20:30", list.Notes[1].ScheduleAt)

	// 第二页带一条重复的；tags 只在第一页有，不能把总数清掉。
	require.NoError(t, list.add([]byte(`{"success":true,"data":{"page":-1,"tags":[],"notes":[
		{"id":"b","tab_status":4},
		{"id":"c","tab_status":2,"permission_code":1,"permission_msg":"仅自己可见"},
		{"id":"d","tab_status":9,"permission_code":7}]}}`)))
	require.Len(t, list.Notes, 4)
	assert.Equal(t, 4, list.Total)
	assert.True(t, list.Complete)
	assert.Equal(t, "审核中", list.Notes[2].Status)
	assert.Equal(t, "仅自己可见", list.Notes[2].Visibility)
	assert.Equal(t, "未知(9)", list.Notes[3].Status)
	assert.Equal(t, "非公开(7)", list.Notes[3].Visibility)
}

func TestMyNoteListAddRejectsBadResponse(t *testing.T) {
	assert.ErrorContains(t, (&MyNoteList{}).add([]byte(`{"success":false,"msg":"登录已过期"}`)), "登录已过期")
	assert.ErrorContains(t, (&MyNoteList{}).add([]byte(`{"success":true,"data":{"notes":[]}}`)), "缺少分页信息")
}
