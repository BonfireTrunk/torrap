// SPDX-License-Identifier: AGPL-3.0-or-later

package torrap

import "sync"

// store is a fixed-size ring buffer of captured requests with ID lookup.
type store struct {
	mu    sync.RWMutex
	size  int // <=0 means disabled
	seq   uint64
	buf   []*Request
	next  int // index of the slot to write next
	count int
	byID  map[string]*Request
}

func newStore(size int) *store {
	s := &store{size: size, byID: map[string]*Request{}}
	if size > 0 {
		s.buf = make([]*Request, size)
	}
	return s
}

// add stores r (when history is enabled) and publishes it to h under a single
// lock so ring state and SSE sequence order never diverge. The store keeps the
// pointer: r must not be modified later.
func (s *store) add(r *Request, h *hub) uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.seq++
	if s.size > 0 {
		if old := s.buf[s.next]; old != nil {
			delete(s.byID, old.ID)
		}
		s.buf[s.next] = r
		s.byID[r.ID] = r
		s.next = (s.next + 1) % s.size
		s.count = min(s.count+1, s.size)
	}
	h.publish(event{seq: s.seq, name: "request", req: r})
	return s.seq
}

// listWithSeq returns the requests newest-first along with the current sequence.
func (s *store) listWithSeq() ([]Request, uint64) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]Request, 0, s.count)
	for i := range s.count {
		idx := (s.next - 1 - i + s.size) % s.size
		out = append(out, *s.buf[idx])
	}
	return out, s.seq
}

// list returns the requests newest-first.
func (s *store) list() []Request {
	out, _ := s.listWithSeq()
	return out
}

func (s *store) get(id string) (Request, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if r, ok := s.byID[id]; ok {
		return *r, true
	}
	return Request{}, false
}

func (s *store) clear(h *hub) uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.seq++
	clear(s.buf)
	clear(s.byID)
	s.next, s.count = 0, 0
	h.publish(event{seq: s.seq, name: "clear"})
	return s.seq
}

// event is something broadcast to SSE subscribers.
type event struct {
	seq  uint64
	name string // "request" or "clear"
	req  *Request
}

// hub fans events out to subscribers without ever blocking the publisher.
// A subscriber that falls more than subBuffer events behind is dropped (its
// channel is closed) so that it can reconnect and resynchronise instead of
// silently missing events.
type hub struct {
	mu   sync.Mutex
	subs map[chan event]struct{}
}

func newHub() *hub { return &hub{subs: map[chan event]struct{}{}} }

const subBuffer = 64

func (h *hub) subscribe() (<-chan event, func()) {
	ch := make(chan event, subBuffer)
	h.mu.Lock()
	h.subs[ch] = struct{}{}
	h.mu.Unlock()
	return ch, func() {
		h.mu.Lock()
		delete(h.subs, ch)
		h.mu.Unlock()
	}
}

func (h *hub) publish(ev event) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for ch := range h.subs {
		select {
		case ch <- ev:
		default: // slow subscriber: cut it loose
			delete(h.subs, ch)
			close(ch)
		}
	}
}
