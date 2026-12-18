package daemon

import (
	"errors"
	"sync"
	"time"

	"tapwire/internal/proto"
)

// ErrNoFrame is returned when the host RAM frame ring buffer has no frames yet.
var ErrNoFrame = errors.New("no frame in ring buffer (run 'tapwire stream start' first)")

// FrameEntry is a single cached JPEG frame stored in the host RAM ring buffer.
type FrameEntry struct {
	Seq        uint32
	TsMs       uint64
	Width      uint16
	Height     uint16
	JPEG       []byte
	ReceivedAt time.Time
}

// FrameRing is a thread-safe fixed-capacity ring buffer of recent device frames in host RAM.
type FrameRing struct {
	mu     sync.RWMutex
	buf    []*FrameEntry
	cap    int
	head   int // next write index
	count  int
	notify chan struct{}
}

// NewFrameRing creates a FrameRing with the given capacity (defaults to 4 if <= 0).
func NewFrameRing(capacity int) *FrameRing {
	if capacity <= 0 {
		capacity = 4
	}
	return &FrameRing{
		buf:    make([]*FrameEntry, capacity),
		cap:    capacity,
		notify: make(chan struct{}),
	}
}

// Push appends a frame to the ring buffer, overwriting the oldest entry when full.
func (r *FrameRing) Push(fp *proto.FramePush) {
	if fp == nil {
		return
	}
	jpegCopy := make([]byte, len(fp.JPEG))
	copy(jpegCopy, fp.JPEG)

	entry := &FrameEntry{
		Seq:        fp.Seq,
		TsMs:       fp.TsMs,
		Width:      fp.Width,
		Height:     fp.Height,
		JPEG:       jpegCopy,
		ReceivedAt: time.Now(),
	}

	r.mu.Lock()
	r.buf[r.head] = entry
	r.head = (r.head + 1) % r.cap
	if r.count < r.cap {
		r.count++
	}
	close(r.notify)
	r.notify = make(chan struct{})
	r.mu.Unlock()
}

// Latest returns the most recently pushed frame or ErrNoFrame if empty.
func (r *FrameRing) Latest() (*FrameEntry, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.count == 0 {
		return nil, ErrNoFrame
	}
	idx := (r.head - 1 + r.cap) % r.cap
	return r.buf[idx], nil
}

// All returns all frames currently in the ring buffer in chronological order (oldest -> newest).
func (r *FrameRing) All() []*FrameEntry {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.count == 0 {
		return nil
	}
	out := make([]*FrameEntry, r.count)
	start := (r.head - r.count + r.cap) % r.cap
	for i := 0; i < r.count; i++ {
		out[i] = r.buf[(start+i)%r.cap]
	}
	return out
}

// Len returns the number of frames currently stored in the ring buffer.
func (r *FrameRing) Len() int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.count
}

// Clear empties the ring buffer.
func (r *FrameRing) Clear() {
	r.mu.Lock()
	for i := range r.buf {
		r.buf[i] = nil
	}
	r.head = 0
	r.count = 0
	r.mu.Unlock()
}

// WaitForFrame blocks until a frame with Seq != afterSeq arrives (or any frame if afterSeq == 0 and empty)
// or until timeout elapses.
func (r *FrameRing) WaitForFrame(afterSeq uint32, timeout time.Duration) (*FrameEntry, bool) {
	deadline := time.Now().Add(timeout)
	for {
		r.mu.RLock()
		var latest *FrameEntry
		if r.count > 0 {
			latest = r.buf[(r.head-1+r.cap)%r.cap]
		}
		ch := r.notify
		r.mu.RUnlock()

		if latest != nil && latest.Seq != afterSeq {
			return latest, true
		}

		remaining := time.Until(deadline)
		if remaining <= 0 {
			return latest, false
		}

		timer := time.NewTimer(remaining)
		select {
		case <-ch:
			timer.Stop()
		case <-timer.C:
			return latest, false
		}
	}
}
