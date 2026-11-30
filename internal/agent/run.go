package agent

import (
	"context"
	"sync"
	"sync/atomic"
)

// Event is pushed to SSE subscribers.
type Event struct {
	Type string `json:"type"`
	Data any    `json:"data,omitempty"`
}

// Run is one execution of the agent loop for a chat. It outlives the HTTP
// request that started it; clients subscribe (and re-subscribe) via SSE.
type Run struct {
	ChatID int64
	ctx    context.Context
	cancel context.CancelFunc
	paused atomic.Bool
	// approveAll skips approvals for the rest of this run (user chose "Approve all").
	approveAll atomic.Bool

	mu        sync.Mutex
	events    []Event
	subs      map[chan Event]struct{}
	finished  bool
	approvals map[string]chan bool
}

func newRun(chatID int64) *Run {
	ctx, cancel := context.WithCancel(context.Background())
	return &Run{ChatID: chatID, ctx: ctx, cancel: cancel, subs: map[chan Event]struct{}{}, approvals: map[string]chan bool{}}
}

func (r *Run) emit(typ string, data any) {
	e := Event{Type: typ, Data: data}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.finished {
		return
	}
	r.events = append(r.events, e)
	for ch := range r.subs {
		select {
		case ch <- e:
		default: // slow subscriber: drop it, the client will reconnect and replay
			close(ch)
			delete(r.subs, ch)
		}
	}
}

func (r *Run) finish(state string) {
	r.emit("end", map[string]string{"state": state})
	r.mu.Lock()
	r.finished = true
	for ch := range r.subs {
		close(ch)
	}
	r.subs = map[chan Event]struct{}{}
	r.mu.Unlock()
	r.cancel()
}

// Subscribe returns the events so far and a channel for new ones. The
// channel is closed when the run ends. If the run already ended, ch is nil.
func (r *Run) Subscribe() (replay []Event, ch chan Event) {
	r.mu.Lock()
	defer r.mu.Unlock()
	replay = append([]Event(nil), r.events...)
	if r.finished {
		return replay, nil
	}
	ch = make(chan Event, 4096)
	r.subs[ch] = struct{}{}
	return replay, ch
}

// Unsubscribe detaches a subscriber.
func (r *Run) Unsubscribe(ch chan Event) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.subs[ch]; ok {
		delete(r.subs, ch)
		close(ch)
	}
}

// Finished reports whether the run ended.
func (r *Run) Finished() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.finished
}

func (r *Run) waitApproval(callID string) (bool, error) {
	ch := make(chan bool, 1)
	r.mu.Lock()
	r.approvals[callID] = ch
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		delete(r.approvals, callID)
		r.mu.Unlock()
	}()
	select {
	case ok := <-ch:
		return ok, nil
	case <-r.ctx.Done():
		return false, r.ctx.Err()
	}
}

func (r *Run) answer(callID string, ok bool) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	ch, found := r.approvals[callID]
	if found {
		select {
		case ch <- ok:
		default:
		}
	}
	return found
}
