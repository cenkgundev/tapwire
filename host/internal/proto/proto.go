package proto

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

const (
	// Request message types
	MsgPing       byte = 0x01
	MsgDump       byte = 0x02
	MsgTap        byte = 0x03
	MsgSwipe      byte = 0x04
	MsgKey        byte = 0x05
	MsgText       byte = 0x06
	MsgWaitFor     byte = 0x07
	MsgScreenshot  byte = 0x08
	MsgMacro       byte = 0x09
	MsgStreamStart byte = 0x0A
	MsgStreamStop  byte = 0x0B

	// Response / push message types
	MsgOK        byte = 0x80
	MsgPong      byte = 0x81
	MsgTreeResp  byte = 0x82
	MsgImgResp   byte = 0x83
	MsgMacroResp byte = 0x84
	MsgTreePush  byte = 0x90
	MsgFramePush byte = 0x91
	MsgErr       byte = 0xFF

	MaxFrameLen = 64 * 1024 * 1024
)

// Frame represents a single binary protocol frame:
// [u32 totalLen][u8 msgType][u32 reqId][payload...]
// where totalLen = 1 + 4 + len(payload).
type Frame struct {
	Type    byte
	ReqID   uint32
	Payload []byte
}

// ReadFrame reads one big-endian binary frame from r.
func ReadFrame(r io.Reader) (*Frame, error) {
	var lenBuf [4]byte
	if _, err := io.ReadFull(r, lenBuf[:]); err != nil {
		return nil, err
	}
	totalLen := binary.BigEndian.Uint32(lenBuf[:])
	if totalLen < 5 {
		return nil, fmt.Errorf("invalid frame length %d: must be >= 5", totalLen)
	}
	if totalLen > MaxFrameLen {
		return nil, fmt.Errorf("frame length %d exceeds max %d", totalLen, MaxFrameLen)
	}

	body := make([]byte, totalLen)
	if _, err := io.ReadFull(r, body); err != nil {
		return nil, err
	}

	return &Frame{
		Type:    body[0],
		ReqID:   binary.BigEndian.Uint32(body[1:5]),
		Payload: body[5:],
	}, nil
}

// WriteFrame writes one big-endian binary frame to w.
func WriteFrame(w io.Writer, msgType byte, reqID uint32, payload []byte) error {
	totalLen := uint64(1 + 4 + len(payload))
	if totalLen > MaxFrameLen {
		return fmt.Errorf("frame length %d exceeds max %d", totalLen, MaxFrameLen)
	}

	var hdr [9]byte
	binary.BigEndian.PutUint32(hdr[0:4], uint32(totalLen))
	hdr[4] = msgType
	binary.BigEndian.PutUint32(hdr[5:9], reqID)

	if _, err := w.Write(hdr[:]); err != nil {
		return err
	}
	if len(payload) > 0 {
		if _, err := w.Write(payload); err != nil {
			return err
		}
	}
	return nil
}

func EncodeTap(x, y int32) []byte {
	buf := make([]byte, 8)
	binary.BigEndian.PutUint32(buf[0:4], uint32(x))
	binary.BigEndian.PutUint32(buf[4:8], uint32(y))
	return buf
}

func DecodeTap(b []byte) (x, y int32, err error) {
	if len(b) < 8 {
		return 0, 0, errors.New("tap payload too short")
	}
	return int32(binary.BigEndian.Uint32(b[0:4])), int32(binary.BigEndian.Uint32(b[4:8])), nil
}

func EncodeSwipe(x1, y1, x2, y2, durationMs int32) []byte {
	buf := make([]byte, 20)
	binary.BigEndian.PutUint32(buf[0:4], uint32(x1))
	binary.BigEndian.PutUint32(buf[4:8], uint32(y1))
	binary.BigEndian.PutUint32(buf[8:12], uint32(x2))
	binary.BigEndian.PutUint32(buf[12:16], uint32(y2))
	binary.BigEndian.PutUint32(buf[16:20], uint32(durationMs))
	return buf
}

func DecodeSwipe(b []byte) (x1, y1, x2, y2, durationMs int32, err error) {
	if len(b) < 20 {
		return 0, 0, 0, 0, 0, errors.New("swipe payload too short")
	}
	return int32(binary.BigEndian.Uint32(b[0:4])),
		int32(binary.BigEndian.Uint32(b[4:8])),
		int32(binary.BigEndian.Uint32(b[8:12])),
		int32(binary.BigEndian.Uint32(b[12:16])),
		int32(binary.BigEndian.Uint32(b[16:20])), nil
}

func EncodeKey(keycode int32) []byte {
	buf := make([]byte, 4)
	binary.BigEndian.PutUint32(buf[0:4], uint32(keycode))
	return buf
}

func DecodeKey(b []byte) (int32, error) {
	if len(b) < 4 {
		return 0, errors.New("key payload too short")
	}
	return int32(binary.BigEndian.Uint32(b[0:4])), nil
}

func EncodeText(s string) []byte {
	return []byte(s)
}

func DecodeText(b []byte) string {
	return string(b)
}

func EncodeWaitFor(timeoutMs int32, query string) []byte {
	buf := make([]byte, 4+len(query))
	binary.BigEndian.PutUint32(buf[0:4], uint32(timeoutMs))
	copy(buf[4:], query)
	return buf
}

func DecodeWaitFor(b []byte) (timeoutMs int32, query string, err error) {
	if len(b) < 4 {
		return 0, "", errors.New("wait_for payload too short")
	}
	return int32(binary.BigEndian.Uint32(b[0:4])), string(b[4:]), nil
}

func EncodeScreenshot(maxDim, quality int32) []byte {
	buf := make([]byte, 8)
	binary.BigEndian.PutUint32(buf[0:4], uint32(maxDim))
	binary.BigEndian.PutUint32(buf[4:8], uint32(quality))
	return buf
}

func DecodeScreenshot(b []byte) (maxDim, quality int32, err error) {
	if len(b) < 8 {
		return 0, 0, errors.New("screenshot payload too short")
	}
	return int32(binary.BigEndian.Uint32(b[0:4])), int32(binary.BigEndian.Uint32(b[4:8])), nil
}

func EncodeMacro(jsonStr string) []byte {
	return []byte(jsonStr)
}

func EncodeStreamStart(maxDim, quality, maxFps int32) []byte {
	buf := make([]byte, 12)
	binary.BigEndian.PutUint32(buf[0:4], uint32(maxDim))
	binary.BigEndian.PutUint32(buf[4:8], uint32(quality))
	binary.BigEndian.PutUint32(buf[8:12], uint32(maxFps))
	return buf
}

func DecodeStreamStart(b []byte) (maxDim, quality, maxFps int32, err error) {
	if len(b) < 12 {
		return 0, 0, 0, errors.New("stream_start payload too short")
	}
	return int32(binary.BigEndian.Uint32(b[0:4])),
		int32(binary.BigEndian.Uint32(b[4:8])),
		int32(binary.BigEndian.Uint32(b[8:12])), nil
}

// FramePush represents an unsolicited 0x91 FRAME_PUSH payload:
// [u32 seq][u64 tsMs][u16 width][u16 height][raw JPEG bytes]
type FramePush struct {
	Seq    uint32
	TsMs   uint64
	Width  uint16
	Height uint16
	JPEG   []byte
}

func EncodeFramePush(fp *FramePush) []byte {
	buf := make([]byte, 16+len(fp.JPEG))
	binary.BigEndian.PutUint32(buf[0:4], fp.Seq)
	binary.BigEndian.PutUint64(buf[4:12], fp.TsMs)
	binary.BigEndian.PutUint16(buf[12:14], fp.Width)
	binary.BigEndian.PutUint16(buf[14:16], fp.Height)
	copy(buf[16:], fp.JPEG)
	return buf
}

func DecodeFramePush(b []byte) (*FramePush, error) {
	if len(b) < 16 {
		return nil, errors.New("frame_push payload too short")
	}
	jpeg := make([]byte, len(b)-16)
	copy(jpeg, b[16:])
	return &FramePush{
		Seq:    binary.BigEndian.Uint32(b[0:4]),
		TsMs:   binary.BigEndian.Uint64(b[4:12]),
		Width:  binary.BigEndian.Uint16(b[12:14]),
		Height: binary.BigEndian.Uint16(b[14:16]),
		JPEG:   jpeg,
	}, nil
}
