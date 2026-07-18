package control

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"

	mcpgo "github.com/mark3labs/mcp-go/mcp"

	"avairy/internal/git"
)

// WorktreeRepo is the slice of *git.Repo the interceptor needs: create/list/remove scratch worktrees.
type WorktreeRepo interface {
	AddWorktree(ctx context.Context, ref string) (git.Worktree, error)
	ListWorktrees() []git.Worktree
	RemoveWorktree(ctx context.Context, id string) error
}

// InterceptWorktree wraps next (the reverse proxy to core) so that an MCP `tools/call` for
// scratch_worktree is handled LOCALLY against repo — a disposable worktree off this node's mirror —
// instead of being forwarded to core. Every other MCP message (initialize, tools/list, other tool
// calls, notifications, batches, non-POST) passes through untouched.
//
// This closes a cross-machine bug (DESIGN.md §9): the git tools are registered only on core, so a
// node agent's scratch_worktree ran on the hub and returned a hub-side filesystem path — meaningless
// and unbuildable on the node. build/reproduce is inherently node-local, so the worktree must be cut
// on the node from its read-only mirror, exactly as the working-discipline prompt already tells
// agents to do by hand. tools/list still comes from core (which keeps registering the tool), so the
// schema the agent sees is unchanged; only the call is redirected.
func InterceptWorktree(next http.Handler, repo WorktreeRepo) http.Handler {
	return &worktreeInterceptor{next: next, repo: repo}
}

type worktreeInterceptor struct {
	next http.Handler
	repo WorktreeRepo
}

// worktreeArgs mirrors the scratch_worktree tool's input schema (internal/mcp/git.go).
type worktreeArgs struct {
	Action string `json:"action"`
	Ref    string `json:"ref"`
	ID     string `json:"id"`
}

func (h *worktreeInterceptor) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost || r.Body == nil {
		h.next.ServeHTTP(w, r)
		return
	}
	body, err := io.ReadAll(r.Body)
	r.Body.Close()
	if err != nil {
		http.Error(w, "read body: "+err.Error(), http.StatusBadRequest)
		return
	}
	if id, args, ok := parseWorktreeCall(body); ok {
		h.writeResult(w, id, h.dispatch(r.Context(), args))
		return
	}
	// Not our tool — replay the untouched body downstream to core.
	r.Body = io.NopCloser(bytes.NewReader(body))
	r.ContentLength = int64(len(body))
	h.next.ServeHTTP(w, r)
}

// parseWorktreeCall reports whether body is a single JSON-RPC tools/call for scratch_worktree,
// returning the request id (echoed back verbatim so the client can correlate) and the decoded
// arguments. Anything else — a different method or tool, a batch (array), or malformed JSON —
// returns ok=false so the caller forwards it unchanged.
func parseWorktreeCall(body []byte) (id json.RawMessage, args worktreeArgs, ok bool) {
	var req struct {
		Method string          `json:"method"`
		ID     json.RawMessage `json:"id"`
		Params struct {
			Name      string       `json:"name"`
			Arguments worktreeArgs `json:"arguments"`
		} `json:"params"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, worktreeArgs{}, false
	}
	if req.Method != "tools/call" || req.Params.Name != "scratch_worktree" {
		return nil, worktreeArgs{}, false
	}
	return req.ID, req.Params.Arguments, true
}

// dispatch runs the local worktree action, mirroring core's handleWorktree so results are identical
// in shape — only the underlying filesystem (this node's, off its mirror) differs.
func (h *worktreeInterceptor) dispatch(ctx context.Context, a worktreeArgs) *mcpgo.CallToolResult {
	switch a.Action {
	case "create":
		wt, err := h.repo.AddWorktree(ctx, a.Ref)
		if err != nil {
			return mcpgo.NewToolResultError(err.Error())
		}
		b, err := json.Marshal(wt)
		if err != nil {
			return mcpgo.NewToolResultError(err.Error())
		}
		return mcpgo.NewToolResultText(string(b))
	case "list":
		b, err := json.Marshal(h.repo.ListWorktrees())
		if err != nil {
			return mcpgo.NewToolResultError(err.Error())
		}
		return mcpgo.NewToolResultText(string(b))
	case "remove":
		if a.ID == "" {
			return mcpgo.NewToolResultError("scratch_worktree: 'id' is required to remove")
		}
		if err := h.repo.RemoveWorktree(ctx, a.ID); err != nil {
			return mcpgo.NewToolResultError(err.Error())
		}
		return mcpgo.NewToolResultText("removed " + a.ID)
	default:
		return mcpgo.NewToolResultError("scratch_worktree: 'action' must be create|list|remove")
	}
}

// writeResult emits a JSON-RPC 2.0 response carrying the tool result. StreamableHTTP permits a plain
// application/json response to a POSTed request (as opposed to an SSE stream), which the mcp-go
// client accepts; we use it so the node need not synthesize an event stream for a one-shot call.
func (h *worktreeInterceptor) writeResult(w http.ResponseWriter, id json.RawMessage, result *mcpgo.CallToolResult) {
	resp := struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Result  any             `json:"result"`
	}{JSONRPC: "2.0", ID: id, Result: result}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}