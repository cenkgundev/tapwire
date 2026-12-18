package daemon

import (
	"bytes"
	"errors"
	"testing"
	"time"

	"tapwire/internal/proto"
)

func TestFrameRingBuffer(t *testing.T) {
	ring := NewFrameRing(4)

	// Empty ring should return ErrNoFrame.
	if _, err := ring.Latest(); !errors.Is(err, ErrNoFrame) {
		t.Fatalf("expected ErrNoFrame on empty ring, got %v", err)
	}
	if ring.Len() != 0 {
		t.Fatalf("expected Len()=0, got %d", ring.Len())
	}

	// Push 6 frames into capacity-4 ring.
	for i := uint32(1); i <= 6; i++ {
		ring.Push(&proto.FramePush{
			Seq:    i,
			TsMs:   uint64(1000 + i),
			Width:  360,
			Height: 768,
			JPEG:   []byte{0xFF, 0xD8, byte(i), 0xFF, 0xD9},
		})
	}

	if ring.Len() != 4 {
		t.Fatalf("expected Len()=4 after 6 pushes, got %d", ring.Len())
	}

	latest, err := ring.Latest()
	if err != nil {
		t.Fatalf("Latest() failed: %v", err)
	}
	if latest.Seq != 6 || latest.Width != 360 || latest.Height != 768 {
		t.Fatalf("unexpected latest frame: %+v", latest)
	}
	if !bytes.Equal(latest.JPEG, []byte{0xFF, 0xD8, 6, 0xFF, 0xD9}) {
		t.Fatalf("unexpected latest JPEG bytes: %x", latest.JPEG)
	}

	// Verify chronological order [3, 4, 5, 6].
	all := ring.All()
	if len(all) != 4 {
		t.Fatalf("expected 4 frames from All(), got %d", len(all))
	}
	wantSeqs := []uint32{3, 4, 5, 6}
	for i, want := range wantSeqs {
		if all[i].Seq != want {
			t.Fatalf("All()[%d].Seq = %d, want %d", i, all[i].Seq, want)
		}
	}

	// Verify WaitForFrame wakes up when a new frame arrives.
	go func() {
		time.Sleep(15 * time.Millisecond)
		ring.Push(&proto.FramePush{
			Seq:    7,
			TsMs:   2000,
			Width:  360,
			Height: 768,
			JPEG:   []byte{0xFF, 0xD8, 7, 0xFF, 0xD9},
		})
	}()

	got, ok := ring.WaitForFrame(6, 500*time.Millisecond)
	if !ok || got == nil || got.Seq != 7 {
		t.Fatalf("WaitForFrame expected seq=7, got (%+v, %v)", got, ok)
	}
}
