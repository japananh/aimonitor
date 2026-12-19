package mcpserver

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// clickup_list_comments must surface reply_count, and clickup_list_comment_replies
// must fetch a comment's thread from /comment/{id}/reply.
func TestClickupCommentReplies(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/task/T1/comment":
			_ = json.NewEncoder(w).Encode(map[string]any{"comments": []map[string]any{
				{"id": "c1", "comment_text": "top-level", "user": map[string]any{"username": "vi"}, "date": "1", "reply_count": 2},
			}})
		case "/comment/c1/reply":
			_ = json.NewEncoder(w).Encode(map[string]any{"comments": []map[string]any{
				{"id": "r1", "comment_text": "reply one", "user": map[string]any{"username": "bob"}, "date": "2"},
				{"id": "r2", "comment_text": "reply two", "user": map[string]any{"username": "amy"}, "date": "3"},
			}})
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
		}
	}))
	defer srv.Close()
	pointAPIsAt(t, srv)
	creds, _ := testCreds(t)
	_ = creds.Store(ServiceClickUp, "pk_x")
	c := NewClient(creds)

	res, _, err := c.clickupListComments(context.Background(), nil, cuTaskIn{TaskID: "T1"})
	if err != nil {
		t.Fatal(err)
	}
	if body := resultJSON(t, res); !strings.Contains(body, `"reply_count": 2`) {
		t.Errorf("list_comments did not surface reply_count: %s", body)
	}

	res2, _, err := c.clickupListCommentReplies(context.Background(), nil, cuCommentRepliesIn{CommentID: "c1"})
	if err != nil {
		t.Fatal(err)
	}
	body2 := resultJSON(t, res2)
	if !strings.Contains(body2, `"reply one"`) || !strings.Contains(body2, `"id": "r2"`) || !strings.Contains(body2, `"by": "bob"`) {
		t.Errorf("replies missing/misshaped: %s", body2)
	}
}

// clickup_reply_comment must POST into the parent's thread at
// /comment/{id}/reply (not /task/{id}/comment), carry the same body shape as
// clickup_add_comment, and return the new reply's id.
func TestClickupReplyComment(t *testing.T) {
	var gotMethod, gotPath string
	var gotBody map[string]any
	c := cuClient(t, func(w http.ResponseWriter, r *http.Request) {
		gotMethod, gotPath = r.Method, r.URL.Path
		gotBody = nil
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		_ = json.NewEncoder(w).Encode(map[string]any{"id": 90001})
	})

	// Plain text goes out as comment_text.
	res, _, err := c.clickupReplyComment(context.Background(), nil, cuReplyCommentIn{CommentID: "c1", Comment: "on it"})
	if err != nil {
		t.Fatal(err)
	}
	if gotMethod != http.MethodPost || gotPath != "/comment/c1/reply" {
		t.Errorf("hit %s %s, want POST /comment/c1/reply", gotMethod, gotPath)
	}
	if gotBody["comment_text"] != "on it" {
		t.Errorf("body = %v, want comment_text", gotBody)
	}
	body := resultJSON(t, res)
	if !strings.Contains(body, `"comment_id": 90001`) || !strings.Contains(body, `"parent_comment_id": "c1"`) {
		t.Errorf("result misshaped: %s", body)
	}

	// Mentions become rich segments with live user tags.
	if _, _, err := c.clickupReplyComment(context.Background(), nil, cuReplyCommentIn{CommentID: "c1", Comment: "ping", Mentions: []int{42}}); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(gotBody["comment"])
	if !strings.Contains(string(raw), `"type":"tag"`) || !strings.Contains(string(raw), `"id":42`) {
		t.Errorf("mention not sent as a tag segment: %s", raw)
	}
}

// Missing comment_id or an empty reply must fail before any HTTP call.
func TestClickupReplyCommentValidation(t *testing.T) {
	c := cuClient(t, func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
	})
	if _, _, err := c.clickupReplyComment(context.Background(), nil, cuReplyCommentIn{Comment: "x"}); err == nil {
		t.Error("want an error for missing comment_id")
	}
	if _, _, err := c.clickupReplyComment(context.Background(), nil, cuReplyCommentIn{CommentID: "c1"}); err == nil {
		t.Error("want an error for an empty reply")
	}
}
