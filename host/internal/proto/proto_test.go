package proto

import (
	"bytes"
	"testing"
)

func TestFrameRoundTrip(t *testing.T) {
	var buf bytes.Buffer

	frames := []Frame{
		{Type: MsgPing, ReqID: 1, Payload: nil},
		{Type: MsgPong, ReqID: 1, Payload: []byte{}},
		{Type: MsgTap, ReqID: 42, Payload: EncodeTap(540, 1200)},
		{Type: MsgTreePush, ReqID: 0, Payload: []byte(`{"seq":7,"ts":123,"pkg":"com.test","nodes":[]}`)},
		{Type: MsgErr, ReqID: 99, Payload: []byte("boom")},
	}

	for _, f := range frames {
		if err := WriteFrame(&buf, f.Type, f.ReqID, f.Payload); err != nil {
			t.Fatalf("WriteFrame(%#x) failed: %v", f.Type, err)
		}
	}

	for i, want := range frames {
		got, err := ReadFrame(&buf)
		if err != nil {
			t.Fatalf("ReadFrame[%d] failed: %v", i, err)
		}
		if got.Type != want.Type {
			t.Errorf("frame[%d] type = %#x, want %#x", i, got.Type, want.Type)
		}
		if got.ReqID != want.ReqID {
			t.Errorf("frame[%d] reqID = %d, want %d", i, got.ReqID, want.ReqID)
		}
		if !bytes.Equal(got.Payload, want.Payload) {
			t.Errorf("frame[%d] payload = %x, want %x", i, got.Payload, want.Payload)
		}
	}
}

func TestReadFrameInvalidLength(t *testing.T) {
	// totalLen = 4 (< 5 minimum)
	bad := []byte{0x00, 0x00, 0x00, 0x04, 0x01, 0x00, 0x00, 0x00}
	if _, err := ReadFrame(bytes.NewReader(bad)); err == nil {
		t.Fatal("expected error for totalLen < 5, got nil")
	}

	// totalLen > MaxFrameLen
	huge := []byte{0x7F, 0xFF, 0xFF, 0xFF}
	if _, err := ReadFrame(bytes.NewReader(huge)); err == nil {
		t.Fatal("expected error for totalLen > MaxFrameLen, got nil")
	}
}

func TestPayloadCodecs(t *testing.T) {
	x, y, err := DecodeTap(EncodeTap(123, 456))
	if err != nil || x != 123 || y != 456 {
		t.Fatalf("Tap codec mismatch: got (%d,%d,%v)", x, y, err)
	}

	x1, y1, x2, y2, ms, err := DecodeSwipe(EncodeSwipe(10, 20, 300, 400, 250))
	if err != nil || x1 != 10 || y1 != 20 || x2 != 300 || y2 != 400 || ms != 250 {
		t.Fatalf("Swipe codec mismatch: got (%d,%d,%d,%d,%d,%v)", x1, y1, x2, y2, ms, err)
	}

	code, err := DecodeKey(EncodeKey(4))
	if err != nil || code != 4 {
		t.Fatalf("Key codec mismatch: got (%d,%v)", code, err)
	}

	if got := DecodeText(EncodeText("hello world 🚀")); got != "hello world 🚀" {
		t.Fatalf("Text codec mismatch: got %q", got)
	}

	timeout, query, err := DecodeWaitFor(EncodeWaitFor(3500, "#search_bar"))
	if err != nil || timeout != 3500 || query != "#search_bar" {
		t.Fatalf("WaitFor codec mismatch: got (%d,%q,%v)", timeout, query, err)
	}

	maxDim, quality, err := DecodeScreenshot(EncodeScreenshot(768, 80))
	if err != nil || maxDim != 768 || quality != 80 {
		t.Fatalf("Screenshot codec mismatch: got (%d,%d,%v)", maxDim, quality, err)
	}

	sDim, sQual, sFps, err := DecodeStreamStart(EncodeStreamStart(768, 75, 15))
	if err != nil || sDim != 768 || sQual != 75 || sFps != 15 {
		t.Fatalf("StreamStart codec mismatch: got (%d,%d,%d,%v)", sDim, sQual, sFps, err)
	}
	if _, _, _, err := DecodeStreamStart([]byte{1, 2, 3}); err == nil {
		t.Fatal("expected error for short StreamStart payload")
	}

	wantFP := &FramePush{
		Seq:    42,
		TsMs:   1734567890123,
		Width:  360,
		Height: 768,
		JPEG:   []byte{0xFF, 0xD8, 0xFF, 0xE0, 0x00, 0x10, 0xFF, 0xD9},
	}
	encodedFP := EncodeFramePush(wantFP)
	gotFP, err := DecodeFramePush(encodedFP)
	if err != nil {
		t.Fatalf("DecodeFramePush failed: %v", err)
	}
	if gotFP.Seq != wantFP.Seq || gotFP.TsMs != wantFP.TsMs || gotFP.Width != wantFP.Width || gotFP.Height != wantFP.Height || !bytes.Equal(gotFP.JPEG, wantFP.JPEG) {
		t.Fatalf("FramePush codec mismatch: got %+v, want %+v", gotFP, wantFP)
	}
	if _, err := DecodeFramePush([]byte{1, 2, 3, 4}); err == nil {
		t.Fatal("expected error for short FramePush payload")
	}
}

func TestStreamFrameRoundTrip(t *testing.T) {
	var buf bytes.Buffer

	fpPayload := EncodeFramePush(&FramePush{
		Seq:    7,
		TsMs:   1700000000000,
		Width:  384,
		Height: 768,
		JPEG:   []byte{0xFF, 0xD8, 0xAA, 0xBB, 0xFF, 0xD9},
	})

	frames := []Frame{
		{Type: MsgStreamStart, ReqID: 11, Payload: EncodeStreamStart(768, 75, 15)},
		{Type: MsgOK, ReqID: 11, Payload: []byte(`{"backend":"uiautomation","w":384,"h":768,"fps":15}`)},
		{Type: MsgFramePush, ReqID: 0, Payload: fpPayload},
		{Type: MsgStreamStop, ReqID: 12, Payload: nil},
		{Type: MsgOK, ReqID: 12, Payload: []byte{}},
	}

	for _, f := range frames {
		if err := WriteFrame(&buf, f.Type, f.ReqID, f.Payload); err != nil {
			t.Fatalf("WriteFrame(%#x) failed: %v", f.Type, err)
		}
	}

	for i, want := range frames {
		got, err := ReadFrame(&buf)
		if err != nil {
			t.Fatalf("ReadFrame[%d] failed: %v", i, err)
		}
		if got.Type != want.Type || got.ReqID != want.ReqID || !bytes.Equal(got.Payload, want.Payload) {
			t.Fatalf("frame[%d] mismatch: got (%#x,%d,%x), want (%#x,%d,%x)",
				i, got.Type, got.ReqID, got.Payload, want.Type, want.ReqID, want.Payload)
		}
	}
}
