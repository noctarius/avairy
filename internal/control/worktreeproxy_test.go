package control

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"avairy/internal/git"
)

// fakeRepo is an in-memory WorktreeRepo for exercising the interceptor without shelling out to git.
type fakeRepo struct {
	added   []string // refs passed to AddWorktree
	removed []string // ids passed to RemoveWorktree
	list    []git.Worktree
	addErr  error
}

func (f *fakeRepo) AddWorktree(_ context.Context, ref string) (git.Worktree, error) {
	if f.addErr != nil {
		return git.Worktree{}, f.addErr
	}
	f.added = append(f.added, ref)
	return git.Worktree{ID: "wt1", Ref: ref, Path: "/root/ws/.avairy/scratch/wt1"}, nil
}
func (f *fakeRepo) ListWorktrees() []git.Worktree           { return f.list }
func (f *fakeRepo) RemoveWorktree(_ context.Context, id string) error {
	f.removed = append(f.removed, id)
	return nil
}

// rpcResp is the JSON-RPC envelope we assert on.
type rpcResp struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		IsError bool `json:"isError"`
	} `json:"result"`
}

// nextSpy records whether the downstream (core) handler was reached and with what body.
type nextSpy struct {
	called bool
	body   string
}

func (n *nextSpy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	n.called = true
	b := make([]byte, r.ContentLength)
	_, _ = r.Body.Read(b)
	n.body = string(b)
	w.WriteHeader(http.StatusOK)
}

func post(h http.Handler, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestInterceptWorktree_CreateHandledLocally(t *testing.T) {
	repo := &fakeRepo{}
	next := &nextSpy{}
	h := InterceptWorktree(next, repo)

	rec := post(h, `{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"scratch_worktree","arguments":{"action":"create","ref":"HEAD"}}}`)

	if next.called {
		t.Fatal("create must NOT be forwarded to core")
	}
	if len(repo.added) != 1 || repo.added[0] != "HEAD" {
		t.Fatalf("expected local AddWorktree(HEAD), got %v", repo.added)
	}
	var resp rpcResp
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("bad response json: %v (%s)", err, rec.Body)
	}
	if string(resp.ID) != "7" || resp.Result.IsError {
		t.Fatalf("unexpected envelope: %+v", resp)
	}
	// The tool result carries the node-local worktree path, not a hub path.
	if !strings.Contains(resp.Result.Content[0].Text, "/root/ws/.avairy/scratch/wt1") {
		t.Fatalf("result should carry the node-local path: %q", resp.Result.Content[0].Text)
	}
}

func TestInterceptWorktree_RemoveRequiresID(t *testing.T) {
	repo := &fakeRepo{}
	h := InterceptWorktree(&nextSpy{}, repo)

	rec := post(h, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"scratch_worktree","arguments":{"action":"remove"}}}`)
	var resp rpcResp
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	if !resp.Result.IsError || len(repo.removed) != 0 {
		t.Fatalf("remove without id should error and not call RemoveWorktree: %+v", resp)
	}
}

func TestInterceptWorktree_ForwardsOtherTools(t *testing.T) {
	next := &nextSpy{}
	h := InterceptWorktree(next, &fakeRepo{})

	// A different tool call and a tools/list must pass through untouched, body intact.
	body := `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"send_message","arguments":{"body":"hi"}}}`
	post(h, body)
	if !next.called {
		t.Fatal("a non-worktree tool call must be forwarded to core")
	}
	if next.body != body {
		t.Fatalf("forwarded body was mutated:\n got %q\nwant %q", next.body, body)
	}
}

func TestInterceptWorktree_ForwardsNonPOSTAndBadJSON(t *testing.T) {
	next := &nextSpy{}
	h := InterceptWorktree(next, &fakeRepo{})

	// GET (SSE stream open) is forwarded.
	req := httptest.NewRequest(http.MethodGet, "/mcp", nil)
	h.ServeHTTP(httptest.NewRecorder(), req)
	if !next.called {
		t.Fatal("GET must be forwarded")
	}

	// Malformed JSON is forwarded rather than swallowed.
	next.called = false
	post(h, `not json`)
	if !next.called {
		t.Fatal("malformed body must be forwarded to core")
	}
}