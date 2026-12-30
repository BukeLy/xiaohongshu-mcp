package xiaohongshu

import (
	"encoding/json"
	"testing"
)

func TestCommentCompleteness(t *testing.T) {
	tests := []struct {
		name, input           string
		failed, pagination    bool
		root, reason, replies string
	}{
		{"missing pagination", `{"list":[]}`, false, false, "unknown", "pagination_not_reported", "complete"},
		{"null pagination", `{"list":[],"hasMore":null}`, false, false, "unknown", "pagination_not_reported", "complete"},
		{"terminal empty", `{"list":[],"hasMore":false}`, false, true, "complete", "terminal_page", "complete"},
		{"missing list", `{"hasMore":false}`, false, true, "unknown", "list_missing", "unknown"},
		{"null list", `{"list":null,"hasMore":false}`, false, true, "unknown", "list_missing", "unknown"},
		{"has more", `{"list":[],"hasMore":true}`, false, true, "partial", "has_more", "complete"},
		{"partial load failed", `{"list":[],"hasMore":false}`, true, true, "partial", "load_error", "complete"},
		{"duplicate roots", `{"list":[{"id":"a","subCommentCount":"0"},{"id":"a","subCommentCount":"0"}],"hasMore":false}`, false, true, "unknown", "invalid_or_duplicate_id", "unknown"},
		{"missing root ID", `{"list":[{"subCommentCount":"0"}],"hasMore":false}`, false, true, "unknown", "invalid_or_duplicate_id", "unknown"},
		{"reply partial", `{"list":[{"id":"a","subCommentCount":"2","subComments":[{"id":"b"}]}],"hasMore":false}`, false, true, "complete", "terminal_page", "partial"},
		{"reply complete", `{"list":[{"id":"a","subCommentCount":"1","subComments":[{"id":"b"}]}],"hasMore":false}`, false, true, "complete", "terminal_page", "complete"},
		{"reply missing count", `{"list":[{"id":"a"}],"hasMore":false}`, false, true, "complete", "terminal_page", "unknown"},
		{"reply shortened count", `{"list":[{"id":"a","subCommentCount":"1万"}],"hasMore":false}`, false, true, "complete", "terminal_page", "unknown"},
		{"reply duplicate IDs", `{"list":[{"id":"a","subCommentCount":"2","subComments":[{"id":"b"},{"id":"b"}]}],"hasMore":false}`, false, true, "complete", "terminal_page", "unknown"},
		{"reply count stale", `{"list":[{"id":"a","subCommentCount":"0","subComments":[{"id":"b"}]}],"hasMore":false}`, false, true, "complete", "terminal_page", "unknown"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var c CommentList
			if err := json.Unmarshal([]byte(tt.input), &c); err != nil {
				t.Fatal(err)
			}
			c.annotateCompleteness(tt.failed, "note")
			if c.PaginationKnown != tt.pagination || c.Completeness != tt.root || c.CompletenessReason != tt.reason || c.RepliesCompleteness != tt.replies {
				t.Fatalf("unexpected completeness: %+v", c)
			}
			out, err := json.Marshal(c)
			if err != nil {
				t.Fatal(err)
			}
			var result map[string]json.RawMessage
			if err := json.Unmarshal(out, &result); err != nil {
				t.Fatal(err)
			}
			for _, key := range []string{"list", "cursor", "hasMore", "pagination_known", "completeness", "completeness_reason", "replies_completeness"} {
				if _, ok := result[key]; !ok {
					t.Fatalf("missing JSON field %s", key)
				}
			}
		})
	}
}

func TestCommentCompletenessReusedValue(t *testing.T) {
	var c CommentList
	if err := json.Unmarshal([]byte(`{"list":[],"hasMore":false}`), &c); err != nil {
		t.Fatal(err)
	}
	c.annotateCompleteness(false, "note")
	if c.Completeness != "complete" {
		t.Fatal(c.Completeness)
	}
	if err := json.Unmarshal([]byte(`{"list":[]}`), &c); err != nil {
		t.Fatal(err)
	}
	c.annotateCompleteness(false, "note")
	if c.PaginationKnown || c.Completeness != "unknown" {
		t.Fatal(c.Completeness)
	}
}

func TestCommentCompletenessIdentityIntegrity(t *testing.T) {
	tests := []struct {
		name, input, root, aggregate string
		perRoot                      []string
	}{
		{"root self reply", `{"list":[{"id":"a","subCommentCount":"1","subComments":[{"id":"a"}]}],"hasMore":false}`, "complete", "unknown", []string{"unknown"}},
		{"reply equals other root", `{"list":[{"id":"a","subCommentCount":"1","subComments":[{"id":"b"}]},{"id":"b","subCommentCount":"0"}],"hasMore":false}`, "complete", "unknown", []string{"unknown", "unknown"}},
		{"duplicate reply across roots", `{"list":[{"id":"a","subCommentCount":"1","subComments":[{"id":"same"}]},{"id":"b","subCommentCount":"1","subComments":[{"id":"same"}]}],"hasMore":false}`, "complete", "unknown", []string{"unknown", "unknown"}},
		{"root foreign note", `{"list":[{"id":"a","noteId":"other","subCommentCount":"0"}],"hasMore":false}`, "unknown", "unknown", []string{"unknown"}},
		{"reply foreign note", `{"list":[{"id":"a","noteId":"note","subCommentCount":"1","subComments":[{"id":"b","noteId":"other"}]}],"hasMore":false}`, "complete", "unknown", []string{"unknown"}},
		{"nested count ambiguity", `{"list":[{"id":"a","subCommentCount":"1","subComments":[{"id":"b","subComments":[{"id":"c"}]}]}],"hasMore":false}`, "complete", "unknown", []string{"unknown"}},
		{"nested duplicate other root", `{"list":[{"id":"a","subCommentCount":"1","subComments":[{"id":"b","subComments":[{"id":"c"}]}]},{"id":"x","subCommentCount":"1","subComments":[{"id":"c"}]}],"hasMore":false}`, "complete", "unknown", []string{"unknown", "unknown"}},
		{"unique flat reply trees", `{"list":[{"id":"a","noteId":"note","subCommentCount":"1","subComments":[{"id":"b","noteId":"note"}]},{"id":"c","subCommentCount":"1","subComments":[{"id":"d"}]}],"hasMore":false}`, "complete", "complete", []string{"complete", "complete"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var c CommentList
			if err := json.Unmarshal([]byte(tt.input), &c); err != nil {
				t.Fatal(err)
			}
			c.annotateCompleteness(false, "note")
			if c.Completeness != tt.root || c.RepliesCompleteness != tt.aggregate {
				t.Fatalf("unexpected completeness: %+v", c)
			}
			if len(c.List) != len(tt.perRoot) {
				t.Fatal("rows changed")
			}
			for i, want := range tt.perRoot {
				if got := c.List[i].RepliesCompleteness; got != want {
					t.Fatalf("root %d: got %q, want %q", i, got, want)
				}
			}
		})
	}
}
