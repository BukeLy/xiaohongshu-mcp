package xiaohongshu

import (
	"encoding/json"
	"strconv"
	"strings"
)

// UnmarshalJSON 区分缺失、null 与平台明确返回的 hasMore=false。
func (c *CommentList) UnmarshalJSON(data []byte) error {
	type alias CommentList
	var decoded alias
	var presence struct {
		HasMore *bool `json:"hasMore"`
	}
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	if err := json.Unmarshal(data, &presence); err != nil {
		return err
	}
	*c = CommentList(decoded)
	c.hasMoreReported = presence.HasMore != nil
	return nil
}

func (c *CommentList) annotateCompleteness(loadFailed bool, expectedNoteID string) {
	rootsValid := distinctComments(c.List) && commentsBelongToNote(c.List, expectedNoteID)
	replyValid := validReplyTrees(c.List, expectedNoteID)
	c.PaginationKnown = c.hasMoreReported
	c.Completeness = "unknown"
	switch {
	case loadFailed:
		c.Completeness, c.CompletenessReason = "partial", "load_error"
	case c.hasMoreReported && c.HasMore:
		c.Completeness, c.CompletenessReason = "partial", "has_more"
	case c.List == nil:
		c.CompletenessReason = "list_missing"
	case !c.hasMoreReported:
		c.CompletenessReason = "pagination_not_reported"
	case !distinctComments(c.List):
		c.CompletenessReason = "invalid_or_duplicate_id"
	case !rootsValid:
		c.CompletenessReason = "note_mismatch"
	default:
		c.Completeness, c.CompletenessReason = "complete", "terminal_page"
	}

	// 这里只汇总已返回的一级评论，不推断尚未加载的回复。
	if c.List == nil || !rootsValid {
		c.RepliesCompleteness = "unknown"
	} else {
		c.RepliesCompleteness = "complete"
	}
	for i := range c.List {
		item := &c.List[i]
		item.RepliesCompleteness = "unknown"
		if replyValid[i] {
			item.RepliesCompleteness = replyCompleteness(*item)
		}
		if item.RepliesCompleteness == "partial" {
			c.RepliesCompleteness = "partial"
		} else if item.RepliesCompleteness == "unknown" && c.RepliesCompleteness != "partial" {
			c.RepliesCompleteness = "unknown"
		}
	}
}

func distinctComments(items []Comment) bool {
	seen := make(map[string]struct{}, len(items))
	for _, item := range items {
		id := strings.TrimSpace(item.ID)
		if id == "" {
			return false
		}
		if _, exists := seen[id]; exists {
			return false
		}
		seen[id] = struct{}{}
	}
	return true
}

// A note ID may be absent, but an explicit conflicting ID invalidates the
// corresponding completeness claim. Keep the original rows unchanged.
func commentsBelongToNote(items []Comment, expectedNoteID string) bool {
	expectedNoteID = strings.TrimSpace(expectedNoteID)
	for _, item := range items {
		if id := strings.TrimSpace(item.NoteID); id != "" && expectedNoteID != "" && id != expectedNoteID {
			return false
		}
	}
	return true
}

// Comment IDs are identities, not just row counts. A single ID cannot be both
// a root and a reply, or occur in the reply sets of different roots. The
// platform's root reply count is compared only with flat reply lists; nested
// lists are marked unknown because direct-vs-descendant count semantics are
// not established.
func validReplyTrees(roots []Comment, expectedNoteID string) []bool {
	expectedNoteID = strings.TrimSpace(expectedNoteID)
	valid := make([]bool, len(roots))
	seen := make(map[string]int)
	register := func(item Comment, root int) {
		id := strings.TrimSpace(item.ID)
		if noteID := strings.TrimSpace(item.NoteID); id == "" || (noteID != "" && expectedNoteID != "" && noteID != expectedNoteID) {
			valid[root] = false
		}
		if id == "" {
			return
		}
		if prior, exists := seen[id]; exists {
			valid[prior], valid[root] = false, false
		} else {
			seen[id] = root
		}
	}
	for i := range roots {
		valid[i] = true
		register(roots[i], i)
	}
	var inspect func([]Comment, int)
	inspect = func(children []Comment, root int) {
		for _, child := range children {
			register(child, root)
			if len(child.SubComments) > 0 {
				valid[root] = false
				inspect(child.SubComments, root)
			}
		}
	}
	for i, root := range roots {
		inspect(root.SubComments, i)
	}
	return valid
}

func replyCompleteness(c Comment) string {
	count, err := strconv.Atoi(strings.TrimSpace(c.SubCommentCount))
	if err != nil || count < 0 || !distinctComments(c.SubComments) {
		return "unknown"
	}
	switch {
	case count > len(c.SubComments):
		return "partial"
	case count < len(c.SubComments):
		return "unknown"
	default:
		return "complete"
	}
}
