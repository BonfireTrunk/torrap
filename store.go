// SPDX-License-Identifier: AGPL-3.0-or-later

package torrap

import "sync"

// store is a lazily allocated ring buffer of captured requests with ID lookup.
// When count > 0, the live elements occupy buf[(head+k)%len(buf)] for
// 0 <= k < count in strictly increasing seq order.
type store struct {
	mu    sync.RWMutex
	size  int // max capacity; <=0 means disabled
	seq   uint64
	buf   []*Request
	head  int // index of the oldest element in buf
	count int
	byID  map[string]*Request
}

func newStore(size int) *store {
	return &store{size: size}
}

// add stores r (when history is enabled) and publishes it to h under a single
// lock so ring state and SSE sequence order never diverge. The store keeps the
// pointer: r must not be modified later.
func (s *store) add(r *Request, h *hub) uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.seq++
	r.seq = s.seq
	if s.size > 0 {
		if s.byID == nil {
			s.byID = make(map[string]*Request, min(s.size, 4))
		}
		switch {
		case s.count < len(s.buf):
			s.buf[(s.head+s.count)%len(s.buf)] = r
			s.count++
		case len(s.buf) < s.size:
			newCap := min(s.size, max(4, len(s.buf)*2))
			nb := make([]*Request, newCap)
			if s.count > 0 {
				n := copy(nb, s.buf[s.head:])
				copy(nb[n:], s.buf[:s.count-n])
			}
			nb[s.count] = r
			s.buf = nb
			s.head = 0
			s.count++
		default:
			if old := s.buf[s.head]; old != nil {
				delete(s.byID, old.ID)
			}
			s.buf[s.head] = r
			s.head = (s.head + 1) % s.size
		}
		s.byID[r.ID] = r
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
		idx := (s.head + s.count - 1 - i) % len(s.buf)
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

// ack evicts all stored requests with sequence <= seq and returns how many
// were removed. It does not advance seq or broadcast a clear event.
func (s *store) ack(seq uint64) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	removed := 0
	for s.count > 0 {
		r := s.buf[s.head]
		if r.seq > seq {
			break
		}
		delete(s.byID, r.ID)
		s.buf[s.head] = nil
		s.head = (s.head + 1) % len(s.buf)
		s.count--
		removed++
	}
	if s.count == 0 {
		s.buf = nil
		s.byID = nil
		s.head = 0
	}
	return removed
}

func (s *store) clear(h *hub) uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.seq++
	s.buf = nil
	s.byID = nil
	s.head, s.count = 0, 0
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
	mu     sync.Mutex
	subs   map[chan event]struct{}
	active int // admitted stream handlers, including slow ones still draining
}

func newHub() *hub { return &hub{} }

const subBuffer = 64

func (h *hub) subscribe() (<-chan event, func()) {
	ch, cancel, _ := h.trySubscribe(0)
	return ch, cancel
}

func (h *hub) trySubscribe(max int) (<-chan event, func(), bool) {
	h.mu.Lock()
	if max > 0 && h.active >= max {
		h.mu.Unlock()
		return nil, nil, false
	}
	ch := make(chan event, subBuffer)
	if h.subs == nil {
		h.subs = make(map[chan event]struct{})
	}
	h.subs[ch] = struct{}{}
	h.active++
	h.mu.Unlock()
	var done bool
	return ch, func() {
		h.mu.Lock()
		if !done {
			done = true
			h.active--
			delete(h.subs, ch)
			if len(h.subs) == 0 {
				h.subs = nil
			}
		}
		h.mu.Unlock()
	}, true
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
	if len(h.subs) == 0 {
		h.subs = nil
	}
}
