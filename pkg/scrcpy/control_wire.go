package scrcpy

import (
	"encoding/binary"
	"fmt"
	"io"
	"strings"
	"unicode/utf8"

	"github.com/yingshuaichen/aero-android/pkg/protocol"
)

// Scrcpy v2.7 wire message types (ControlMessage.java & DeviceMessage.java).
const (
	scrcpyCtrlInjectKeycode           uint8 = 0
	scrcpyCtrlInjectText              uint8 = 1
	scrcpyCtrlInjectTouchEvent        uint8 = 2
	scrcpyCtrlInjectScrollEvent       uint8 = 3
	scrcpyCtrlExpandNotificationPanel uint8 = 5
	scrcpyCtrlSetClipboard            uint8 = 9
	scrcpyCtrlSetScreenPowerMode      uint8 = 10
	scrcpyCtrlRotateDevice            uint8 = 11

	scrcpyScreenPowerModeOff    uint8 = 0
	scrcpyScreenPowerModeNormal uint8 = 2

	scrcpyMotionButtonPrimary uint32 = 1

	// MaxInjectTextChunkBytes matches ControlMessageReader.INJECT_TEXT_MAX_LENGTH in Scrcpy v2.7.
	MaxInjectTextChunkBytes = 300
	// MaxSetClipboardTextBytes matches ControlMessageReader.CLIPBOARD_TEXT_MAX_LENGTH ((1<<18) - 14) in Scrcpy v2.7.
	MaxSetClipboardTextBytes = 262130
	// maxDeviceClipboardBytes bounds upstream clipboard payloads against corrupted length headers.
	maxDeviceClipboardBytes = 1 << 20
)

// DeviceMessageType identifies upstream messages sent by scrcpy-server over controlConn.
type DeviceMessageType uint8

const (
	DeviceMsgClipboard    DeviceMessageType = 0
	DeviceMsgAckClipboard DeviceMessageType = 1
	DeviceMsgUHIDOutput   DeviceMessageType = 2
)

// DeviceMessage represents a decoded upstream message from Scrcpy's DeviceMessageWriter.
type DeviceMessage struct {
	Type          DeviceMessageType
	ClipboardText string
	AckSeq        uint64
}

// EncodeScrcpyTouch encodes an AeroTest TouchEvent into Scrcpy v2.7's 32-byte TYPE_INJECT_TOUCH_EVENT wire format.
func EncodeScrcpyTouch(ev protocol.TouchEvent) [32]byte {
	var buf [32]byte
	buf[0] = scrcpyCtrlInjectTouchEvent
	buf[1] = uint8(ev.Action)
	binary.BigEndian.PutUint64(buf[2:10], uint64(int64(ev.PointerID)))
	binary.BigEndian.PutUint32(buf[10:14], uint32(ev.X))
	binary.BigEndian.PutUint32(buf[14:18], uint32(ev.Y))
	binary.BigEndian.PutUint16(buf[18:20], ev.ScreenWidth)
	binary.BigEndian.PutUint16(buf[20:22], ev.ScreenHeight)

	pressure := ev.Pressure
	if ev.Action == protocol.TouchActionUp || ev.Action == protocol.TouchActionCancel {
		pressure = 0
	}
	binary.BigEndian.PutUint16(buf[22:24], pressure)

	var actionBtn uint32
	if ev.Action == protocol.TouchActionDown || ev.Action == protocol.TouchActionUp {
		actionBtn = scrcpyMotionButtonPrimary
	}
	binary.BigEndian.PutUint32(buf[24:28], actionBtn)

	var buttons uint32
	if ev.Action == protocol.TouchActionDown || ev.Action == protocol.TouchActionMove {
		buttons = scrcpyMotionButtonPrimary
	}
	binary.BigEndian.PutUint32(buf[28:32], buttons)
	return buf
}

// EncodeScrcpyScroll encodes an AeroTest ScrollEvent into Scrcpy v2.7's 21-byte TYPE_INJECT_SCROLL_EVENT wire format.
func EncodeScrcpyScroll(ev protocol.ScrollEvent) []byte {
	var buf [21]byte
	buf[0] = scrcpyCtrlInjectScrollEvent
	binary.BigEndian.PutUint32(buf[1:5], uint32(ev.X))
	binary.BigEndian.PutUint32(buf[5:9], uint32(ev.Y))
	binary.BigEndian.PutUint16(buf[9:11], ev.ScreenWidth)
	binary.BigEndian.PutUint16(buf[11:13], ev.ScreenHeight)
	binary.BigEndian.PutUint16(buf[13:15], uint16(clampScrollFixedPoint(ev.HScroll)))
	binary.BigEndian.PutUint16(buf[15:17], uint16(clampScrollFixedPoint(ev.VScroll)))
	binary.BigEndian.PutUint32(buf[17:21], 0)
	return buf[:]
}

func clampScrollFixedPoint(steps int32) int16 {
	// Scrcpy Binary.i16FixedPointToFloat divides by 32768.0f and multiplies scroll ticks by 16,
	// so 2048 equals 1.0 smooth scroll tick.
	scaled := int64(steps) * 2048
	if scaled > 32767 {
		return 32767
	}
	if scaled < -32768 {
		return -32768
	}
	return int16(scaled)
}

// EncodeScrcpyKey encodes an AeroTest KeyEvent into 14 bytes (DOWN or UP) or 28 bytes (CLICK = DOWN + UP).
func EncodeScrcpyKey(ev protocol.KeyEvent) ([]byte, error) {
	switch ev.Action {
	case protocol.KeyActionDown:
		pkt := encodeSingleKeycode(0, ev.KeyCode, ev.MetaState)
		return pkt[:], nil
	case protocol.KeyActionUp:
		pkt := encodeSingleKeycode(1, ev.KeyCode, ev.MetaState)
		return pkt[:], nil
	case protocol.KeyActionClick:
		var both [28]byte
		down := encodeSingleKeycode(0, ev.KeyCode, ev.MetaState)
		up := encodeSingleKeycode(1, ev.KeyCode, ev.MetaState)
		copy(both[0:14], down[:])
		copy(both[14:28], up[:])
		return both[:], nil
	default:
		return nil, fmt.Errorf("scrcpy: unsupported key action %d", ev.Action)
	}
}

func encodeSingleKeycode(action uint8, keyCode, metaState uint32) [14]byte {
	var buf [14]byte
	buf[0] = scrcpyCtrlInjectKeycode
	buf[1] = action
	binary.BigEndian.PutUint32(buf[2:6], keyCode)
	binary.BigEndian.PutUint32(buf[6:10], 0) // repeat = 0
	binary.BigEndian.PutUint32(buf[10:14], metaState)
	return buf
}

// EncodeScrcpyTextInject chunks UTF-8 text on valid rune boundaries (<= 300 bytes per message)
// into one or more concatenated TYPE_INJECT_TEXT messages.
func EncodeScrcpyTextInject(text string) []byte {
	clean := strings.ToValidUTF8(text, "\uFFFD")
	if len(clean) == 0 {
		return nil
	}

	chunks := splitUTF8ByMaxBytes(clean, MaxInjectTextChunkBytes)
	totalBytes := 0
	for _, c := range chunks {
		totalBytes += 5 + len(c)
	}

	out := make([]byte, 0, totalBytes)
	var hdr [5]byte
	hdr[0] = scrcpyCtrlInjectText
	for _, c := range chunks {
		binary.BigEndian.PutUint32(hdr[1:5], uint32(len(c)))
		out = append(out, hdr[:]...)
		out = append(out, c...)
	}
	return out
}

// EncodeScrcpySetClipboard encodes TYPE_SET_CLIPBOARD, truncating cleanly on a UTF-8 rune boundary <= 262130 bytes.
func EncodeScrcpySetClipboard(seq uint64, paste bool, text string) []byte {
	clean := truncateUTF8MaxBytes(strings.ToValidUTF8(text, "\uFFFD"), MaxSetClipboardTextBytes)
	out := make([]byte, 14+len(clean))
	out[0] = scrcpyCtrlSetClipboard
	binary.BigEndian.PutUint64(out[1:9], seq)
	if paste {
		out[9] = 1
	}
	binary.BigEndian.PutUint32(out[10:14], uint32(len(clean)))
	copy(out[14:], clean)
	return out
}

// EncodeScrcpyDeviceCommand maps AeroTest DeviceCommandType to Scrcpy v2.7 native control bytes.
func EncodeScrcpyDeviceCommand(cmd protocol.DeviceCommandType) ([]byte, error) {
	switch cmd {
	case protocol.DeviceCmdRotate:
		return []byte{scrcpyCtrlRotateDevice}, nil
	case protocol.DeviceCmdScreenPowerOff:
		return []byte{scrcpyCtrlSetScreenPowerMode, scrcpyScreenPowerModeOff}, nil
	case protocol.DeviceCmdScreenPowerOn:
		return []byte{scrcpyCtrlSetScreenPowerMode, scrcpyScreenPowerModeNormal}, nil
	case protocol.DeviceCmdExpandNotifications:
		return []byte{scrcpyCtrlExpandNotificationPanel}, nil
	case protocol.DeviceCmdVolumeUp:
		return EncodeScrcpyKey(protocol.KeyEvent{Action: protocol.KeyActionClick, KeyCode: 24})
	case protocol.DeviceCmdVolumeDown:
		return EncodeScrcpyKey(protocol.KeyEvent{Action: protocol.KeyActionClick, KeyCode: 25})
	case protocol.DeviceCmdVolumeMute:
		return EncodeScrcpyKey(protocol.KeyEvent{Action: protocol.KeyActionClick, KeyCode: 164})
	default:
		return nil, fmt.Errorf("scrcpy: unsupported device command %d", cmd)
	}
}

// ReadScrcpyDeviceMessage reads and decodes one upstream message from Scrcpy's control socket.
func ReadScrcpyDeviceMessage(r io.Reader) (DeviceMessage, error) {
	var typeBuf [1]byte
	if _, err := io.ReadFull(r, typeBuf[:]); err != nil {
		return DeviceMessage{}, err
	}

	msgType := DeviceMessageType(typeBuf[0])
	switch msgType {
	case DeviceMsgClipboard:
		var lenBuf [4]byte
		if _, err := io.ReadFull(r, lenBuf[:]); err != nil {
			return DeviceMessage{}, fmt.Errorf("scrcpy read clipboard length: %w", err)
		}
		n := binary.BigEndian.Uint32(lenBuf[:])
		if n > maxDeviceClipboardBytes {
			return DeviceMessage{}, fmt.Errorf("scrcpy clipboard payload length %d exceeds limit %d", n, maxDeviceClipboardBytes)
		}
		if n == 0 {
			return DeviceMessage{Type: DeviceMsgClipboard, ClipboardText: ""}, nil
		}
		payload := make([]byte, n)
		if _, err := io.ReadFull(r, payload); err != nil {
			return DeviceMessage{}, fmt.Errorf("scrcpy read clipboard body: %w", err)
		}
		return DeviceMessage{
			Type:          DeviceMsgClipboard,
			ClipboardText: string(payload),
		}, nil

	case DeviceMsgAckClipboard:
		var seqBuf [8]byte
		if _, err := io.ReadFull(r, seqBuf[:]); err != nil {
			return DeviceMessage{}, fmt.Errorf("scrcpy read ack_clipboard seq: %w", err)
		}
		return DeviceMessage{
			Type:   DeviceMsgAckClipboard,
			AckSeq: binary.BigEndian.Uint64(seqBuf[:]),
		}, nil

	case DeviceMsgUHIDOutput:
		var hdr [4]byte
		if _, err := io.ReadFull(r, hdr[:]); err != nil {
			return DeviceMessage{}, fmt.Errorf("scrcpy read uhid_output header: %w", err)
		}
		size := binary.BigEndian.Uint16(hdr[2:4])
		if size > 0 {
			if _, err := io.CopyN(io.Discard, r, int64(size)); err != nil {
				return DeviceMessage{}, fmt.Errorf("scrcpy skip uhid_output payload: %w", err)
			}
		}
		return DeviceMessage{Type: DeviceMsgUHIDOutput}, nil

	default:
		return DeviceMessage{}, fmt.Errorf("scrcpy unknown upstream device message type %d", typeBuf[0])
	}
}

func splitUTF8ByMaxBytes(s string, maxBytes int) []string {
	if len(s) == 0 || maxBytes <= 0 {
		return nil
	}
	if len(s) <= maxBytes {
		return []string{s}
	}

	var chunks []string
	for len(s) > 0 {
		if len(s) <= maxBytes {
			chunks = append(chunks, s)
			break
		}
		cut := maxBytes
		for cut > 0 && !utf8.RuneStart(s[cut]) {
			cut--
		}
		if cut == 0 {
			_, width := utf8.DecodeRuneInString(s)
			cut = width
		}
		chunks = append(chunks, s[:cut])
		s = s[cut:]
	}
	return chunks
}

func truncateUTF8MaxBytes(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}
