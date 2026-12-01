package web

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"exocomp.dev/exocomp/internal/store"
	"exocomp.dev/exocomp/internal/wire"
)

// streamPoll is how often the tail re-reads job_event. The events table is
// append-only and a job is a handful of lines a second at most, so a poll is
// simpler than a notify fan-out and costs nothing idle.
const streamPoll = 300 * time.Millisecond

// approvalsStreamPoll is how often the approvals tail re-reads the pending
// list. It is deliberately NOT streamPoll: an approval is a human-scale event,
// not a per-line log tail, and every pending-approvals stream hammers the same
// one-connection store pool as the queue and sequencer, so the 300ms job-tail
// cadence would buy nothing but contention.
const approvalsStreamPoll = 2 * time.Second

// approvalsStreamHeartbeat is how long either live tail (approvals, job) may
// go without any write before it emits an SSE comment heartbeat (: keepalive).
// An idle live list or running tail would otherwise send nothing for hours and
// be silently killed by any intermediary's idle timeout.
const approvalsStreamHeartbeat = 30 * time.Second

// maxApprovalStreams supplies the default concurrent approvals-stream limit per
// process when ServeOptions leaves it unset (enforced via Server fields). Each
// one polls ListApprovals every approvalsStreamPoll, so without a cap a fleet of
// stale tabs multiplies the load on the one-connection store pool forever.
const maxApprovalStreams = 8

// maxApprovalStreamsPerToken supplies the default per-token limit on
// concurrent approvals streams when ServeOptions leaves it unset, so one
// identity cannot hold every slot and a readonly session cannot starve an
// operator's stream. Four per identity leaves half the default total for a
// second identity's tabs.
const maxApprovalStreamsPerToken = 4

// maxJobStreams supplies the default concurrent job-event tail limit per
// process when ServeOptions leaves it unset. Each one polls ListJobEvents every
// streamPoll (300ms — six times the approvals cadence), so stale tabs multiply
// load on the one-connection store pool even faster.
const maxJobStreams = 8

// maxJobStreamsPerToken supplies the default per-token limit on concurrent job
// tails when ServeOptions leaves it unset, preventing one identity from crowding
// out another's live tail across a 12h lifetime.
const maxJobStreamsPerToken = 4

// Default SSE stream limits and upper bound exported for `exocomp serve` flags.
const (
	DefaultMaxApprovalStreams         = maxApprovalStreams
	DefaultMaxApprovalStreamsPerToken = maxApprovalStreamsPerToken
	DefaultMaxJobStreams              = maxJobStreams
	DefaultMaxJobStreamsPerToken      = maxJobStreamsPerToken
	MaxStreamCap                      = 1024
)

// streamMaxLifetime bounds one attached stream regardless of the job, so a
// credential that is never revoked still cannot hold a socket forever. A client
// that still wants the tail re-attaches from its last sequence, which the
// follow path already does on a drop.
const streamMaxLifetime = 12 * time.Hour

// sseTS formats a timestamp identically to the wire layer's own rfc3339
// (internal/wire/schema.go: t.UTC().Format(time.RFC3339)), so a client parsing
// both an SSE line and the REST job/event views it mirrors uses one timestamp
// parser instead of two. It duplicates the one-line format rather than
// exporting wire's helper — the wire package's job is projecting rows, not
// serving SSE frames.
func sseTS(t time.Time) string { return t.UTC().Format(time.RFC3339) }

// approvalsFP hashes the wire projection of a pending-approvals list — the
// exact bytes tailApprovals diffs and the /approvals page renders — so the page
// and the stream can agree on whether the connect-time state is already on
// screen. It must be computed from the wire payload, not the page's approvalRow
// (whose fields differ from ApprovalView), or the two could never match.
func approvalsFP(rows []store.Approval) string {
	payload, _ := json.Marshal(wire.NewApprovalList(rows))
	return approvalsFPHash(payload)
}

// approvalsFPHash fingerprints one stream payload, the same bytes tailApprovals
// diffs, so ?fp= and the first read compare on one basis.
func approvalsFPHash(payload []byte) string {
	sum := sha256.Sum256(payload)
	return hex.EncodeToString(sum[:])
}

// handleJobStream tails one job's events over SSE for the browser surface. It
// replays nothing the page already rendered: the client opens the stream after
// the server-rendered tail, and the stream is authoritative from there. A
// missing job or an unsupported ResponseWriter renders the browser's own
// not-found/500; everything past that is the shared tail in tailJobEvents.
func (s *Server) handleJobStream(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r)
	if !ok {
		http.NotFound(w, r)
		return
	}
	_, err := s.store.GetJob(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		s.fail(w, r, err)
		return
	}

	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	s.tailJobEvents(w, r, id, flusher, false)
}

// tailJobEvents is the append-only job_event tail shared by the browser SSE
// surface (handleJobStream) and the API's job-follow route (apiJobStream): the
// same monotonic Seq cursor and the same done-on-terminal ending, so the two
// surfaces cannot drift into different streaming behavior. It also enforces the
// shared job-stream cap, with the same per-token sub-cap as tailApprovals —
// job tails poll six times as often as approvals, so a fleet of stuck job pages
// is the worse offender against the one-connection store pool. Existence, auth,
// and error rendering are the caller's job — this assumes the job exists and
// the response is already cleared to stream. api tells the cap's refusal which
// face it answers, exactly like tailApprovals: the API route gets the wire
// error envelope plus a Retry-After, the browser route a plain 503.
func (s *Server) tailJobEvents(w http.ResponseWriter, r *http.Request, id int64, flusher http.Flusher, api bool) {
	// The identity resolved at attach; each revalidation re-reads its row, so a
	// revoke or an expiry ends the stream rather than being invisible to it.
	// The credential epoch is pinned at attach too: re-reading only the row's
	// Active flag would let a rotated token — whose row stays Active — keep
	// reading the tail across the rotation meant to cut it off.
	ident, hasIdent := identityOf(r.Context())
	var attachedEpoch int64
	if hasIdent {
		attachedEpoch = ident.token.CredentialEpoch()
	}

	// The cap is enforced here, in the shared funnel, so the browser route and
	// the API route cannot each outrun it. Per-token is charged first so a
	// readonly flood of attaches cannot push the global count over the ceiling
	// transiently; the global-refusal path undoes the per-token charge it just
	// made. The decrement is deferred so every exit path releases a slot.
	if hasIdent {
		s.jobStreamsMu.Lock()
		if s.jobStreamsByToken[ident.token.ID] >= s.maxJobStreamsPerToken {
			s.jobStreamsMu.Unlock()
			s.refuseJobStream(w, r, api)
			return
		}
		s.jobStreamsByToken[ident.token.ID]++
		s.jobStreamsMu.Unlock()
	}
	if n := s.jobStreams.Add(1); n > int64(s.maxJobStreams) {
		s.jobStreams.Add(-1)
		if hasIdent {
			s.jobStreamsMu.Lock()
			if n := s.jobStreamsByToken[ident.token.ID]; n <= 1 {
				delete(s.jobStreamsByToken, ident.token.ID)
			} else {
				s.jobStreamsByToken[ident.token.ID] = n - 1
			}
			s.jobStreamsMu.Unlock()
		}
		s.refuseJobStream(w, r, api)
		return
	}
	defer func() {
		s.jobStreams.Add(-1)
		if hasIdent {
			s.jobStreamsMu.Lock()
			if n := s.jobStreamsByToken[ident.token.ID]; n <= 1 {
				delete(s.jobStreamsByToken, ident.token.ID)
			} else {
				s.jobStreamsByToken[ident.token.ID] = n - 1
			}
			s.jobStreamsMu.Unlock()
		}
	}()

	// SSE headers are set only after the cap check, exactly like tailApprovals:
	// a refused tail must return a plain 503, never a response that still
	// carries text/event-stream (which an EventSource client would read as a
	// stream opening).
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")

	// The client passes the Seq of the last event its own render included
	// (?since=); the stream backfills everything after that, not just what is
	// newest at connect time — the gap between page-render and SSE-connect is
	// exactly what a fast-terminating job falls into otherwise. A missing or
	// unparseable since (the API follow route, older clients) falls back to
	// the latest event at connect, unchanged from before.
	var cursor int64
	if since := r.URL.Query().Get("since"); since != "" {
		cursor, _ = strconv.ParseInt(since, 10, 64)
	} else if events, err := s.store.ListJobEvents(r.Context(), id); err == nil && len(events) > 0 {
		cursor = events[len(events)-1].Seq
	}

	ticker := time.NewTicker(streamPoll)
	defer ticker.Stop()
	// The heartbeat keeps an idle running tail audible to intermediaries: a
	// long quiet job would otherwise write nothing until its next line, and any
	// idle timeout kills a stream a silent EventSource would never notice or
	// rebuild (the approvals tail's idle-keepalive, shared).
	keepalive := time.NewTicker(s.heartbeat)
	defer keepalive.Stop()

	deadline := s.now().Add(streamMaxLifetime)
	lastWrite := s.now()

	for {
		// Re-resolve before every read: auth used to be resolved once, at attach,
		// so a leaked token's holder kept reading a job's log across the revoke
		// meant to cut it off. This is a token-row read with no KDF, costing
		// one indexed SELECT per idle poll (two when emitting new output or done).
		now := s.now()
		if !now.Before(deadline) {
			return
		}
		// A browser session re-resolves per poll (expiry + credential-epoch pin);
		// a bearer token re-reads its row with no KDF and checks CredentialEpoch.
		if !s.streamAuthValid(r, ident, hasIdent, attachedEpoch) {
			return
		}
		if s.beforeStreamRead != nil {
			s.beforeStreamRead()
		}

		events, err := s.store.ListJobEvents(r.Context(), id)
		if err != nil {
			return
		}
		current, err := s.store.GetJob(r.Context(), id)
		if err != nil {
			return
		}
		hasNew := false
		for _, e := range events {
			if e.Seq > cursor {
				hasNew = true
				break
			}
		}
		// Re-verify after ListJobEvents/GetJob so a rotation or revoke landing
		// during the reads cannot let those events or done reach the wire.
		if (hasNew || current.State.Terminal()) && !s.streamAuthValid(r, ident, hasIdent, attachedEpoch) {
			return
		}
		// The same bandFor re-render the server-rendered tail applies, so a
		// system line that is one of the run's state bands arrives as the
		// styled .logband on the wire too — the tail and the reloaded page
		// agree on the terminal line, and the done handler can read the last
		// band to flash complete/cut.
		facts := parseJobOutcome(events)
		rerunParent := rerunOf(events)
		for _, e := range events {
			if e.Seq <= cursor {
				continue
			}
			cursor = e.Seq
			band, bandClass := "", ""
			if e.Level == store.LevelSystem {
				band, bandClass = bandFor(current, e.Msg, facts, rerunParent)
			}
			payload, _ := json.Marshal(map[string]any{
				"seq": e.Seq, "ts": sseTS(e.Ts), "level": e.Level, "msg": e.Msg,
				"band": band, "band_class": bandClass,
			})
			if _, err := fmt.Fprintf(w, "event: line\ndata: %s\n\n", payload); err != nil {
				return
			}
			lastWrite = now
		}

		if current.State.Terminal() {
			_, _ = fmt.Fprint(w, "event: done\ndata: {}\n\n")
			flusher.Flush()
			return
		}
		flusher.Flush()

		select {
		case <-r.Context().Done():
			return
		case <-s.streamStop:
			return
		case <-ticker.C:
		case <-keepalive.C:
			// Only when the whole window saw no write: a line a moment ago is
			// keepalive enough, and doubling up buys nothing.
			if s.now().Sub(lastWrite) >= s.heartbeat {
				if _, err := fmt.Fprint(w, ": keepalive\n\n"); err != nil {
					return
				}
				flusher.Flush()
			}
		}
	}
}

// tailApprovals streams the pending-approvals list as SSE, the approvals
// analogue of tailJobEvents: the same re-resolve-identity-per-poll revocation
// property, poll ticker, and streamMaxLifetime deadline. Unlike a job there is
// no terminal state to end the stream on — it lives until the client leaves or
// the lifetime cap fires. Existence has nothing to check (there is no single
// resource, only the pending set) and there is no ?since= cursor to seed from,
// so — unlike tailJobEvents — this owns setting the SSE headers itself; the
// caller (apiApprovalStream) only checks the ResponseWriter can flush.
//
// It is the shared funnel for BOTH approvals surfaces (handleApprovalStream and
// apiApprovalStream), so the concurrency cap and the ?fp= connect logic live
// here, not in a handler. api tells the cap's refusal which face it answers:
// the API route gets the wire error envelope plus a Retry-After, the browser
// route a 503 the approvalsLive script turns into the stale banner.
func (s *Server) tailApprovals(w http.ResponseWriter, r *http.Request, flusher http.Flusher, api bool) {
	// The identity is resolved before the cap so the per-identity sub-cap can
	// key on the token id: one identity must not be able to hold every slot a
	// second stream of another identity would need.
	ident, hasIdent := identityOf(r.Context())
	// The credential epoch is pinned at attach, like tailJobEvents: re-reading
	// only the row's Active flag would let a rotated bearer token keep its
	// stream up to the lifetime cap.
	var attachedEpoch int64
	if hasIdent {
		attachedEpoch = ident.token.CredentialEpoch()
	}

	// The cap is enforced here, in the shared funnel, so the browser route and
	// the API route cannot each outrun it. The per-token check runs first so a
	// readonly flood of attaches cannot push the global count over the ceiling
	// transiently; the global-refusal path undoes the per-token charge it just
	// made. The decrement is deferred so every exit path — cap refusal,
	// deadline, auth failure, store error, client leave, shutdown — releases a
	// slot.
	if hasIdent {
		s.approvalStreamsMu.Lock()
		if s.approvalStreamsByToken[ident.token.ID] >= s.maxApprovalStreamsPerToken {
			s.approvalStreamsMu.Unlock()
			s.refuseApprovalStream(w, r, api)
			return
		}
		s.approvalStreamsByToken[ident.token.ID]++
		s.approvalStreamsMu.Unlock()
	}
	if n := s.approvalStreams.Add(1); n > int64(s.maxApprovalStreams) {
		s.approvalStreams.Add(-1)
		if hasIdent {
			s.approvalStreamsMu.Lock()
			if n := s.approvalStreamsByToken[ident.token.ID]; n <= 1 {
				delete(s.approvalStreamsByToken, ident.token.ID)
			} else {
				s.approvalStreamsByToken[ident.token.ID] = n - 1
			}
			s.approvalStreamsMu.Unlock()
		}
		s.refuseApprovalStream(w, r, api)
		return
	}
	defer func() {
		s.approvalStreams.Add(-1)
		if hasIdent {
			s.approvalStreamsMu.Lock()
			if n := s.approvalStreamsByToken[ident.token.ID]; n <= 1 {
				delete(s.approvalStreamsByToken, ident.token.ID)
			} else {
				s.approvalStreamsByToken[ident.token.ID] = n - 1
			}
			s.approvalStreamsMu.Unlock()
		}
	}()

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")

	ticker := time.NewTicker(approvalsStreamPoll)
	defer ticker.Stop()
	// The heartbeat keeps an idle live list audible to intermediaries: nothing
	// else is written for hours on a quiet pending set, and any idle timeout
	// kills a stream a silent EventSource would never notice or rebuild.
	keepalive := time.NewTicker(s.heartbeat)
	defer keepalive.Stop()

	deadline := s.now().Add(streamMaxLifetime)

	// wantFP is the fingerprint of the pending list this page already rendered
	// (handleApprovals → vm.ApprovalFP). On connect a match means the snapshot
	// would just reload the page, so the stream stays silent until the first
	// real change; a differ — or an absent ?fp=, the API route — sends the
	// snapshot as before, so the render-to-connect window can never silently
	// drop a change.
	wantFP := r.URL.Query().Get("fp")
	// last is the previously sent payload; comparing the full projected bytes
	// (rather than just ids/states) means a field-only change — a decision
	// clock ticking a plan_serial, a reason edit — still counts as a change,
	// not just membership in the pending set. nil (not "[]") until the first
	// send, so an empty pending set still produces the one initial snapshot.
	var last []byte
	lastWrite := s.now()
	for {
		now := s.now()
		if !now.Before(deadline) {
			return
		}
		if !s.streamAuthValid(r, ident, hasIdent, attachedEpoch) {
			return
		}
		if s.beforeStreamRead != nil {
			s.beforeStreamRead()
		}

		rows, err := s.store.ListApprovals(r.Context(), true)
		if err != nil {
			return
		}
		// The same projection apiApprovals serves, so a phone that already
		// parses GET /api/v1/approvals reuses that parsing here: no secrets,
		// no plan text, just approval metadata.
		payload, err := json.Marshal(wire.NewApprovalList(rows))
		if err != nil {
			return
		}
		if last == nil {
			// First read. A ?fp= that matches this exact payload means the page
			// already rendered it, so sending the snapshot would reload a list
			// that is already current; record the baseline and wait for a
			// change. The bare flush still commits the 200 + SSE headers so
			// the client sees an established connection. Differing or absent fp
			// sends the snapshot as before.
			if wantFP != "" && approvalsFPHash(payload) == wantFP {
				last = payload
				flusher.Flush()
			} else {
				// Re-verify after ListApprovals so a rotation/revoke during the read never emits.
				if !s.streamAuthValid(r, ident, hasIdent, attachedEpoch) {
					return
				}
				last = payload
				if _, err := fmt.Fprintf(w, "event: approvals\ndata: %s\n\n", payload); err != nil {
					return
				}
				lastWrite = now
				flusher.Flush()
			}
		} else if !bytes.Equal(payload, last) {
			// Re-verify after ListApprovals so a rotation/revoke during the read never emits.
			if !s.streamAuthValid(r, ident, hasIdent, attachedEpoch) {
				return
			}
			last = payload
			if _, err := fmt.Fprintf(w, "event: approvals\ndata: %s\n\n", payload); err != nil {
				return
			}
			lastWrite = now
			flusher.Flush()
		}

		select {
		case <-r.Context().Done():
			return
		case <-s.streamStop:
			return
		case <-ticker.C:
		case <-keepalive.C:
			// Only when the whole window saw no write: a data event a moment
			// ago is keepalive enough, and doubling up buys nothing.
			if s.now().Sub(lastWrite) >= s.heartbeat {
				if _, err := fmt.Fprint(w, ": keepalive\n\n"); err != nil {
					return
				}
				flusher.Flush()
			}
		}
	}
}

// streamAuthValid checks that a live stream's session or bearer credential
// remains active and pinned to the credential epoch captured at attach.
func (s *Server) streamAuthValid(r *http.Request, ident identity, hasIdent bool, attachedEpoch int64) bool {
	if ident.via == "session" {
		_, err := s.resolve(r)
		return err == nil
	}
	if hasIdent {
		row, err := s.authenticateRow(r.Context(), ident.token.ID, "", s.now())
		return err == nil && row.CredentialEpoch() == attachedEpoch
	}
	return true
}

// refuseApprovalStream answers an over-cap approvals stream the way its face
// reads it: the API route gets the wire error envelope plus a Retry-After so
// an agent backs off instead of hammering, the browser route a plain 503 whose
// EventSource onerror the approvalsLive script turns into the visible stale
// banner (a refused stream must never be silently dead). The refusal carries
// CodeStreamsOverCap, not kdf_busy — a phone branching on the code must not
// treat a saturated stream as an auth-gate backoff.
func (s *Server) refuseApprovalStream(w http.ResponseWriter, _ *http.Request, api bool) {
	if api {
		w.Header().Set("Retry-After", "30")
		s.apiError(w, http.StatusServiceUnavailable,
			wire.NewError(wire.CodeStreamsOverCap, "too many approvals streams; retry shortly"))
		return
	}
	http.Error(w, "too many approvals streams", http.StatusServiceUnavailable)
}

// refuseJobStream answers an over-cap job tail the same way refuseApprovalStream
// answers an approvals one: the API face (jobs follow --remote) gets the wire
// envelope plus a Retry-After so the follow treats the refusal as the retryable
// busy it is (ExitBusy), the browser face a plain 503.
func (s *Server) refuseJobStream(w http.ResponseWriter, _ *http.Request, api bool) {
	if api {
		w.Header().Set("Retry-After", "30")
		s.apiError(w, http.StatusServiceUnavailable,
			wire.NewError(wire.CodeStreamsOverCap, "too many job tails; retry shortly"))
		return
	}
	http.Error(w, "too many job tails", http.StatusServiceUnavailable)
}
