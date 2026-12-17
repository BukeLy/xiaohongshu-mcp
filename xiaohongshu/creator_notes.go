package xiaohongshu

import (
	"context"
	"fmt"
	"time"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/proto"
	"github.com/xpzouying/xiaohongshu-mcp/errors"
)

// 创作者中心「笔记管理」页，以及页面滚动时自己请求的分页接口。
const (
	urlCreatorNotes = "https://creator.xiaohongshu.com/new/note-manager"
	apiCreatorNotes = "/api/galaxy/v2/creator/note/user/posted"

	defaultMyNotesLimit = 20
)

// creatorNoteStatus 与「笔记管理」的状态标签对应；定时笔记没有单独标签，只出现在「全部」里。
var creatorNoteStatus = map[int]string{1: "已发布", 2: "审核中", 3: "未通过", 4: "定时发布"}

// MyNote 「笔记管理」里的一篇笔记。
type MyNote struct {
	NoteID     string `json:"note_id"`
	XsecToken  string `json:"xsec_token"`
	Title      string `json:"title"`
	Type       string `json:"type"`
	Status     string `json:"status"`
	Visibility string `json:"visibility"`
	Time       string `json:"time"`
	ScheduleAt string `json:"schedule_at,omitempty"`
	Pinned     bool   `json:"pinned"`
	Views      int    `json:"观看"`
	Likes      int    `json:"点赞"`
	Comments   int    `json:"评论"`
	Collects   int    `json:"收藏"`
	Shares     int    `json:"分享"`
}

// MyNoteList Complete 为 true 时 Notes 就是全部笔记，可以据此断定某篇不存在。
type MyNoteList struct {
	Total    int      `json:"total"`
	Complete bool     `json:"complete"`
	Notes    []MyNote `json:"notes"`
}

// CreatorNotesAction 读取创作者中心「笔记管理」。
type CreatorNotesAction struct {
	page *rod.Page
}

func NewCreatorNotesAction(page *rod.Page) *CreatorNotesAction {
	return &CreatorNotesAction{page: page}
}

// List 读取自己的笔记，滚动翻页直到够 limit 篇或到底。
func (a *CreatorNotesAction) List(ctx context.Context, limit int) (*MyNoteList, error) {
	if limit <= 0 {
		limit = defaultMyNotesLimit
	}
	page := a.page.Context(ctx)
	pg := page.Timeout(creatorPageTimeout)
	defer pg.CancelTimeout()

	if err := (proto.NetworkEnable{}).Call(pg); err != nil {
		return nil, fmt.Errorf("开启网络监听失败: %w", err)
	}
	got, stop := watchCreatorStatsResponses(pg, []string{apiCreatorNotes})
	defer stop()

	if err := pg.Navigate(urlCreatorNotes); err != nil {
		return nil, fmt.Errorf("打开笔记管理失败: %w", err)
	}

	list := &MyNoteList{Notes: []MyNote{}}
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for round := 0; !list.Complete && len(list.Notes) < limit; {
		select {
		case r := <-got:
			if r.err != nil {
				return nil, fmt.Errorf("读取笔记列表失败: %w", r.err)
			}
			if err := list.add(r.body); err != nil {
				return nil, err
			}
		case <-ticker.C:
			if blocked := CheckPageBlocked(pg); blocked != nil {
				return nil, blocked
			}
			if len(list.Notes) == 0 {
				continue
			}
			if err := scrollMyNotes(pg, round); err != nil {
				return nil, err
			}
			round++
		case <-pg.GetContext().Done():
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if onCreatorLogin(page) {
				return nil, errors.ErrLoginRequired
			}
			return nil, fmt.Errorf("读取笔记列表超时，已读到 %d 篇", len(list.Notes))
		}
	}
	if len(list.Notes) > limit {
		list.Notes, list.Complete = list.Notes[:limit], false
	}
	return list, nil
}

// scrollMyNotes 在顶部标签和底部加载标记之间来回滚动，触发页面自己的翻页。
func scrollMyNotes(page *rod.Page, round int) error {
	selector := "#notes-request"
	if round%2 == 1 {
		selector = ".tab-bar"
	}
	found, elem, err := page.Has(selector)
	if err != nil || !found {
		return err
	}
	return elem.ScrollIntoView()
}

// add 并入一页接口响应，重复的笔记跳过。
func (l *MyNoteList) add(body []byte) error {
	var data struct {
		Page  *int `json:"page"` // 下一页页码，-1 表示到底
		Notes []struct {
			ID             string `json:"id"`
			XsecToken      string `json:"xsec_token"`
			Title          string `json:"display_title"`
			Type           string `json:"type"`
			Status         int    `json:"tab_status"`
			PermissionCode int    `json:"permission_code"`
			PermissionMsg  string `json:"permission_msg"`
			Time           string `json:"time"`
			ScheduleTime   int64  `json:"schedule_post_time"`
			Sticky         bool   `json:"sticky"`
			Views          int    `json:"view_count"`
			Likes          int    `json:"likes"`
			Comments       int    `json:"comments_count"`
			Collects       int    `json:"collected_count"`
			Shares         int    `json:"shared_count"`
		} `json:"notes"`
		Tags []struct {
			ID    string `json:"id"`
			Count int    `json:"notes_count"`
		} `json:"tags"`
	}
	if err := apiData(body, apiCreatorNotes, &data); err != nil {
		return err
	}
	if data.Page == nil {
		return fmt.Errorf("%s 缺少分页信息，页面结构可能已变化", apiCreatorNotes)
	}

	seen := make(map[string]bool, len(l.Notes))
	for _, n := range l.Notes {
		seen[n.NoteID] = true
	}
	for _, n := range data.Notes {
		if seen[n.ID] {
			continue
		}
		note := MyNote{
			NoteID: n.ID, XsecToken: n.XsecToken, Title: n.Title, Type: n.Type,
			Status:     creatorNoteStatus[n.Status],
			Visibility: noteVisibility(n.PermissionCode, n.PermissionMsg),
			Time:       n.Time, Pinned: n.Sticky,
			Views: n.Views, Likes: n.Likes, Comments: n.Comments, Collects: n.Collects, Shares: n.Shares,
		}
		if note.Status == "" {
			note.Status = fmt.Sprintf("未知(%d)", n.Status)
		}
		if n.ScheduleTime > 0 {
			note.ScheduleAt = time.UnixMilli(n.ScheduleTime).In(cst).Format("2006-01-02 15:04")
		}
		l.Notes = append(l.Notes, note)
	}
	// 总数只在第一页返回。
	for _, tag := range data.Tags {
		if tag.ID == "special.note_time_desc" {
			l.Total = tag.Count
		}
	}
	l.Complete = *data.Page == -1
	return nil
}

func noteVisibility(code int, msg string) string {
	switch {
	case msg != "":
		return msg
	case code == 0:
		return "公开可见"
	}
	return fmt.Sprintf("非公开(%d)", code)
}
