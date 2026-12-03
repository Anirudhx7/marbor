package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"sync/atomic"
	"time"

	"github.com/Anirudhx7/marbor/internal/router"
)

// Stalled-generation watchdog. For a streaming request to a node whose model
// is already warm, a timer notes when no response byte has arrived by a
// deadline and tells the router, which keeps the evidence for the node list.
// It only observes: the timer never touches the response, never cancels the
// request and never reroutes it, so the stream stays a stream.

// stallWatch states. A watch starts running and moves once, by compare-and-swap,
// to done (finish: the attempt ended, so nothing may be reported for it) or to
// stalled (the deadline callback or the header-timeout path claimed it).
// Whichever swap happens first wins and the other sees it lost, so a timer that
// fires just after the request finished cannot report a stall for it, and one
// request is never counted twice.
const (
	stallWatchRunning int32 = iota
	stallWatchDone
	stallWatchStalled
)

type stallWatch struct {
	state atomic.Int32
	timer *time.Timer
	// byteSeen reports whether the response has produced any byte.
	byteSeen func() bool
}

// isStreamingRequest reports whether the client asked for a streamed answer.
// An explicit "stream" boolean in the body always wins. Without one, the
// Ollama-native chat and generate endpoints stream (the same default
// clientWantsStream applies on the cloud path) and every other endpoint does
// not. It reads the body marbor already buffered, so nothing new is read.
func isStreamingRequest(path string, body []byte) bool {
	if path == "/api/chat" || path == "/api/generate" {
		return clientWantsStream(body)
	}
	var b struct {
		Stream *bool `json:"stream"`
	}
	if json.Unmarshal(body, &b) != nil || b.Stream == nil {
		return false
	}
	return *b.Stream
}

// isHeaderTimeout reports whether err is the upstream response-header timeout
// (a network timeout from the transport), as opposed to a refused connection
// or a cancelled request. By itself it cannot tell a header timeout from a
// dial or TLS timeout: callers must also know a connection was established.
func isHeaderTimeout(err error) bool {
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout() && !errors.Is(err, context.Canceled)
}

// startStallWatch arms the first-byte timer for one request attempt and always
// returns a live watch. Deciding whether an attempt may be judged at all (a
// streaming request to a model already warm on the node, since a cold load
// legitimately emits nothing for a long time) is the caller's job: it makes
// that check before calling and simply does not start a watch otherwise. The
// timer callback never takes a router lock.
func (h *Handler) startStallWatch(ctx context.Context, rec *statusRecorder, node *router.NodeState, requestID string, deadline time.Duration) *stallWatch {
	w := &stallWatch{byteSeen: rec.sawAnyByte}
	w.arm(h, ctx, node, requestID, deadline)
	return w
}

// arm starts the timer; its callback is fire.
func (w *stallWatch) arm(h *Handler, ctx context.Context, node *router.NodeState, requestID string, deadline time.Duration) {
	w.timer = time.AfterFunc(deadline, func() { w.fire(h, ctx, node, requestID) })
}

// fire is the deadline callback. A request that was cancelled or already
// produced a byte is never stalled. Otherwise the compare-and-swap decides: if
// finish or markStalled got there first it fails and nothing is recorded, so a
// finish that lands between the checks above and the swap still wins.
func (w *stallWatch) fire(h *Handler, ctx context.Context, node *router.NodeState, requestID string) {
	if ctx.Err() != nil || w.byteSeen() || !w.state.CompareAndSwap(stallWatchRunning, stallWatchStalled) {
		return
	}
	h.router.RecordStall(node.Name, router.StallPhaseFirstByte, requestID)
}

// markStalled ends the watch as stalled and reports whether this call did it.
// The header-timeout path uses it so a request is counted once even when the
// timer fired first. Safe on a nil watch.
func (w *stallWatch) markStalled() bool {
	if w == nil {
		return false
	}
	w.timer.Stop()
	return w.state.CompareAndSwap(stallWatchRunning, stallWatchStalled)
}

// finish stops the timer and ends the watch as done. It reports true only when
// the watch never crossed its deadline, so the caller may clear the node's
// record after a clean stream. Safe on a nil watch.
func (w *stallWatch) finish() bool {
	if w == nil {
		return false
	}
	w.timer.Stop()
	return w.state.CompareAndSwap(stallWatchRunning, stallWatchDone)
}

// stallDeadline picks the first-byte deadline for an attempt on node.
func (h *Handler) stallDeadline(node *router.NodeState) time.Duration {
	others := int(atomic.LoadInt32(&node.ActiveConns)) - 1 // this request already holds a slot
	if others < 0 {
		others = 0
	}
	if h.stallDeadlineFor != nil {
		return h.stallDeadlineFor(node, others)
	}
	return h.router.FirstByteStallDeadline(node, others)
}
