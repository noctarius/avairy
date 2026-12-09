package operator

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"

	"avairy/internal/journal"
)

// RandomToken mints a random bearer token for the operator API (used as the default when no
// -operator-token is supplied).
func RandomToken() string {
	b := make([]byte, 18)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// Server serves the operator API for remote TUI/web clients (item #18). It's mounted under the
// control listener so it inherits that channel's TLS; a bearer token (the operator token, handed
// over the same way as the enrollment token) authenticates every request.
type Server struct {
	svc   *Services
	token string
	web   bool // serve the browser console at /operator/ui (opt-in via -web)
}

// NewServer wraps services with a bearer token. An empty token leaves the API OPEN (dev only).
// web enables the browser console page (#17); the API itself (for avairy-tui) is always served.
func NewServer(svc *Services, token string, web bool) *Server {
	return &Server{svc: svc, token: token, web: web}
}

// Handler returns the operator routes. Mount it under "/operator/" on the control mux.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	// The web UI (#17) is a second client of this same API: a static page, served unauthenticated
	// (its data calls carry the token), that consumes the stream/state/actions below in a browser.
	// Opt-in: only mounted with -web, so a headless/remote-TUI deployment needn't expose a page.
	if s.web {
		mux.HandleFunc(PathUI, handleUI)
		mux.Handle(PathUI+"/vendor/", vendorHandler()) // markdown/sanitize/highlight libs (#23)
	}
	mux.HandleFunc(PathStream, s.auth(s.handleStream))
	mux.HandleFunc(PathState, s.auth(s.handleState))
	mux.HandleFunc(PathInject, s.auth(s.handleInject))
	mux.HandleFunc(PathReact, s.auth(s.handleReact))
	mux.HandleFunc(PathInterrupt, s.auth(s.handleInterrupt))
	mux.HandleFunc(PathApproval, s.auth(s.handleApproval))
	mux.HandleFunc(PathConflict, s.auth(s.handleConflict))
	mux.HandleFunc(PathReconfigure, s.auth(s.handleReconfigure))
	mux.HandleFunc(PathCompact, s.auth(s.handleCompact))
	mux.HandleFunc(PathClear, s.auth(s.handleClear))
	mux.HandleFunc(PathCommit, s.auth(s.handleCommit))
	mux.HandleFunc(PathToken, s.auth(s.handleToken))
	mux.HandleFunc(PathConsult, s.auth(s.handleConsult))
	mux.HandleFunc(PathClose, s.auth(s.handleClose))
	mux.HandleFunc(PathSearch, s.auth(s.handleSearch))
	s.registerProjectRoutes(mux)
	s.registerAccessRoutes(mux)
	return mux
}

func (s *Server) auth(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.token == "" {
			h(w, r) // open (dev)
			return
		}
		// mTLS (#30): a verified operator client cert authenticates without a token. Only an operator
		// cert (avairy-operator: SAN) qualifies — a node cert, though CA-signed, does not — and only
		// while it isn't revoked.
		if ok, presented := s.svc.Access.certAllowed(r); ok {
			h(w, r)
			return
		} else if presented {
			http.Error(w, "operator certificate revoked", http.StatusForbidden)
			return
		}
		// Bearer header (API clients) OR ?token= query param — the browser's EventSource can't set
		// headers, so the web UI passes the token in the URL.
		got := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if got == "" {
			got = r.URL.Query().Get("token")
		}
		if subtle.ConstantTimeCompare([]byte(got), []byte(s.token)) != 1 {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		h(w, r)
	}
}

// handleStream replays the journal backfill then streams new records as SSE. It subscribes BEFORE
// snapshotting so nothing appended in between is lost; the small backfill/live overlap is deduped by
// the client on the records' original Seq.
//
// A reconnecting client passes its last-seen seq (the SSE Last-Event-ID header, which the browser
// resends automatically, or ?since=), so we replay only records after it instead of the whole tail.
// The backfill is served from the in-memory ring; if the client is further behind than the ring
// retains, we send a "gap" event so it can fetch the older span from durable storage.
func (s *Server) handleStream(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")

	since := streamSince(r)
	sub, cancel := s.svc.Journal.Subscribe()
	defer cancel()

	backfill, complete := s.svc.Journal.RecordsSince(since)
	if !complete {
		// The client is behind the retained window; tell it the oldest seq we can still stream so it
		// backfills (since, gapUntil) from the paged-history endpoint before trusting the live tail.
		gapUntil := uint64(0)
		if len(backfill) > 0 {
			gapUntil = backfill[0].Seq
		}
		writeRaw(w, "event: gap\ndata: "+strconv.FormatUint(gapUntil, 10)+"\n\n")
	}
	for _, rec := range backfill {
		writeRecord(w, rec)
	}
	writeRaw(w, "event: "+readyEvent+"\ndata: {}\n\n")
	flusher.Flush()

	for {
		select {
		case <-r.Context().Done():
			return
		case rec, ok := <-sub:
			if !ok {
				return
			}
			writeRecord(w, rec)
			flusher.Flush()
		}
	}
}

// streamSince reads the client's last-seen seq from the SSE Last-Event-ID header (resent by the
// browser on reconnect) or a ?since= query param. 0 (a fresh connect) replays the whole ring tail.
func streamSince(r *http.Request) uint64 {
	raw := r.Header.Get("Last-Event-ID")
	if raw == "" {
		raw = r.URL.Query().Get("since")
	}
	seq, _ := strconv.ParseUint(raw, 10, 64)
	return seq
}

func writeRecord(w http.ResponseWriter, rec journal.Record) {
	b, err := json.Marshal(encodeRecord(rec))
	if err != nil {
		return
	}
	// The id: line makes the browser resend this seq as Last-Event-ID after a dropped connection.
	writeRaw(w, "id: "+strconv.FormatUint(rec.Seq, 10)+"\ndata: "+string(b)+"\n\n")
}

func writeRaw(w http.ResponseWriter, s string) { _, _ = w.Write([]byte(s)) }

func (s *Server) handleState(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, s.svc.state())
}

// handleSearch runs a full-text search over journal history via the SQLite projection, returning
// matches (most recent first) each tagged with the segment file it lives in — so the console can
// locate an old message even in a cold archive. 503 when the index is unavailable.
func (s *Server) handleSearch(w http.ResponseWriter, r *http.Request) {
	if s.svc.JournalIndex == nil {
		http.Error(w, "search index unavailable", http.StatusServiceUnavailable)
		return
	}
	q := r.URL.Query().Get("q")
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	hits, err := s.svc.JournalIndex.Search(q, limit)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, hits)
}

func (s *Server) handleInject(w http.ResponseWriter, r *http.Request) {
	var req injectRequest
	if !readJSON(w, r, &req) {
		return
	}
	s.svc.Inject(req.Target, req.Body)
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleReact(w http.ResponseWriter, r *http.Request) {
	var req reactRequest
	if !readJSON(w, r, &req) {
		return
	}
	s.svc.React(req.Seq, req.Kind)
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleInterrupt(w http.ResponseWriter, r *http.Request) {
	s.svc.Interrupt()
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleApproval(w http.ResponseWriter, r *http.Request) {
	var req approvalDecision
	if !readJSON(w, r, &req) {
		return
	}
	s.svc.ResolveApproval(req.ID, req.Decision)
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleConflict(w http.ResponseWriter, r *http.Request) {
	var req conflictDecision
	if !readJSON(w, r, &req) {
		return
	}
	s.svc.ResolveConflict(req.ID, req.Decision, req.Target)
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleCommit(w http.ResponseWriter, r *http.Request) {
	var req commitRequest
	if !readJSON(w, r, &req) {
		return
	}
	if s.svc.Commit == nil {
		writeJSON(w, commitResponse{Error: "core has no git repo"})
		return
	}
	hash, err := s.svc.Commit(req.Message)
	resp := commitResponse{Hash: hash}
	if err != nil {
		resp.Error = err.Error()
	}
	writeJSON(w, resp)
}

func (s *Server) handleReconfigure(w http.ResponseWriter, r *http.Request) {
	var req reconfigureRequest
	if !readJSON(w, r, &req) {
		return
	}
	s.svc.Reconfigure(req.Agent, req.Model, req.Effort)
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleCompact(w http.ResponseWriter, r *http.Request) {
	var req compactRequest
	if !readJSON(w, r, &req) {
		return
	}
	writeJSON(w, agentResponse{Error: errText(s.svc.Compact(req.Agent))})
}

func (s *Server) handleClear(w http.ResponseWriter, r *http.Request) {
	var req compactRequest // same shape: {agent}
	if !readJSON(w, r, &req) {
		return
	}
	writeJSON(w, agentResponse{Error: errText(s.svc.ClearSession(req.Agent))})
}

func (s *Server) handleConsult(w http.ResponseWriter, r *http.Request) {
	var req consultRequest
	if !readJSON(w, r, &req) {
		return
	}
	if s.svc.Consult == nil {
		writeJSON(w, consultResponse{Error: "consult unavailable"})
		return
	}
	id, err := s.svc.Consult(req.Target, req.Family)
	resp := consultResponse{ID: id}
	if err != nil {
		resp.Error = err.Error()
	}
	writeJSON(w, resp)
}

func (s *Server) handleClose(w http.ResponseWriter, r *http.Request) {
	var req closeRequest
	if !readJSON(w, r, &req) {
		return
	}
	if s.svc.CloseConsult != nil {
		s.svc.CloseConsult(req.ID)
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleToken(w http.ResponseWriter, r *http.Request) {
	if s.svc.NewToken == nil {
		http.Error(w, "no control API", http.StatusNotFound)
		return
	}
	writeJSON(w, tokenResponse{Token: s.svc.NewToken()})
}

func readJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	if err := json.NewDecoder(r.Body).Decode(v); err != nil {
		http.Error(w, "bad request: "+err.Error(), http.StatusBadRequest)
		return false
	}
	return true
}

// errText renders an error for a wire response ("" when there is none).
func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}
