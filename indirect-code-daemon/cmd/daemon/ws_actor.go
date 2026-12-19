package main

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"
)

var errOutboxStalled = errors.New("outbound websocket queue stalled")

// wsActor is the single socket writer. Everyone sends outbound events; the
// actor writes them in order. A slow client never stalls a session.
//
// Delivery policy (V2-002): the queue is bounded and overflow drops the
// NEW event, but a drop is never silent — any dropped session event marks
// that session for a full resync snapshot. The snapshot IS the recovery
// (it carries the persistent record, the outstanding decision and the
// live overlay), so a client that believed it had a complete stream gets
// an explicit reset instead of a silent gap. Resync flushes run off the
// writer goroutine (single-flight) when outbox room appears.
//
// Socket write errors invalidate the connection through the link owner's
// hook: a half-dead socket is worse than a reconnect + resync.
type wsActor struct {
	outbound chan any
	control  chan any

	send         func(msg any) error // socket write; swapped in tests
	onWriteError func(error)         // connection invalidation hook (link owner)
	onSpace      func()              // outbox room appeared; drives resync flushes

	mu         sync.Mutex
	resync     map[string]bool // sessions whose event stream had a gap
	subscribed map[string]bool // child/worker sessions subscribed for live agent_event streaming
	dropped    atomic.Int64
}

type wsReplaceMsg struct {
	Send         func(msg any) error
	OnWriteError func(error)
}

type wsPingMsg struct {
	Reply chan any
}

type wsStats struct {
	QueueDepth int
	Dropped    int64
}

func newWSActor() *wsActor {
	return &wsActor{
		outbound:   make(chan any, outboxCap),
		control:    make(chan any, controlCap),
		send:       func(any) error { return nil },
		resync:     map[string]bool{},
		subscribed: map[string]bool{},
	}
}

func (w *wsActor) SubscribeSession(sid string) {
	if w == nil || sid == "" {
		return
	}
	w.mu.Lock()
	if w.subscribed == nil {
		w.subscribed = map[string]bool{}
	}
	w.subscribed[sid] = true
	w.mu.Unlock()
}

func (w *wsActor) UnsubscribeSession(sid string) {
	if w == nil || sid == "" {
		return
	}
	w.mu.Lock()
	delete(w.subscribed, sid)
	w.mu.Unlock()
}

func (w *wsActor) IsSubscribed(sid string) bool {
	if w == nil || sid == "" {
		return false
	}
	w.mu.Lock()
	ok := w.subscribed[sid]
	w.mu.Unlock()
	return ok
}

// sidOf extracts the session id from a wire event (all session-scoped
// events carry "sessionId"; host-level events carry none and need no
// resync of a session).
func sidOf(ev any) string {
	if m, ok := ev.(map[string]any); ok {
		if sid, ok := m["sessionId"].(string); ok {
			return sid
		}
	}
	return ""
}

// emit enqueues an outbound event. Never blocks the caller. On overflow
// the new event is dropped (and counted) and its session is marked for
// resync — see the delivery policy above.
func (w *wsActor) emit(ev any) bool {
	select {
	case w.outbound <- ev:
		return true
	default:
		w.dropped.Add(1)
		if sid := sidOf(ev); sid != "" {
			w.markResync(sid)
		}
		return false
	}
}

// emitPaced enqueues ev without ever silently dropping frames, pausing while
// the outbound queue exceeds maxDepth so bulk transfers (like chunked file
// reads) leave headroom for live session/control traffic. Returns ctx.Err() if
// ctx is cancelled or errOutboxStalled if the queue fails to drain within
// timeout.
func (w *wsActor) emitPaced(ctx context.Context, ev any, maxDepth int, timeout time.Duration) error {
	if w == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	capOut := cap(w.outbound)
	if capOut <= 0 {
		select {
		case w.outbound <- ev:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	highWater := maxDepth
	if highWater <= 0 || highWater >= capOut {
		if capOut > 1 {
			highWater = capOut - 1
		} else {
			highWater = 1
		}
	}
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	// Fast path: room is immediately available below highWater.
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if len(w.outbound) < highWater {
		select {
		case w.outbound <- ev:
			return nil
		default:
		}
	}

	timer := time.NewTimer(timeout)
	defer timer.Stop()
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if len(w.outbound) < highWater {
			select {
			case w.outbound <- ev:
				return nil
			default:
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
			return errOutboxStalled
		case <-tick.C:
		}
	}
}

func (w *wsActor) markResync(sid string) {
	w.mu.Lock()
	w.resync[sid] = true
	w.mu.Unlock()
}

func (w *wsActor) hasResyncs() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.resync) != 0
}

// takeResyncs claims the sessions currently marked for resync.
func (w *wsActor) takeResyncs() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.resync) == 0 {
		return nil
	}
	out := make([]string, 0, len(w.resync))
	for sid := range w.resync {
		out = append(out, sid)
		delete(w.resync, sid)
	}
	return out
}

func (w *wsActor) run(wg *sync.WaitGroup) {
	defer wg.Done()
	// A snapshot can time out after the last outbound event has drained.
	// Retry pending repairs without depending on another socket write.
	retry := time.NewTicker(250 * time.Millisecond)
	defer retry.Stop()
	for {
		select {
		case <-retry.C:
			if w.onSpace != nil && len(w.outbound) < cap(w.outbound) && w.hasResyncs() {
				w.onSpace()
			}
		case ev := <-w.outbound:
			if w.send != nil {
				if err := w.send(ev); err != nil {
					w.dropped.Add(1)
					if w.onWriteError != nil {
						w.onWriteError(err)
					}
				}
			}
			// Room appeared (V2-002): let the resync flusher run.
			if w.onSpace != nil {
				w.onSpace()
			}
		case msg := <-w.control:
			switch m := msg.(type) {
			case wsReplaceMsg:
				w.send = m.Send
				w.onWriteError = m.OnWriteError
			case wsPingMsg:
				m.Reply <- wsStats{QueueDepth: len(w.outbound), Dropped: w.dropped.Load()}
			case shutdownMsg:
				return
			}
		}
	}
}
