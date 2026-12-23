package scrcpy

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/yingshuaichen/aero-android/pkg/adb"
	"github.com/yingshuaichen/aero-android/pkg/deps"
	"github.com/yingshuaichen/aero-android/pkg/protocol"
)

func TestControlWire_TouchEncoding(t *testing.T) {
	// DOWN event
	down := EncodeScrcpyTouch(protocol.TouchEvent{
		Action:       protocol.TouchActionDown,
		PointerID:    2,
		X:            288,
		Y:            720,
		ScreenWidth:  576,
		ScreenHeight: 1440,
		Pressure:     0xFFFF,
	})
	if len(down) != 32 {
		t.Fatalf("touch packet len = %d, want 32", len(down))
	}
	if down[0] != 2 || down[1] != 0 {
		t.Fatalf("touch header = [%d, %d], want [2, 0]", down[0], down[1])
	}
	if gotPtr := int64(binary.BigEndian.Uint64(down[2:10])); gotPtr != 2 {
		t.Fatalf("pointerId = %d, want 2", gotPtr)
	}
	if gotX := binary.BigEndian.Uint32(down[10:14]); gotX != 288 {
		t.Fatalf("x = %d, want 288", gotX)
	}
	if gotY := binary.BigEndian.Uint32(down[14:18]); gotY != 720 {
		t.Fatalf("y = %d, want 720", gotY)
	}
	if gotW := binary.BigEndian.Uint16(down[18:20]); gotW != 576 {
		t.Fatalf("w = %d, want 576", gotW)
	}
	if gotH := binary.BigEndian.Uint16(down[20:22]); gotH != 1440 {
		t.Fatalf("h = %d, want 1440", gotH)
	}
	if gotP := binary.BigEndian.Uint16(down[22:24]); gotP != 0xFFFF {
		t.Fatalf("pressure = 0x%x, want 0xFFFF", gotP)
	}
	if gotActBtn := binary.BigEndian.Uint32(down[24:28]); gotActBtn != 1 {
		t.Fatalf("DOWN actionButton = %d, want 1", gotActBtn)
	}
	if gotBtns := binary.BigEndian.Uint32(down[28:32]); gotBtns != 1 {
		t.Fatalf("DOWN buttons = %d, want 1", gotBtns)
	}

	// MOVE event: actionButton=0, buttons=1, pressure preserved
	move := EncodeScrcpyTouch(protocol.TouchEvent{
		Action:       protocol.TouchActionMove,
		PointerID:    2,
		X:            300,
		Y:            740,
		ScreenWidth:  576,
		ScreenHeight: 1440,
		Pressure:     0x8000,
	})
	if move[1] != 2 {
		t.Fatalf("MOVE action = %d, want 2", move[1])
	}
	if gotP := binary.BigEndian.Uint16(move[22:24]); gotP != 0x8000 {
		t.Fatalf("MOVE pressure = 0x%x, want 0x8000", gotP)
	}
	if gotActBtn := binary.BigEndian.Uint32(move[24:28]); gotActBtn != 0 {
		t.Fatalf("MOVE actionButton = %d, want 0", gotActBtn)
	}
	if gotBtns := binary.BigEndian.Uint32(move[28:32]); gotBtns != 1 {
		t.Fatalf("MOVE buttons = %d, want 1", gotBtns)
	}

	// UP event: pressure forced to 0, actionButton=1, buttons=0
	up := EncodeScrcpyTouch(protocol.TouchEvent{
		Action:       protocol.TouchActionUp,
		PointerID:    2,
		X:            300,
		Y:            740,
		ScreenWidth:  576,
		ScreenHeight: 1440,
		Pressure:     0xFFFF,
	})
	if up[1] != 1 {
		t.Fatalf("UP action = %d, want 1", up[1])
	}
	if gotP := binary.BigEndian.Uint16(up[22:24]); gotP != 0 {
		t.Fatalf("UP pressure = %d, want 0", gotP)
	}
	if gotActBtn := binary.BigEndian.Uint32(up[24:28]); gotActBtn != 1 {
		t.Fatalf("UP actionButton = %d, want 1", gotActBtn)
	}
	if gotBtns := binary.BigEndian.Uint32(up[28:32]); gotBtns != 0 {
		t.Fatalf("UP buttons = %d, want 0", gotBtns)
	}

	// CANCEL event: pressure forced to 0, actionButton=0, buttons=0
	cancel := EncodeScrcpyTouch(protocol.TouchEvent{
		Action:   protocol.TouchActionCancel,
		Pressure: 0xFFFF,
	})
	if cancel[1] != 3 || binary.BigEndian.Uint16(cancel[22:24]) != 0 ||
		binary.BigEndian.Uint32(cancel[24:28]) != 0 || binary.BigEndian.Uint32(cancel[28:32]) != 0 {
		t.Fatalf("unexpected CANCEL packet: %x", cancel)
	}
}

func TestControlWire_ScrollKeyTextClipboardAndCommands(t *testing.T) {
	// 1. Scroll (21 bytes)
	scroll := EncodeScrcpyScroll(protocol.ScrollEvent{
		X:            100,
		Y:            200,
		ScreenWidth:  576,
		ScreenHeight: 1440,
		HScroll:      1,
		VScroll:      -20, // clamps to -32768
	})
	if len(scroll) != 21 {
		t.Fatalf("scroll len = %d, want 21", len(scroll))
	}
	if scroll[0] != 3 {
		t.Fatalf("scroll type = %d, want 3", scroll[0])
	}
	if gotH := int16(binary.BigEndian.Uint16(scroll[13:15])); gotH != 2048 {
		t.Fatalf("hScroll fixed = %d, want 2048", gotH)
	}
	if gotV := int16(binary.BigEndian.Uint16(scroll[15:17])); gotV != -32768 {
		t.Fatalf("vScroll fixed = %d, want -32768", gotV)
	}
	if gotBtns := binary.BigEndian.Uint32(scroll[17:21]); gotBtns != 0 {
		t.Fatalf("scroll buttons = %d, want 0", gotBtns)
	}

	// 2. Key DOWN (14B) and CLICK (28B = DOWN + UP)
	keyDown, err := EncodeScrcpyKey(protocol.KeyEvent{
		Action:    protocol.KeyActionDown,
		KeyCode:   3, // HOME
		MetaState: 1,
	})
	if err != nil || len(keyDown) != 14 {
		t.Fatalf("EncodeScrcpyKey(DOWN) len=%d err=%v, want 14 nil", len(keyDown), err)
	}
	if keyDown[0] != 0 || keyDown[1] != 0 ||
		binary.BigEndian.Uint32(keyDown[2:6]) != 3 ||
		binary.BigEndian.Uint32(keyDown[6:10]) != 0 ||
		binary.BigEndian.Uint32(keyDown[10:14]) != 1 {
		t.Fatalf("unexpected keyDown bytes: %x", keyDown)
	}

	keyClick, err := EncodeScrcpyKey(protocol.KeyEvent{
		Action:    protocol.KeyActionClick,
		KeyCode:   4, // BACK
		MetaState: 0,
	})
	if err != nil || len(keyClick) != 28 {
		t.Fatalf("EncodeScrcpyKey(CLICK) len=%d err=%v, want 28 nil", len(keyClick), err)
	}
	if keyClick[0] != 0 || keyClick[1] != 0 || binary.BigEndian.Uint32(keyClick[2:6]) != 4 {
		t.Fatalf("click first half not DOWN keycode=4: %x", keyClick[:14])
	}
	if keyClick[14] != 0 || keyClick[15] != 1 || binary.BigEndian.Uint32(keyClick[16:20]) != 4 {
		t.Fatalf("click second half not UP keycode=4: %x", keyClick[14:])
	}

	// 3. Text inject chunking on valid UTF-8 rune boundaries <= 300 bytes
	// 99 * "中" (297 bytes) + "🚀" (4 bytes) = 301 bytes -> must split cleanly at 297 + 4!
	longText := strings.Repeat("中", 99) + "🚀" + "AeroTest"
	textWire := EncodeScrcpyTextInject(longText)
	r := bytes.NewReader(textWire)
	var reconstructed strings.Builder
	chunks := 0
	for r.Len() > 0 {
		msgType, err := r.ReadByte()
		if err != nil {
			t.Fatalf("read text chunk type: %v", err)
		}
		if msgType != 1 {
			t.Fatalf("text chunk type = %d, want 1", msgType)
		}
		var ln uint32
		if err := binary.Read(r, binary.BigEndian, &ln); err != nil {
			t.Fatalf("read text chunk len: %v", err)
		}
		if ln == 0 || ln > 300 {
			t.Fatalf("invalid text chunk len = %d (must be 1..300)", ln)
		}
		part := make([]byte, ln)
		if _, err := io.ReadFull(r, part); err != nil {
			t.Fatalf("read text chunk body: %v", err)
		}
		if !utf8.Valid(part) {
			t.Fatalf("chunk %d split inside multi-byte UTF-8 rune!", chunks)
		}
		reconstructed.Write(part)
		chunks++
	}
	if chunks != 2 {
		t.Fatalf("text chunks = %d, want 2", chunks)
	}
	if reconstructed.String() != longText {
		t.Fatalf("reconstructed text mismatch")
	}

	// 4. SetClipboard with UTF-8 safe truncation <= 262130 bytes
	oversized := strings.Repeat("a", 262129) + "中" // 262129 + 3 = 262132 > 262130 -> must truncate at 262129
	clipPkt := EncodeScrcpySetClipboard(42, true, oversized)
	if clipPkt[0] != 9 {
		t.Fatalf("set_clipboard type = %d, want 9", clipPkt[0])
	}
	if gotSeq := binary.BigEndian.Uint64(clipPkt[1:9]); gotSeq != 42 {
		t.Fatalf("set_clipboard seq = %d, want 42", gotSeq)
	}
	if clipPkt[9] != 1 {
		t.Fatalf("set_clipboard paste = %d, want 1", clipPkt[9])
	}
	clipLen := binary.BigEndian.Uint32(clipPkt[10:14])
	if clipLen != 262129 {
		t.Fatalf("set_clipboard truncated len = %d, want 262129", clipLen)
	}
	if !utf8.Valid(clipPkt[14:]) {
		t.Fatalf("set_clipboard payload is not valid UTF-8")
	}

	// 5. Device commands
	cmdCases := []struct {
		cmd  protocol.DeviceCommandType
		want []byte
	}{
		{protocol.DeviceCmdRotate, []byte{11}},
		{protocol.DeviceCmdScreenPowerOff, []byte{10, 0}},
		{protocol.DeviceCmdScreenPowerOn, []byte{10, 2}},
		{protocol.DeviceCmdExpandNotifications, []byte{5}},
	}
	for _, tc := range cmdCases {
		got, err := EncodeScrcpyDeviceCommand(tc.cmd)
		if err != nil || !bytes.Equal(got, tc.want) {
			t.Fatalf("EncodeScrcpyDeviceCommand(%d) = %v, %v; want %v, nil", tc.cmd, got, err, tc.want)
		}
	}
	if rotCmd := buildFallbackDeviceCmd(protocol.DeviceCmdRotate); !strings.Contains(rotCmd, "user_rotation") || !strings.Contains(rotCmd, "accelerometer_rotation") {
		t.Fatalf("buildFallbackDeviceCmd(Rotate) = %q, want accelerometer_rotation + user_rotation toggle", rotCmd)
	}

	// Volume commands (VolumeUp=24, VolumeDown=25, VolumeMute=164)
	for _, vc := range []struct {
		cmd     protocol.DeviceCommandType
		wantKey uint32
	}{
		{protocol.DeviceCmdVolumeUp, 24},
		{protocol.DeviceCmdVolumeDown, 25},
		{protocol.DeviceCmdVolumeMute, 164},
	} {
		got, err := EncodeScrcpyDeviceCommand(vc.cmd)
		if err != nil || len(got) != 28 || binary.BigEndian.Uint32(got[2:6]) != vc.wantKey || binary.BigEndian.Uint32(got[16:20]) != vc.wantKey {
			t.Fatalf("EncodeScrcpyDeviceCommand(vol=%d) = %x, err=%v; want 28-byte CLICK keycode=%d", vc.cmd, got, err, vc.wantKey)
		}
	}

	// 6. Upstream DeviceMessage decoding (TYPE_CLIPBOARD=0, TYPE_ACK_CLIPBOARD=1, TYPE_UHID_OUTPUT=2)
	var devStream bytes.Buffer
	// Ack clipboard seq=99
	devStream.WriteByte(1)
	_ = binary.Write(&devStream, binary.BigEndian, uint64(99))
	// UHID output id=7, len=3, payload={1,2,3}
	devStream.WriteByte(2)
	_ = binary.Write(&devStream, binary.BigEndian, uint16(7))
	_ = binary.Write(&devStream, binary.BigEndian, uint16(3))
	devStream.Write([]byte{1, 2, 3})
	// Clipboard "hello 真机"
	clipText := "hello 真机"
	devStream.WriteByte(0)
	_ = binary.Write(&devStream, binary.BigEndian, uint32(len(clipText)))
	devStream.WriteString(clipText)

	m1, err := ReadScrcpyDeviceMessage(&devStream)
	if err != nil || m1.Type != DeviceMsgAckClipboard || m1.AckSeq != 99 {
		t.Fatalf("msg1 = %+v, err=%v", m1, err)
	}
	m2, err := ReadScrcpyDeviceMessage(&devStream)
	if err != nil || m2.Type != DeviceMsgUHIDOutput {
		t.Fatalf("msg2 = %+v, err=%v", m2, err)
	}
	m3, err := ReadScrcpyDeviceMessage(&devStream)
	if err != nil || m3.Type != DeviceMsgClipboard || m3.ClipboardText != clipText {
		t.Fatalf("msg3 = %+v, err=%v", m3, err)
	}
}

// memStreamPipe is an in-memory bidirectional StreamPipe for testing Session.
type memStreamPipe struct {
	sessionID string
	upCh      chan []byte // Agent -> Server
	downCh    chan []byte // Server -> Agent
	closeOnce sync.Once
	closedCh  chan struct{}
}

func newMemStreamPipe(sessionID string) *memStreamPipe {
	return &memStreamPipe{
		sessionID: sessionID,
		upCh:      make(chan []byte, 128),
		downCh:    make(chan []byte, 128),
		closedCh:  make(chan struct{}),
	}
}

func (p *memStreamPipe) SessionID() string { return p.sessionID }

func (p *memStreamPipe) SendBinaryFrame(ctx context.Context, frame []byte) error {
	cp := append([]byte(nil), frame...)
	select {
	case <-p.closedCh:
		return io.ErrClosedPipe
	case <-ctx.Done():
		return ctx.Err()
	case p.upCh <- cp:
		return nil
	}
}

func (p *memStreamPipe) RecvBinaryFrame(ctx context.Context) ([]byte, error) {
	select {
	case <-p.closedCh:
		return nil, io.EOF
	case <-ctx.Done():
		return nil, ctx.Err()
	case f := <-p.downCh:
		return f, nil
	}
}

func (p *memStreamPipe) Close() error {
	p.closeOnce.Do(func() {
		close(p.closedCh)
	})
	return nil
}

// mockScrcpyADB simulates ADB PushFile, ForwardLocalAbstract, RemoveForward, and OpenShellStream,
// strictly reproducing Scrcpy v2.7 DesktopConnection.open() dual-socket handshake semantics.
type mockScrcpyADB struct {
	mu              sync.Mutex
	pushedCount     int
	forwards        map[int]net.Listener
	removedPorts    []int
	commands        []string
	cleanupCommands []string
	onLaunch        func(attempt int, cmd string, ln net.Listener, shellServer net.Conn)
}

func newMockScrcpyADB(onLaunch func(attempt int, cmd string, ln net.Listener, shellServer net.Conn)) *mockScrcpyADB {
	return &mockScrcpyADB{
		forwards: make(map[int]net.Listener),
		onLaunch: onLaunch,
	}
}

func (m *mockScrcpyADB) PushFile(ctx context.Context, serial, localPath, remotePath string, perm uint32) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.pushedCount++
	return nil
}

func (m *mockScrcpyADB) ForwardLocalAbstract(ctx context.Context, serial string, localPort int, abstractName string) error {
	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", localPort))
	if err != nil {
		return err
	}
	m.mu.Lock()
	m.forwards[localPort] = ln
	m.mu.Unlock()
	return nil
}

func (m *mockScrcpyADB) RemoveForward(ctx context.Context, serial string, localPort int) error {
	m.mu.Lock()
	ln, ok := m.forwards[localPort]
	if ok {
		delete(m.forwards, localPort)
	}
	m.removedPorts = append(m.removedPorts, localPort)
	m.mu.Unlock()
	if ok && ln != nil {
		_ = ln.Close()
	}
	return nil
}

func (m *mockScrcpyADB) OpenShellStream(ctx context.Context, serial string, cmd string) (net.Conn, error) {
	if strings.Contains(cmd, "pkill -f 'aerotest-scrcpy-server'") {
		m.mu.Lock()
		m.cleanupCommands = append(m.cleanupCommands, cmd)
		m.mu.Unlock()
		clientSide, serverSide := net.Pipe()
		_ = serverSide.Close()
		return clientSide, nil
	}
	m.mu.Lock()
	m.commands = append(m.commands, cmd)
	attempt := len(m.commands)
	var ln net.Listener
	for _, l := range m.forwards {
		ln = l
	}
	m.mu.Unlock()

	clientSide, serverSide := net.Pipe()
	if m.onLaunch != nil {
		go m.onLaunch(attempt, cmd, ln, serverSide)
	}
	return clientSide, nil
}

func writeMockScrcpyFrame(w io.Writer, isConfig, isKeyframe bool, pts uint64, payload []byte) error {
	var hdr [12]byte
	ptsAndFlags := pts &^ ((uint64(1) << 63) | (uint64(1) << 62))
	if isConfig {
		ptsAndFlags |= uint64(1) << 63
	}
	if isKeyframe {
		ptsAndFlags |= uint64(1) << 62
	}
	binary.BigEndian.PutUint64(hdr[0:8], ptsAndFlags)
	binary.BigEndian.PutUint32(hdr[8:12], uint32(len(payload)))
	if _, err := w.Write(hdr[:]); err != nil {
		return err
	}
	_, err := w.Write(payload)
	return err
}

func TestSession_DualSocketNonDeadlockingHandshakeStreamControlAndLiveQuality(t *testing.T) {
	tmpJar := filepath.Join(t.TempDir(), "scrcpy-server.jar")
	if err := os.WriteFile(tmpJar, []byte("mock-jar"), 0o644); err != nil {
		t.Fatal(err)
	}

	ctrlReceived := make(chan []byte, 16)
	var activeForwards atomic.Int32

	mockADB := newMockScrcpyADB(func(attempt int, cmd string, ln net.Listener, shellServer net.Conn) {
		defer shellServer.Close()
		activeForwards.Add(1)
		defer activeForwards.Add(-1)

		if attempt == 1 {
			// Simulate adb forward accepting 1 premature TCP connection with immediate EOF before scrcpy-server binds!
			earlyConn, err := ln.Accept()
			if err != nil {
				return
			}
			_ = earlyConn.Close()
		}

		// Accept videoSocket
		videoConn, err := ln.Accept()
		if err != nil {
			return
		}
		defer videoConn.Close()

		// Scrcpy v2.7 DesktopConnection.open(): send 1 dummy byte ONLY on videoSocket...
		if _, err := videoConn.Write([]byte{0x00}); err != nil {
			return
		}

		// ...and BLOCK in localServerSocket.accept() waiting for controlSocket BEFORE sending 64B device meta!
		controlConn, err := ln.Accept()
		if err != nil {
			return
		}
		defer controlConn.Close()

		// Now write 64B device name + 12B codec meta ('h264', codedW, codedH)
		var devMeta [64]byte
		copy(devMeta[:], "Qin 2 Pro")
		if _, err := videoConn.Write(devMeta[:]); err != nil {
			return
		}

		codedW, codedH := uint32(288), uint32(720)
		if strings.Contains(cmd, "max_size=544") {
			codedW, codedH = 216, 544
		}
		var codecMeta [12]byte
		binary.BigEndian.PutUint32(codecMeta[0:4], 0x68323634) // 'h264'
		binary.BigEndian.PutUint32(codecMeta[4:8], codedW)
		binary.BigEndian.PutUint32(codecMeta[8:12], codedH)
		if _, err := videoConn.Write(codecMeta[:]); err != nil {
			return
		}

		// Emit CONFIG, KEYFRAME, PFRAME
		_ = writeMockScrcpyFrame(videoConn, true, false, 0, []byte{0x00, 0x00, 0x00, 0x01, 0x67, 0x42, 0x00, 0x1e})
		_ = writeMockScrcpyFrame(videoConn, false, true, 16666, []byte{0x00, 0x00, 0x00, 0x01, 0x65, 0x88})
		_ = writeMockScrcpyFrame(videoConn, false, false, 33333, []byte{0x00, 0x00, 0x00, 0x01, 0x41, 0x9a})

		if attempt == 1 {
			// Also emit an upstream device clipboard message on controlSocket
			clip := "copied-from-phone"
			var clipHdr [5]byte
			clipHdr[0] = 0 // TYPE_CLIPBOARD
			binary.BigEndian.PutUint32(clipHdr[1:5], uint32(len(clip)))
			_, _ = controlConn.Write(append(clipHdr[:], []byte(clip)...))
		}

		// Read downstream control bytes until socket closes
		buf := make([]byte, 256)
		for {
			n, readErr := controlConn.Read(buf)
			if n > 0 {
				cp := make([]byte, n)
				copy(cp, buf[:n])
				ctrlReceived <- cp
			}
			if readErr != nil {
				return
			}
		}
	})

	pipe := newMemStreamPipe("ses_test_1")
	sess, err := StartSession(context.Background(), SessionConfig{
		SessionID:         "ses_test_1",
		Serial:            "Qin2Pro1911000823",
		SDKInt:            28,
		PhysicalWidth:     576,
		PhysicalHeight:    1440,
		Quality:           protocol.QualityConfig{MaxSize: 720, BitRate: 3_000_000, MaxFPS: 60},
		ADB:               mockADB,
		Pipe:              pipe,
		ServerJarPath:     tmpJar,
		DialRetryInterval: 5 * time.Millisecond,
		HandshakeTimeout:  2 * time.Second,
		FirstFrameWait:    100 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("StartSession() error: %v", err)
	}
	defer sess.Stop()

	readNextUpstream := func() (protocol.FrameHeader, []byte) {
		t.Helper()
		select {
		case raw := <-pipe.upCh:
			hdr, pl, err := protocol.DecodeFrame(raw)
			if err != nil {
				t.Fatalf("DecodeFrame: %v", err)
			}
			return hdr, pl
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for upstream frame")
			return protocol.FrameHeader{}, nil
		}
	}

	// Collect initial frames (SCREEN_META, VIDEO_CONFIG, VIDEO_KEYFRAME, VIDEO_PFRAME, CLIPBOARD_EVENT)
	var gotMeta *protocol.ScreenMeta
	var gotConfig, gotKey, gotPFrame bool
	var gotClip string
	for i := 0; i < 5; i++ {
		hdr, pl := readNextUpstream()
		switch hdr.Type {
		case protocol.FrameScreenMeta:
			m, err := protocol.DecodeScreenMeta(hdr, pl)
			if err != nil {
				t.Fatal(err)
			}
			gotMeta = &m
		case protocol.FrameVideoConfig:
			gotConfig = true
		case protocol.FrameVideoKeyframe:
			if hdr.Flags != 1 || hdr.TimestampUs != 16666 {
				t.Fatalf("keyframe hdr = %+v", hdr)
			}
			gotKey = true
		case protocol.FrameVideoPFrame:
			if hdr.Flags != 0 || hdr.TimestampUs != 33333 {
				t.Fatalf("pframe hdr = %+v", hdr)
			}
			gotPFrame = true
		case protocol.FrameClipboardEvent:
			gotClip, _ = protocol.DecodeClipboardEvent(hdr, pl)
		}
	}
	if gotMeta == nil || gotMeta.CodedWidth != 288 || gotMeta.CodedHeight != 720 || gotMeta.PhysicalWidth != 576 || gotMeta.PhysicalHeight != 1440 {
		t.Fatalf("unexpected SCREEN_META: %+v", gotMeta)
	}
	if !gotConfig || !gotKey || !gotPFrame || gotClip != "copied-from-phone" {
		t.Fatalf("missing initial upstream frames: config=%v key=%v p=%v clip=%q", gotConfig, gotKey, gotPFrame, gotClip)
	}

	// Send PING -> expect PONG echoing exact timestamp
	pipe.downCh <- protocol.EncodePingFrame(123456789)
	pongHdr, _ := readNextUpstream()
	if pongHdr.Type != protocol.FramePong || pongHdr.TimestampUs != 123456789 {
		t.Fatalf("unexpected PONG frame: %+v", pongHdr)
	}

	// Send KEY_EVENT (CLICK HOME=3) -> expect 28-byte Scrcpy DOWN+UP on controlConn
	pipe.downCh <- protocol.EncodeKeyFrame(100, protocol.KeyEvent{
		Action:  protocol.KeyActionClick,
		KeyCode: 3,
	})
	select {
	case rawCtrl := <-ctrlReceived:
		if len(rawCtrl) != 28 || rawCtrl[1] != 0 || rawCtrl[15] != 1 {
			t.Fatalf("unexpected Scrcpy control bytes for KeyActionClick: %x", rawCtrl)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for control bytes")
	}

	// Send live FrameSetQuality (544p) -> Session must restart Scrcpy process while keeping StreamPipe alive!
	pipe.downCh <- protocol.EncodeSetQualityFrame(200, protocol.QualityConfig{
		MaxSize: 544,
		BitRate: 1_500_000,
		MaxFPS:  30,
	})

	var newMeta *protocol.ScreenMeta
	deadline := time.After(2 * time.Second)
	for newMeta == nil {
		select {
		case raw := <-pipe.upCh:
			hdr, pl, err := protocol.DecodeFrame(raw)
			if err == nil && hdr.Type == protocol.FrameScreenMeta {
				m, _ := protocol.DecodeScreenMeta(hdr, pl)
				if m.CodedHeight == 544 {
					newMeta = &m
				}
			}
		case <-deadline:
			t.Fatal("timed out waiting for 544p SCREEN_META after FrameSetQuality")
		}
	}

	// Clean Stop must remove all forwards
	if err := sess.Stop(); err != nil {
		t.Fatalf("sess.Stop() error: %v", err)
	}
	mockADB.mu.Lock()
	remainingForwards := len(mockADB.forwards)
	removedCount := len(mockADB.removedPorts)
	mockADB.mu.Unlock()
	if remainingForwards != 0 || removedCount < 2 {
		t.Fatalf("forwards remaining=%d removed=%d, want 0 and >=2", remainingForwards, removedCount)
	}
}

func TestSession_ThreeLevelEncoderFallback(t *testing.T) {
	tmpJar := filepath.Join(t.TempDir(), "scrcpy-server.jar")
	if err := os.WriteFile(tmpJar, []byte("mock-jar"), 0o644); err != nil {
		t.Fatal(err)
	}

	mockADB := newMockScrcpyADB(func(attempt int, cmd string, ln net.Listener, shellServer net.Conn) {
		defer shellServer.Close()

		switch attempt {
		case 1:
			// Level 1 (with video_codec_options=i-frame-interval=2,profile=1):
			// Simulate Spreadtrum OMX crashing right AFTER writing 12B codecMeta when MediaCodec.configure() rejects profile=1!
			vConn, err := ln.Accept()
			if err != nil {
				return
			}
			_, _ = vConn.Write([]byte{0x00})
			cConn, err := ln.Accept()
			if err != nil {
				_ = vConn.Close()
				return
			}
			var devMeta [64]byte
			copy(devMeta[:], "Spreadtrum")
			_, _ = vConn.Write(devMeta[:])
			var codecMeta [12]byte
			binary.BigEndian.PutUint32(codecMeta[0:4], 0x68323634)
			binary.BigEndian.PutUint32(codecMeta[4:8], 576)
			binary.BigEndian.PutUint32(codecMeta[8:12], 1440)
			_, _ = vConn.Write(codecMeta[:])
			_, _ = shellServer.Write([]byte("ERROR: MediaCodec configure failed: CodecException profile=1\n"))
			_ = vConn.Close()
			_ = cConn.Close()
		case 2:
			// Level 2 (hardware encoder without video_codec_options):
			// Simulate Scrcpy signaling stream configuration error codecID=0!
			vConn, err := ln.Accept()
			if err != nil {
				return
			}
			_, _ = vConn.Write([]byte{0x00})
			cConn, err := ln.Accept()
			if err != nil {
				_ = vConn.Close()
				return
			}
			var devMeta [64]byte
			_, _ = vConn.Write(devMeta[:])
			var codecMeta [12]byte
			binary.BigEndian.PutUint32(codecMeta[0:4], 0) // error sentinel
			_, _ = vConn.Write(codecMeta[:])
			_ = vConn.Close()
			_ = cConn.Close()
		case 3:
			// Level 3 (OMX.google.h264.encoder) fails on Android 10+ (SDK 29)
			_, _ = shellServer.Write([]byte("ERROR: Encoder OMX.google.h264.encoder not found\n"))
			_ = ln.Close()
		case 4:
			// Level 3b (c2.android.avc.encoder on SDK >= 29) succeeds!
			vConn, err := ln.Accept()
			if err != nil {
				return
			}
			defer vConn.Close()
			_, _ = vConn.Write([]byte{0x00})
			cConn, err := ln.Accept()
			if err != nil {
				return
			}
			defer cConn.Close()
			var devMeta [64]byte
			copy(devMeta[:], "Android10Device")
			_, _ = vConn.Write(devMeta[:])
			var codecMeta [12]byte
			binary.BigEndian.PutUint32(codecMeta[0:4], 0x68323634)
			binary.BigEndian.PutUint32(codecMeta[4:8], 360)
			binary.BigEndian.PutUint32(codecMeta[8:12], 720)
			_, _ = vConn.Write(codecMeta[:])
			_ = writeMockScrcpyFrame(vConn, true, false, 0, []byte{0x00, 0x00, 0x00, 0x01, 0x67, 0x42, 0x00, 0x1e})
			_, _ = io.Copy(io.Discard, cConn)
		}
	})

	pipe := newMemStreamPipe("ses_fallback")
	sess, err := StartSession(context.Background(), SessionConfig{
		SessionID:         "ses_fallback",
		Serial:            "FallbackPhone",
		SDKInt:            29,
		PhysicalWidth:     1080,
		PhysicalHeight:    2160,
		Quality:           protocol.QualityConfig{MaxSize: 1080, BitRate: 4_000_000, MaxFPS: 60},
		ADB:               mockADB,
		Pipe:              pipe,
		ServerJarPath:     tmpJar,
		DialRetryInterval: 5 * time.Millisecond,
		HandshakeTimeout:  500 * time.Millisecond,
		FirstFrameWait:    80 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("StartSession() 3-level fallback failed: %v", err)
	}
	defer sess.Stop()

	mockADB.mu.Lock()
	cmds := append([]string(nil), mockADB.commands...)
	mockADB.mu.Unlock()
	if len(cmds) != 4 {
		t.Fatalf("expected 4 launch attempts, got %d: %v", len(cmds), cmds)
	}
	if !strings.Contains(cmds[0], "max_size=1072") || !strings.Contains(cmds[0], "video_codec_options=i-frame-interval=2,profile=1") {
		t.Fatalf("attempt 1 cmd unexpected: %s", cmds[0])
	}
	if strings.Contains(cmds[1], "video_codec_options=") || strings.Contains(cmds[1], "video_encoder=") {
		t.Fatalf("attempt 2 cmd should have no codec_options or explicit encoder: %s", cmds[1])
	}
	if !strings.Contains(cmds[2], "video_encoder=OMX.google.h264.encoder") || !strings.Contains(cmds[2], "max_size=720") {
		t.Fatalf("attempt 3 cmd unexpected: %s", cmds[2])
	}
	if !strings.Contains(cmds[3], "video_encoder=c2.android.avc.encoder") || !strings.Contains(cmds[3], "max_size=720") {
		t.Fatalf("attempt 4 cmd unexpected: %s", cmds[3])
	}

	// Verify NO bogus 576x1440 SCREEN_META leaked from failed Level 1; first frame must be 360x720 SCREEN_META!
	raw := <-pipe.upCh
	hdr, pl, err := protocol.DecodeFrame(raw)
	if err != nil || hdr.Type != protocol.FrameScreenMeta {
		t.Fatalf("expected SCREEN_META first frame, got hdr=%+v err=%v", hdr, err)
	}
	meta, _ := protocol.DecodeScreenMeta(hdr, pl)
	if meta.CodedWidth != 360 || meta.CodedHeight != 720 {
		t.Fatalf("SCREEN_META = %+v, want 360x720 from Level 3b", meta)
	}
}

func TestSession_FluentFallbackCapAndStopCancelsInFlightQualityUpdate(t *testing.T) {
	specs544 := buildEncoderFallbackSpecs(protocol.QualityConfig{MaxSize: 544, BitRate: 1_500_000, MaxFPS: 30}, 29)
	for _, sp := range specs544 {
		if sp.MaxSize != 544 {
			t.Fatalf("544p spec %s got MaxSize=%d, want 544", sp.Name, sp.MaxSize)
		}
	}
	specs1080 := buildEncoderFallbackSpecs(protocol.QualityConfig{MaxSize: 1088, BitRate: 6_000_000, MaxFPS: 60}, 29)
	for _, sp := range specs1080 {
		if strings.HasPrefix(sp.Name, "level3") && sp.MaxSize != 720 {
			t.Fatalf("1088p SW spec %s got MaxSize=%d, want 720", sp.Name, sp.MaxSize)
		}
	}

	tmpJar := filepath.Join(t.TempDir(), "scrcpy-server.jar")
	if err := os.WriteFile(tmpJar, []byte("mock-jar"), 0o644); err != nil {
		t.Fatal(err)
	}

	qualityAttemptStarted := make(chan struct{})
	mockADB := newMockScrcpyADB(func(attempt int, cmd string, ln net.Listener, shellServer net.Conn) {
		defer shellServer.Close()
		if attempt == 1 {
			vConn, err := ln.Accept()
			if err != nil {
				return
			}
			defer vConn.Close()
			_, _ = vConn.Write([]byte{0x00})
			cConn, err := ln.Accept()
			if err != nil {
				return
			}
			defer cConn.Close()
			var devMeta [64]byte
			_, _ = vConn.Write(devMeta[:])
			var codecMeta [12]byte
			binary.BigEndian.PutUint32(codecMeta[0:4], 0x68323634)
			binary.BigEndian.PutUint32(codecMeta[4:8], 288)
			binary.BigEndian.PutUint32(codecMeta[8:12], 720)
			_, _ = vConn.Write(codecMeta[:])
			_ = writeMockScrcpyFrame(vConn, true, false, 0, []byte{0x00, 0x00, 0x00, 0x01, 0x67, 0x42, 0x00, 0x1e})
			_, _ = io.Copy(io.Discard, cConn)
			return
		}
		// Second attempt (UpdateQuality): stall accepting socket so Stop() must cancel in-flight dial/retry immediately!
		close(qualityAttemptStarted)
		time.Sleep(5 * time.Second)
	})

	pipe := newMemStreamPipe("ses_cancel_qual")
	sess, err := StartSession(context.Background(), SessionConfig{
		SessionID:         "ses_cancel_qual",
		Serial:            "CancelQualPhone",
		SDKInt:            29,
		PhysicalWidth:     576,
		PhysicalHeight:    1440,
		Quality:           protocol.QualityConfig{MaxSize: 720, BitRate: 3_000_000, MaxFPS: 60},
		ADB:               mockADB,
		Pipe:              pipe,
		ServerJarPath:     tmpJar,
		DialRetryInterval: 20 * time.Millisecond,
		HandshakeTimeout:  5 * time.Second,
		FirstFrameWait:    50 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("StartSession failed: %v", err)
	}

	updateErrCh := make(chan error, 1)
	go func() {
		// Pass a long external context (10s) to verify s.ctx cancellation aborts UpdateQuality immediately.
		longCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		updateErrCh <- sess.UpdateQuality(longCtx, protocol.QualityConfig{MaxSize: 544, BitRate: 1_500_000, MaxFPS: 30})
	}()

	<-qualityAttemptStarted
	stopStart := time.Now()
	if err := sess.Stop(); err != nil {
		t.Fatalf("Stop() error: %v", err)
	}
	if elapsed := time.Since(stopStart); elapsed > time.Second {
		t.Fatalf("Stop() took %v during in-flight UpdateQuality, expected immediate cancellation", elapsed)
	}
	if err := <-updateErrCh; err == nil {
		t.Fatal("expected in-flight UpdateQuality to return cancellation error on Stop()")
	}
}

type mockDirectServiceADB struct {
	mu            sync.Mutex
	forwardCalls  int
	removeCalls   int
	dialCount     int
	abstractNames []string
}

func (m *mockDirectServiceADB) PushFile(ctx context.Context, serial, localPath, remotePath string, perm uint32) error {
	return nil
}

func (m *mockDirectServiceADB) ForwardLocalAbstract(ctx context.Context, serial string, localPort int, abstractName string) error {
	m.mu.Lock()
	m.forwardCalls++
	m.mu.Unlock()
	return fmt.Errorf("ForwardLocalAbstract should never be called when DeviceServiceDialer is implemented")
}

func (m *mockDirectServiceADB) RemoveForward(ctx context.Context, serial string, localPort int) error {
	m.mu.Lock()
	m.removeCalls++
	m.mu.Unlock()
	return fmt.Errorf("RemoveForward should never be called when DeviceServiceDialer is implemented")
}

func (m *mockDirectServiceADB) OpenShellStream(ctx context.Context, serial string, cmd string) (net.Conn, error) {
	c1, c2 := net.Pipe()
	go func() {
		<-ctx.Done()
		_ = c2.Close()
	}()
	return c1, nil
}

func (m *mockDirectServiceADB) DialDeviceService(ctx context.Context, serial string, service string) (net.Conn, error) {
	m.mu.Lock()
	m.dialCount++
	attempt := m.dialCount
	m.abstractNames = append(m.abstractNames, service)
	m.mu.Unlock()

	if !strings.HasPrefix(service, "localabstract:scrcpy_") {
		return nil, fmt.Errorf("unexpected service %q", service)
	}

	// Simulate first dial failing with ECONNREFUSED before scrcpy-server binds localabstract.
	if attempt == 1 {
		return nil, fmt.Errorf("adb %q failed: connection refused", service)
	}

	clientSide, serverSide := net.Pipe()
	go func() {
		defer serverSide.Close()
		if attempt == 2 {
			// Video socket: send 1 dummy byte 0x00, wait for control socket dial (attempt == 3)
			_, _ = serverSide.Write([]byte{0x00})
			var devMeta [64]byte
			copy(devMeta[:], "DockerCrossContainerPhone")
			_, _ = serverSide.Write(devMeta[:])
			var codecMeta [12]byte
			binary.BigEndian.PutUint32(codecMeta[0:4], 0x68323634)
			binary.BigEndian.PutUint32(codecMeta[4:8], 576)
			binary.BigEndian.PutUint32(codecMeta[8:12], 1440)
			_, _ = serverSide.Write(codecMeta[:])
			_ = writeMockScrcpyFrame(serverSide, true, false, 0, []byte{0x00, 0x00, 0x00, 0x01, 0x67, 0x42, 0x00, 0x1e})
			_ = writeMockScrcpyFrame(serverSide, false, true, 16666, []byte{0x00, 0x00, 0x00, 0x01, 0x65, 0x88})
			<-ctx.Done()
			return
		}
		// Control socket: drain downstream bytes until ctx canceled
		_, _ = io.Copy(io.Discard, serverSide)
	}()
	return clientSide, nil
}

func TestSession_DirectDeviceServiceDialer_NoPortForward(t *testing.T) {
	tmpJar := filepath.Join(t.TempDir(), "scrcpy-server.jar")
	if err := os.WriteFile(tmpJar, []byte("mock-jar"), 0o644); err != nil {
		t.Fatal(err)
	}

	directADB := &mockDirectServiceADB{}
	pipe := newMemStreamPipe("ses_direct_localabstract")

	// Use a short-lived startup context to verify videoConn/controlConn outlive StartSession's parentCtx!
	startCtx, cancelStart := context.WithTimeout(context.Background(), 2*time.Second)
	sess, err := StartSession(startCtx, SessionConfig{
		SessionID:         "ses_direct_localabstract",
		Serial:            "CrossContainerPhone",
		SDKInt:            29,
		PhysicalWidth:     576,
		PhysicalHeight:    1440,
		Quality:           protocol.QualityConfig{MaxSize: 720, BitRate: 3_000_000, MaxFPS: 60},
		ADB:               directADB,
		Pipe:              pipe,
		ServerJarPath:     tmpJar,
		DialRetryInterval: 10 * time.Millisecond,
		HandshakeTimeout:  2 * time.Second,
		FirstFrameWait:    100 * time.Millisecond,
	})
	cancelStart()
	if err != nil {
		t.Fatalf("StartSession via DeviceServiceDialer failed: %v", err)
	}

	// Verify SCREEN_META + VIDEO_CONFIG + VIDEO_KEYFRAME arrive cleanly even after startCtx is canceled
	for i := 0; i < 3; i++ {
		select {
		case raw := <-pipe.upCh:
			if _, _, decErr := protocol.DecodeFrame(raw); decErr != nil {
				t.Fatalf("DecodeFrame failed: %v", decErr)
			}
		case <-time.After(time.Second):
			t.Fatalf("timed out waiting for frame %d over direct localabstract", i)
		}
	}

	if err := sess.Stop(); err != nil {
		t.Fatalf("Stop() failed: %v", err)
	}

	directADB.mu.Lock()
	defer directADB.mu.Unlock()
	if directADB.forwardCalls != 0 || directADB.removeCalls != 0 {
		t.Fatalf("expected zero forward/remove calls, got forward=%d remove=%d", directADB.forwardCalls, directADB.removeCalls)
	}
	if directADB.dialCount != 3 {
		t.Fatalf("expected 3 DialDeviceService calls (1 retry + video + control), got %d", directADB.dialCount)
	}
}

func TestSession_RealHardware_Qin2ProStream(t *testing.T) {
	const qinSerial = "Qin2Pro1911000823"

	probeConn, err := net.DialTimeout("tcp", adb.DefaultServerAddr, 300*time.Millisecond)
	if err != nil {
		t.Skipf("local ADB server %s not running: %v", adb.DefaultServerAddr, err)
	}
	_ = probeConn.Close()

	depsMgr := deps.NewManager()
	adbClient := adb.NewClientWithConfig(adb.Config{
		Addr: adb.DefaultServerAddr,
		Deps: depsMgr,
	})

	devices, err := adbClient.ListDevices(context.Background())
	if err != nil || devices[qinSerial] != "device" {
		t.Skipf("%s not attached in 'device' state (devices=%v, err=%v)", qinSerial, devices, err)
	}

	snap, err := adbClient.InspectDevice(context.Background(), qinSerial)
	if err != nil {
		t.Fatalf("InspectDevice(%s) failed: %v", qinSerial, err)
	}

	pipe := newMemStreamPipe("ses_real_qin2pro")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	sess, err := StartSession(ctx, SessionConfig{
		SessionID:      "ses_real_qin2pro",
		Serial:         qinSerial,
		SDKInt:         snap.SDKInt,
		PhysicalWidth:  uint16(snap.Width),
		PhysicalHeight: uint16(snap.Height),
		Quality:        protocol.ResolveQualityPreset(protocol.QualityHD),
		ADB:            adbClient,
		Deps:           depsMgr,
		Pipe:           pipe,
	})
	if err != nil {
		t.Fatalf("StartSession on real Qin 2 Pro failed: %v", err)
	}

	// Send KEYCODE_WAKEUP (224) + PING so even if the phone screen is asleep it wakes up and emits IDR frames
	pipe.downCh <- protocol.EncodeKeyFrame(uint64(time.Now().UnixMicro()), protocol.KeyEvent{
		Action:  protocol.KeyActionClick,
		KeyCode: 224, // KEYCODE_WAKEUP
	})
	pipe.downCh <- protocol.EncodePingFrame(777888999)

	var (
		gotScreenMeta *protocol.ScreenMeta
		configBytes   int
		keyframeBytes int
		pframeCount   int
		gotPong       bool
	)

	collectDeadline := time.After(4 * time.Second)
	for gotScreenMeta == nil || configBytes == 0 || keyframeBytes == 0 || !gotPong {
		select {
		case raw := <-pipe.upCh:
			hdr, pl, decErr := protocol.DecodeFrame(raw)
			if decErr != nil {
				t.Fatalf("DecodeFrame from real Qin 2 Pro: %v", decErr)
			}
			switch hdr.Type {
			case protocol.FrameScreenMeta:
				m, err := protocol.DecodeScreenMeta(hdr, pl)
				if err != nil {
					t.Fatal(err)
				}
				gotScreenMeta = &m
			case protocol.FrameVideoConfig:
				if !bytes.Contains(pl, []byte{0x00, 0x00, 0x00, 0x01}) && !bytes.Contains(pl, []byte{0x00, 0x00, 0x01}) {
					t.Fatalf("VIDEO_CONFIG payload missing Annex-B start code (%d bytes)", len(pl))
				}
				spsW, spsH, ok := ParseH264SPSDimensions(pl)
				if !ok || spsW == 0 || spsH == 0 {
					t.Fatalf("ParseH264SPSDimensions failed on real Qin 2 Pro SPS/PPS (%x)", pl)
				}
				t.Logf("Parsed real Qin 2 Pro H.264 SPS dimensions: %dx%d", spsW, spsH)
				configBytes = len(pl)
			case protocol.FrameVideoKeyframe:
				keyframeBytes = len(pl)
			case protocol.FrameVideoPFrame:
				pframeCount++
			case protocol.FramePong:
				if hdr.TimestampUs == 777888999 {
					gotPong = true
				}
			}
		case <-collectDeadline:
			_ = sess.Stop()
			t.Fatalf("timed out waiting for real H.264 stream on Qin 2 Pro (meta=%+v config=%dB keyframe=%dB pong=%v)",
				gotScreenMeta, configBytes, keyframeBytes, gotPong)
		}
	}

	t.Logf("Real Qin 2 Pro Scrcpy v2.7 H.264 stream OK: ScreenMeta=%+v, SPS/PPS=%dB, IDR Keyframe=%dB, PFrames=%d, Level=%s",
		*gotScreenMeta, configBytes, keyframeBytes, pframeCount, sess.EncoderDesc())

	if err := sess.Stop(); err != nil {
		t.Fatalf("sess.Stop() on Qin 2 Pro failed: %v", err)
	}

	// Give Android app_process up to 500ms to exit on socket EOF and verify zero residual scrcpy process!
	var lastPS string
	clean := false
	for i := 0; i < 10; i++ {
		psOut, psErr := adbClient.ShellCommand(context.Background(), qinSerial, "ps -A 2>/dev/null || ps")
		if psErr != nil {
			t.Fatalf("check ps on Qin 2 Pro: %v", psErr)
		}
		lastPS = psOut
		if !strings.Contains(strings.ToLower(psOut), "scrcpy") {
			clean = true
			break
		}
		time.Sleep(80 * time.Millisecond)
	}
	if !clean {
		// Check cmdline of app_process if ps truncated process name
		t.Fatalf("residual scrcpy process detected on Qin 2 Pro after Stop():\n%s", lastPS)
	}
}

func makeLegacyScreencapPNG(t *testing.T, w, h int, injectCRLF bool) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, color.RGBA{R: 30, G: 160, B: 90, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	out := buf.Bytes()
	if injectCRLF {
		out = bytes.ReplaceAll(out, []byte("\n"), []byte("\r\n"))
	}
	return out
}

func TestSession_Level4LegacyScreencapFallback_KitKatNoEncoderAndBrokenADBFailure(t *testing.T) {
	tmpJar := filepath.Join(t.TempDir(), "scrcpy-server.jar")
	if err := os.WriteFile(tmpJar, []byte("mock-jar"), 0o644); err != nil {
		t.Fatal(err)
	}

	crlfPNG := makeLegacyScreencapPNG(t, 480, 800, true)

	// Case A: Android 4.4 KitKat (SDKInt = 19 < 21) -> immediately enters Level 4 screencap JPEG mode + shell input fallback!
	kitkatADB := newMockScrcpyADB(func(_ int, cmd string, _ net.Listener, shellServer net.Conn) {
		defer shellServer.Close()
		if cmd == "screencap -p" {
			_, _ = shellServer.Write(crlfPNG)
		}
	})
	pipeA := newMemStreamPipe("ses_kitkat")
	sessA, err := StartSession(context.Background(), SessionConfig{
		SessionID:      "ses_kitkat",
		Serial:         "KitKat44CarHeadUnit",
		SDKInt:         19,
		PhysicalWidth:  480,
		PhysicalHeight: 800,
		ADB:            kitkatADB,
		Pipe:           pipeA,
		ServerJarPath:  tmpJar,
	})
	if err != nil {
		t.Fatalf("StartSession(SDKInt=19 Level 4) failed: %v", err)
	}
	defer sessA.Stop()

	if sessA.EncoderDesc() != legacyScreencapDesc || !sessA.IsTouchFallback() {
		t.Fatalf("expected %s & touchFallback=true, got desc=%q fallback=%v", legacyScreencapDesc, sessA.EncoderDesc(), sessA.IsTouchFallback())
	}

	// Verify 0x04 FrameScreenMeta + 0x07 FrameVideoJPEG (re-encoded JPEG quality 75 from CRLF PNG!)
	rawMeta := <-pipeA.upCh
	hMeta, plMeta, err := protocol.DecodeFrame(rawMeta)
	if err != nil || hMeta.Type != protocol.FrameScreenMeta {
		t.Fatalf("expected FrameScreenMeta, got hdr=%+v err=%v", hMeta, err)
	}
	meta, _ := protocol.DecodeScreenMeta(hMeta, plMeta)
	if meta.CodedWidth != 480 || meta.CodedHeight != 800 {
		t.Fatalf("unexpected KitKat ScreenMeta: %+v", meta)
	}

	rawJPEG := <-pipeA.upCh
	hJPEG, plJPEG, err := protocol.DecodeFrame(rawJPEG)
	if err != nil || hJPEG.Type != protocol.FrameVideoJPEG {
		t.Fatalf("expected FrameVideoJPEG (0x07), got hdr=%+v err=%v", hJPEG, err)
	}
	jCfg, err := jpeg.DecodeConfig(bytes.NewReader(plJPEG))
	if err != nil || jCfg.Width != 480 || jCfg.Height != 800 {
		t.Fatalf("decoded Level 4 JPEG config = %+v, err=%v", jCfg, err)
	}

	// Send downstream Touch tap, Scroll, Key, Text, VolumeUp -> verify adb shell input commands!
	pipeA.downCh <- protocol.EncodeTouchFrame(100, protocol.TouchEvent{
		Action: protocol.TouchActionDown, X: 120, Y: 200, ScreenWidth: 240, ScreenHeight: 400,
	})
	pipeA.downCh <- protocol.EncodeTouchFrame(120, protocol.TouchEvent{
		Action: protocol.TouchActionUp, X: 120, Y: 200, ScreenWidth: 240, ScreenHeight: 400,
	})
	pipeA.downCh <- protocol.EncodeScrollFrame(200, protocol.ScrollEvent{
		X: 120, Y: 200, ScreenWidth: 240, ScreenHeight: 400, HScroll: 0, VScroll: -15,
	})
	pipeA.downCh <- protocol.EncodeKeyFrame(300, protocol.KeyEvent{
		Action: protocol.KeyActionClick, KeyCode: 4,
	})
	pipeA.downCh <- protocol.EncodeTextInjectFrame(400, "hi kitkat")
	pipeA.downCh <- protocol.EncodeDeviceCommandFrame(500, protocol.DeviceCmdVolumeUp)

	waitCommands := func(m *mockScrcpyADB, wants []string) {
		t.Helper()
		dl := time.Now().Add(2 * time.Second)
		for time.Now().Before(dl) {
			m.mu.Lock()
			joined := strings.Join(m.commands, "\n")
			m.mu.Unlock()
			okAll := true
			for _, w := range wants {
				if !strings.Contains(joined, w) {
					okAll = false
					break
				}
			}
			if okAll {
				return
			}
			time.Sleep(15 * time.Millisecond)
		}
		m.mu.Lock()
		joined := strings.Join(m.commands, "\n")
		m.mu.Unlock()
		t.Fatalf("missing expected shell input commands %v in:\n%s", wants, joined)
	}

	waitCommands(kitkatADB, []string{
		"input tap 240 400",
		"input swipe 240 400 240 250 180",
		"input keyevent 4",
		"input text 'hi%skitkat'",
		"input keyevent 24",
	})

	// Case B: SDKInt = 23 device where ALL H.264 encoder levels crash -> automatically recovers via Level 4 screencap!
	noH264ADB := newMockScrcpyADB(func(_ int, cmd string, ln net.Listener, shellServer net.Conn) {
		defer shellServer.Close()
		if cmd == "screencap -p" {
			_, _ = shellServer.Write(crlfPNG)
			return
		}
		_, _ = shellServer.Write([]byte("ERROR: No H.264 hardware or software MediaCodec available\n"))
		if ln != nil {
			_ = ln.Close()
		}
	})
	pipeB := newMemStreamPipe("ses_noh264")
	sessB, err := StartSession(context.Background(), SessionConfig{
		SessionID:         "ses_noh264",
		Serial:            "SetTopBoxNoCodec",
		SDKInt:            23,
		PhysicalWidth:     480,
		PhysicalHeight:    800,
		ADB:               noH264ADB,
		Pipe:              pipeB,
		ServerJarPath:     tmpJar,
		DialRetryInterval: 5 * time.Millisecond,
		HandshakeTimeout:  250 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("StartSession(all H.264 failed -> Level 4 fallback) failed: %v", err)
	}
	defer sessB.Stop()
	if sessB.EncoderDesc() != legacyScreencapDesc || !sessB.IsTouchFallback() {
		t.Fatalf("expected Level 4 fallback after all H.264 levels failed, got desc=%q", sessB.EncoderDesc())
	}

	// Case C: Completely broken/unreachable ADB where BOTH H.264 AND screencap -p fail -> StartSession MUST return an error!
	deadADB := newMockScrcpyADB(func(_ int, _ string, ln net.Listener, shellServer net.Conn) {
		_ = shellServer.Close()
		if ln != nil {
			_ = ln.Close()
		}
	})
	pipeC := newMemStreamPipe("ses_dead_adb")
	if deadSess, deadErr := StartSession(context.Background(), SessionConfig{
		SessionID:         "ses_dead_adb",
		Serial:            "BrokenPhone",
		SDKInt:            28,
		ADB:               deadADB,
		Pipe:              pipeC,
		ServerJarPath:     tmpJar,
		DialRetryInterval: 5 * time.Millisecond,
		HandshakeTimeout:  200 * time.Millisecond,
	}); deadErr == nil {
		_ = deadSess.Stop()
		t.Fatal("expected StartSession to fail when ADB returns zero valid H.264 or screencap data")
	}
}

func TestSession_ChineseROMSecurityExceptionTouchSelfHealing(t *testing.T) {
	tmpJar := filepath.Join(t.TempDir(), "scrcpy-server.jar")
	if err := os.WriteFile(tmpJar, []byte("mock-jar"), 0o644); err != nil {
		t.Fatal(err)
	}

	ctrlPackets := make(chan []byte, 16)
	mockADB := newMockScrcpyADB(func(_ int, cmd string, ln net.Listener, shellServer net.Conn) {
		defer shellServer.Close()
		if !strings.Contains(cmd, "com.genymobile.scrcpy.Server") {
			// Fallback `input ...` shell commands exit cleanly
			return
		}

		videoConn, err := ln.Accept()
		if err != nil {
			return
		}
		defer videoConn.Close()
		_, _ = videoConn.Write([]byte{0x00})

		controlConn, err := ln.Accept()
		if err != nil {
			return
		}
		defer controlConn.Close()

		var devMeta [64]byte
		copy(devMeta[:], "Xiaomi 14 HyperOS")
		_, _ = videoConn.Write(devMeta[:])

		var codecMeta [12]byte
		binary.BigEndian.PutUint32(codecMeta[0:4], 0x68323634)
		binary.BigEndian.PutUint32(codecMeta[4:8], 540)
		binary.BigEndian.PutUint32(codecMeta[8:12], 1200)
		_, _ = videoConn.Write(codecMeta[:])
		_ = writeMockScrcpyFrame(videoConn, true, false, 0, []byte{0x00, 0x00, 0x00, 0x01, 0x67, 0x42, 0x00, 0x1e})

		// When first control packet arrives on MIUI/HyperOS without USB debugging (Security settings),
		// emit fragmented java.lang.SecurityException: ... INJECT_EVENTS ... on shellServer!
		first := true
		buf := make([]byte, 512)
		for {
			n, rErr := controlConn.Read(buf)
			if n > 0 {
				cp := make([]byte, n)
				copy(cp, buf[:n])
				ctrlPackets <- cp
				if first {
					first = false
					_, _ = shellServer.Write([]byte("[server] ERROR: java.lang.Secur"))
					time.Sleep(5 * time.Millisecond)
					_, _ = shellServer.Write([]byte("ityException: Injecting to another application requires INJECT_EVENTS permission\n"))
				}
			}
			if rErr != nil {
				return
			}
		}
	})

	var fallbackCalls atomic.Int32
	pipe := newMemStreamPipe("ses_miui_heal")
	sess, err := StartSession(context.Background(), SessionConfig{
		SessionID:         "ses_miui_heal",
		Serial:            "Xiaomi14HyperOS",
		SDKInt:            34,
		PhysicalWidth:     1080,
		PhysicalHeight:    2400,
		ADB:               mockADB,
		Pipe:              pipe,
		ServerJarPath:     tmpJar,
		OnTouchFallback:   func() { fallbackCalls.Add(1) },
		DialRetryInterval: 5 * time.Millisecond,
		HandshakeTimeout:  time.Second,
		FirstFrameWait:    60 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("StartSession() error: %v", err)
	}
	defer sess.Stop()

	if sess.IsTouchFallback() {
		t.Fatal("expected IsTouchFallback() == false before SecurityException occurs")
	}

	// Trigger first touch DOWN -> scrcpy-server logs SecurityException -> self-healing flips touchFallback=true!
	pipe.downCh <- protocol.EncodeTouchFrame(100, protocol.TouchEvent{
		Action: protocol.TouchActionDown, X: 270, Y: 600, ScreenWidth: 540, ScreenHeight: 1200,
	})

	dl := time.Now().Add(time.Second)
	for (!sess.IsTouchFallback() || fallbackCalls.Load() == 0) && time.Now().Before(dl) {
		time.Sleep(10 * time.Millisecond)
	}
	if !sess.IsTouchFallback() || fallbackCalls.Load() != 1 {
		t.Fatalf("expected IsTouchFallback() == true and OnTouchFallback called once, got fallback=%v calls=%d", sess.IsTouchFallback(), fallbackCalls.Load())
	}
	// Drain initial touch packet from ctrlPackets
	<-ctrlPackets

	// Complete UP of that VERY FIRST tap + send key + send non-ASCII Chinese TextInject ->
	// Non-ASCII TextInject MUST set clipboard via Scrcpy controlConn (type=9, paste=0) and inject `input keyevent 279` via shell!
	pipe.downCh <- protocol.EncodeTouchFrame(130, protocol.TouchEvent{
		Action: protocol.TouchActionUp, X: 270, Y: 600, ScreenWidth: 540, ScreenHeight: 1200,
	})
	pipe.downCh <- protocol.EncodeKeyFrame(200, protocol.KeyEvent{
		Action: protocol.KeyActionClick, KeyCode: 3,
	})
	pipe.downCh <- protocol.EncodeTextInjectFrame(300, "你好小米")

	select {
	case clipPkt := <-ctrlPackets:
		// TYPE_SET_CLIPBOARD = 9, [1:9] seq, [9] paste=0, [10:14] len, [14:] UTF-8 bytes
		if len(clipPkt) < 14 || clipPkt[0] != 9 || clipPkt[9] != 0 || string(clipPkt[14:]) != "你好小米" {
			t.Fatalf("expected Scrcpy TYPE_SET_CLIPBOARD (paste=0) for non-ASCII fallback text, got: %x", clipPkt)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for Scrcpy controlConn clipboard write during touchFallback non-ASCII text")
	}

	dl = time.Now().Add(time.Second)
	for time.Now().Before(dl) {
		mockADB.mu.Lock()
		joined := strings.Join(mockADB.commands, "\n")
		mockADB.mu.Unlock()
		if strings.Contains(joined, "; rm -f /data/local/tmp/aerotest-scrcpy-server-") &&
			strings.Contains(joined, "input tap 540 1200") &&
			strings.Contains(joined, "input keyevent 3") &&
			strings.Contains(joined, "input keyevent 279") {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	mockADB.mu.Lock()
	joined := strings.Join(mockADB.commands, "\n")
	mockADB.mu.Unlock()
	t.Fatalf("expected `; rm -f`, `input tap 540 1200`, `input keyevent 3`, and `input keyevent 279` in:\n%s", joined)
}

func TestSession_AudioThreeSocketHandshake_RawPCMAndMidSessionAudioEOF(t *testing.T) {
	tmpJar := filepath.Join(t.TempDir(), "scrcpy-server.jar")
	if err := os.WriteFile(tmpJar, []byte("mock-jar"), 0o644); err != nil {
		t.Fatal(err)
	}

	wantPCM1 := bytes.Repeat([]byte{0x10, 0x00, 0xf0, 0xff}, 240) // 240 stereo s16le frames (960 bytes)
	wantPCM2 := bytes.Repeat([]byte{0x20, 0x01, 0xe0, 0xfe}, 240)
	ctrlReceived := make(chan []byte, 8)
	closeAudioNow := make(chan struct{})

	mockADB := newMockScrcpyADB(func(_ int, cmd string, ln net.Listener, shellServer net.Conn) {
		defer shellServer.Close()

		// 1. Accept videoConn (sends 0x00 dummy byte ONLY on videoConn)
		videoConn, err := ln.Accept()
		if err != nil {
			return
		}
		defer videoConn.Close()
		if _, err := videoConn.Write([]byte{0x00}); err != nil {
			return
		}

		// 2. Accept audioConn (no dummy byte)
		audioConn, err := ln.Accept()
		if err != nil {
			return
		}
		defer audioConn.Close()

		// 3. Accept controlConn (no dummy byte)
		controlConn, err := ln.Accept()
		if err != nil {
			return
		}
		defer controlConn.Close()

		// Write 64B device meta + 12B video codec meta on videoConn
		var devMeta [64]byte
		copy(devMeta[:], "Pixel 8 Pro Android 14")
		_, _ = videoConn.Write(devMeta[:])

		var codecMeta [12]byte
		binary.BigEndian.PutUint32(codecMeta[0:4], 0x68323634) // 'h264'
		binary.BigEndian.PutUint32(codecMeta[4:8], 540)
		binary.BigEndian.PutUint32(codecMeta[8:12], 1200)
		_, _ = videoConn.Write(codecMeta[:])

		// Write 4B audio codec meta ('raw ' = 0x72617720) on audioConn
		var audioCodecHdr [4]byte
		binary.BigEndian.PutUint32(audioCodecHdr[:], 0x72617720)
		_, _ = audioConn.Write(audioCodecHdr[:])

		// Emit video SPS/PPS + IDR + P-frame
		_ = writeMockScrcpyFrame(videoConn, true, false, 0, []byte{0x00, 0x00, 0x00, 0x01, 0x67, 0x42, 0x00, 0x1e})
		_ = writeMockScrcpyFrame(videoConn, false, true, 16_666, []byte{0x00, 0x00, 0x00, 0x01, 0x65, 0x88})
		_ = writeMockScrcpyFrame(videoConn, false, false, 33_333, []byte{0x00, 0x00, 0x00, 0x01, 0x41, 0x9a})

		// Emit config packet (skipped), empty packet (skipped), and 2 raw PCM audio packets on audioConn
		_ = writeMockScrcpyFrame(audioConn, true, false, 0, []byte{0xAA, 0xBB})
		_ = writeMockScrcpyFrame(audioConn, false, false, 10_000, nil)
		_ = writeMockScrcpyFrame(audioConn, false, false, 20_000, wantPCM1)
		_ = writeMockScrcpyFrame(audioConn, false, false, 40_000, wantPCM2)

		go func() {
			<-closeAudioNow
			_ = audioConn.Close()
		}()

		buf := make([]byte, 256)
		for {
			n, rErr := controlConn.Read(buf)
			if n > 0 {
				cp := make([]byte, n)
				copy(cp, buf[:n])
				ctrlReceived <- cp
			}
			if rErr != nil {
				return
			}
		}
	})

	var unexpectedExit atomic.Bool
	pipe := newMemStreamPipe("ses_audio_raw")
	sess, err := StartSession(context.Background(), SessionConfig{
		SessionID:         "ses_audio_raw",
		Serial:            "Pixel8Pro_SDK34",
		SDKInt:            34,
		PhysicalWidth:     1080,
		PhysicalHeight:    2400,
		ADB:               mockADB,
		Pipe:              pipe,
		ServerJarPath:     tmpJar,
		OnExit:            func(error) { unexpectedExit.Store(true) },
		DialRetryInterval: 5 * time.Millisecond,
		HandshakeTimeout:  2 * time.Second,
		FirstFrameWait:    80 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("StartSession(SDKInt=34 audio=true) error: %v", err)
	}
	defer sess.Stop()

	if !sess.AudioActive() {
		t.Fatal("expected AudioActive() == true after 'raw ' 0x72617720 handshake")
	}

	mockADB.mu.Lock()
	cmds := append([]string(nil), mockADB.commands...)
	mockADB.mu.Unlock()
	if len(cmds) != 1 || !strings.Contains(cmds[0], "audio=true audio_codec=raw") {
		t.Fatalf("expected single launch with 'audio=true audio_codec=raw', got cmds=%v", cmds)
	}

	var (
		firstType    protocol.FrameType
		gotVideoCfg  bool
		gotKeyframe  bool
		gotPFrame    bool
		gotAudioCfg  *protocol.AudioConfig
		gotAudioPkts [][]byte
		gotAudioPTS  []uint64
	)

	deadline := time.After(2 * time.Second)
	for !gotVideoCfg || !gotKeyframe || !gotPFrame || gotAudioCfg == nil || len(gotAudioPkts) < 2 {
		select {
		case raw := <-pipe.upCh:
			hdr, pl, decErr := protocol.DecodeFrame(raw)
			if decErr != nil {
				t.Fatalf("DecodeFrame: %v", decErr)
			}
			if firstType == 0 {
				firstType = hdr.Type
			}
			switch hdr.Type {
			case protocol.FrameVideoConfig:
				gotVideoCfg = true
			case protocol.FrameVideoKeyframe:
				gotKeyframe = true
			case protocol.FrameVideoPFrame:
				gotPFrame = true
			case protocol.FrameAudioConfig:
				ac, err := protocol.DecodeAudioConfig(hdr, pl)
				if err != nil {
					t.Fatalf("DecodeAudioConfig: %v", err)
				}
				gotAudioCfg = &ac
			case protocol.FrameAudioPacket:
				gotAudioPkts = append(gotAudioPkts, bytes.Clone(pl))
				gotAudioPTS = append(gotAudioPTS, hdr.TimestampUs)
			}
		case <-deadline:
			t.Fatalf("timed out waiting for video+audio frames (vCfg=%v kf=%v pf=%v aCfg=%+v aPkts=%d)",
				gotVideoCfg, gotKeyframe, gotPFrame, gotAudioCfg, len(gotAudioPkts))
		}
	}

	if firstType != protocol.FrameScreenMeta {
		t.Fatalf("first frame type = 0x%02x, want 0x04 FrameScreenMeta", firstType)
	}
	if gotAudioCfg.SampleRate != 48000 || gotAudioCfg.Channels != 2 || gotAudioCfg.Codec != protocol.AudioCodecPCMS16LE {
		t.Fatalf("unexpected AudioConfig: %+v", *gotAudioCfg)
	}
	if gotAudioPTS[0] != 20_000 || !bytes.Equal(gotAudioPkts[0], wantPCM1) ||
		gotAudioPTS[1] != 40_000 || !bytes.Equal(gotAudioPkts[1], wantPCM2) {
		t.Fatalf("unexpected AudioPacket payloads/PTS: pts=%v", gotAudioPTS)
	}

	// Simulate mid-session audioConn EOF -> audio loop must exit cleanly WITHOUT killing video/control!
	close(closeAudioNow)
	waitAudioExit := time.Now().Add(time.Second)
	for sess.AudioActive() && time.Now().Before(waitAudioExit) {
		time.Sleep(10 * time.Millisecond)
	}
	if sess.AudioActive() {
		t.Fatal("expected AudioActive() == false after audioConn EOF")
	}
	if unexpectedExit.Load() {
		t.Fatal("mid-session audioConn EOF must NOT kill the active video/control session")
	}

	// Verify session PING/PONG and controlConn are still 100% alive after audioConn closed
	pipe.downCh <- protocol.EncodePingFrame(987654)
	pipe.downCh <- protocol.EncodeKeyFrame(987655, protocol.KeyEvent{Action: protocol.KeyActionClick, KeyCode: 3})

	select {
	case raw := <-pipe.upCh:
		hdr, _, _ := protocol.DecodeFrame(raw)
		if hdr.Type != protocol.FramePong || hdr.TimestampUs != 987654 {
			t.Fatalf("expected PONG after audio EOF, got %+v", hdr)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for PONG after mid-session audio EOF")
	}
	select {
	case pkt := <-ctrlReceived:
		if len(pkt) != 28 {
			t.Fatalf("unexpected control packet len=%d after audio EOF", len(pkt))
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for controlConn packet after mid-session audio EOF")
	}
}

func TestSession_AudioDisabledByDeviceOS_ZeroImpactVideoControl(t *testing.T) {
	tmpJar := filepath.Join(t.TempDir(), "scrcpy-server.jar")
	if err := os.WriteFile(tmpJar, []byte("mock-jar"), 0o644); err != nil {
		t.Fatal(err)
	}

	for _, sentinel := range []uint32{0x00000000, 0x00000001} {
		t.Run(fmt.Sprintf("sentinel_0x%08x", sentinel), func(t *testing.T) {
			ctrlCh := make(chan []byte, 4)
			mockADB := newMockScrcpyADB(func(_ int, _ string, ln net.Listener, shellServer net.Conn) {
				defer shellServer.Close()

				videoConn, err := ln.Accept()
				if err != nil {
					return
				}
				defer videoConn.Close()
				_, _ = videoConn.Write([]byte{0x00})

				audioConn, err := ln.Accept()
				if err != nil {
					return
				}
				defer audioConn.Close()

				controlConn, err := ln.Accept()
				if err != nil {
					return
				}
				defer controlConn.Close()

				var devMeta [64]byte
				copy(devMeta[:], "RestrictedAudioPhone")
				_, _ = videoConn.Write(devMeta[:])

				var codecMeta [12]byte
				binary.BigEndian.PutUint32(codecMeta[0:4], 0x68323634)
				binary.BigEndian.PutUint32(codecMeta[4:8], 540)
				binary.BigEndian.PutUint32(codecMeta[8:12], 1200)
				_, _ = videoConn.Write(codecMeta[:])

				// Device OS disables or rejects audio capture -> sends 0x00000000 or 0x00000001 and closes audioSocket
				var disabledHdr [4]byte
				binary.BigEndian.PutUint32(disabledHdr[:], sentinel)
				_, _ = audioConn.Write(disabledHdr[:])
				_ = audioConn.Close()

				_ = writeMockScrcpyFrame(videoConn, true, false, 0, []byte{0x00, 0x00, 0x00, 0x01, 0x67, 0x42, 0x00, 0x1e})
				_ = writeMockScrcpyFrame(videoConn, false, true, 16_666, []byte{0x00, 0x00, 0x00, 0x01, 0x65, 0x88})

				buf := make([]byte, 128)
				for {
					n, rErr := controlConn.Read(buf)
					if n > 0 {
						cp := make([]byte, n)
						copy(cp, buf[:n])
						ctrlCh <- cp
					}
					if rErr != nil {
						return
					}
				}
			})

			pipe := newMemStreamPipe("ses_audio_disabled")
			sess, err := StartSession(context.Background(), SessionConfig{
				SessionID:         "ses_audio_disabled",
				Serial:            "Android13NoAudio",
				SDKInt:            33,
				PhysicalWidth:     1080,
				PhysicalHeight:    2400,
				ADB:               mockADB,
				Pipe:              pipe,
				ServerJarPath:     tmpJar,
				DialRetryInterval: 5 * time.Millisecond,
				HandshakeTimeout:  time.Second,
				FirstFrameWait:    60 * time.Millisecond,
			})
			if err != nil {
				t.Fatalf("StartSession() error when device sent 0x%08x: %v", sentinel, err)
			}
			defer sess.Stop()

			if sess.AudioActive() {
				t.Fatalf("expected AudioActive() == false when device returned 0x%08x", sentinel)
			}

			mockADB.mu.Lock()
			launchAttempts := len(mockADB.commands)
			mockADB.mu.Unlock()
			if launchAttempts != 1 {
				t.Fatalf("expected 1 launch attempt (no restart needed on 0x%08x sentinel), got %d", sentinel, launchAttempts)
			}

			// Verify SCREEN_META -> VIDEO_CONFIG -> VIDEO_KEYFRAME arrive with zero 0x08/0x09 frames
			for idx, want := range []protocol.FrameType{
				protocol.FrameScreenMeta,
				protocol.FrameVideoConfig,
				protocol.FrameVideoKeyframe,
			} {
				select {
				case raw := <-pipe.upCh:
					hdr, _, err := protocol.DecodeFrame(raw)
					if err != nil || hdr.Type != want {
						t.Fatalf("frame[%d] = 0x%02x (err=%v), want 0x%02x", idx, hdr.Type, err, want)
					}
				case <-time.After(time.Second):
					t.Fatalf("timed out waiting for video frame[%d]", idx)
				}
			}

			pipe.downCh <- protocol.EncodeKeyFrame(100, protocol.KeyEvent{Action: protocol.KeyActionClick, KeyCode: 4})
			select {
			case <-ctrlCh:
			case <-time.After(time.Second):
				t.Fatal("timed out waiting for control packet when audio was disabled by device")
			}
		})
	}
}

func TestSession_AudioBelowSDK30AndExplicitDisableAudioUseTwoSocketsDirectly(t *testing.T) {
	tmpJar := filepath.Join(t.TempDir(), "scrcpy-server.jar")
	if err := os.WriteFile(tmpJar, []byte("mock-jar"), 0o644); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name         string
		sdkInt       int
		disableAudio bool
	}{
		{name: "android9_sdk28", sdkInt: 28, disableAudio: false},
		{name: "unknown_sdk0", sdkInt: 0, disableAudio: false},
		{name: "android14_disable_audio_flag", sdkInt: 34, disableAudio: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mockADB := newMockScrcpyADB(func(_ int, _ string, ln net.Listener, shellServer net.Conn) {
				defer shellServer.Close()
				vConn, err := ln.Accept()
				if err != nil {
					return
				}
				defer vConn.Close()
				_, _ = vConn.Write([]byte{0x00})

				cConn, err := ln.Accept()
				if err != nil {
					return
				}
				defer cConn.Close()

				var devMeta [64]byte
				copy(devMeta[:], "TwoSocketPhone")
				_, _ = vConn.Write(devMeta[:])

				var codecMeta [12]byte
				binary.BigEndian.PutUint32(codecMeta[0:4], 0x68323634)
				binary.BigEndian.PutUint32(codecMeta[4:8], 288)
				binary.BigEndian.PutUint32(codecMeta[8:12], 720)
				_, _ = vConn.Write(codecMeta[:])
				_ = writeMockScrcpyFrame(vConn, true, false, 0, []byte{0x00, 0x00, 0x00, 0x01, 0x67, 0x42, 0x00, 0x1e})
				_, _ = io.Copy(io.Discard, cConn)
			})

			pipe := newMemStreamPipe("ses_2sock_" + tc.name)
			sess, err := StartSession(context.Background(), SessionConfig{
				SessionID:         "ses_2sock_" + tc.name,
				Serial:            "Qin2Pro_Test",
				SDKInt:            tc.sdkInt,
				DisableAudio:      tc.disableAudio,
				PhysicalWidth:     576,
				PhysicalHeight:    1440,
				ADB:               mockADB,
				Pipe:              pipe,
				ServerJarPath:     tmpJar,
				DialRetryInterval: 5 * time.Millisecond,
				HandshakeTimeout:  time.Second,
				FirstFrameWait:    50 * time.Millisecond,
			})
			if err != nil {
				t.Fatalf("StartSession(%s) error: %v", tc.name, err)
			}
			defer sess.Stop()

			if sess.AudioActive() {
				t.Fatalf("expected AudioActive() == false for %s", tc.name)
			}
			mockADB.mu.Lock()
			cmds := append([]string(nil), mockADB.commands...)
			mockADB.mu.Unlock()
			if len(cmds) != 1 || !strings.Contains(cmds[0], "audio=false") {
				t.Fatalf("expected single direct audio=false launch for %s, got cmds=%v", tc.name, cmds)
			}
		})
	}
}

func TestSession_AudioUnexpectedCodecHeaderReconnectsTwoSocketAudioFalse(t *testing.T) {
	tmpJar := filepath.Join(t.TempDir(), "scrcpy-server.jar")
	if err := os.WriteFile(tmpJar, []byte("mock-jar"), 0o644); err != nil {
		t.Fatal(err)
	}

	ctrlCh := make(chan []byte, 4)
	mockADB := newMockScrcpyADB(func(attempt int, cmd string, ln net.Listener, shellServer net.Conn) {
		defer shellServer.Close()

		vConn, err := ln.Accept()
		if err != nil {
			return
		}
		defer vConn.Close()
		_, _ = vConn.Write([]byte{0x00})

		if strings.Contains(cmd, "audio=true") {
			// Attempt 1 (3-socket audio=true): emit bogus/unexpected 4-byte audio codec header (0x6f707573 'opus' instead of 'raw ')
			aConn, err := ln.Accept()
			if err != nil {
				return
			}
			defer aConn.Close()
			cConn, err := ln.Accept()
			if err != nil {
				return
			}
			defer cConn.Close()

			var devMeta [64]byte
			copy(devMeta[:], "UnexpectedAudioCodecROM")
			_, _ = vConn.Write(devMeta[:])

			var codecMeta [12]byte
			binary.BigEndian.PutUint32(codecMeta[0:4], 0x68323634)
			binary.BigEndian.PutUint32(codecMeta[4:8], 540)
			binary.BigEndian.PutUint32(codecMeta[8:12], 1200)
			_, _ = vConn.Write(codecMeta[:])

			var bogusHdr [4]byte
			binary.BigEndian.PutUint32(bogusHdr[:], 0x6f707573) // unexpected non-raw codecID
			_, _ = aConn.Write(bogusHdr[:])
			_, _ = io.Copy(io.Discard, cConn)
			return
		}

		// Attempt 2 (2-socket audio=false fallback): succeeds cleanly!
		cConn, err := ln.Accept()
		if err != nil {
			return
		}
		defer cConn.Close()

		var devMeta [64]byte
		copy(devMeta[:], "UnexpectedAudioCodecROM")
		_, _ = vConn.Write(devMeta[:])

		var codecMeta [12]byte
		binary.BigEndian.PutUint32(codecMeta[0:4], 0x68323634)
		binary.BigEndian.PutUint32(codecMeta[4:8], 540)
		binary.BigEndian.PutUint32(codecMeta[8:12], 1200)
		_, _ = vConn.Write(codecMeta[:])
		_ = writeMockScrcpyFrame(vConn, true, false, 0, []byte{0x00, 0x00, 0x00, 0x01, 0x67, 0x42, 0x00, 0x1e})

		buf := make([]byte, 128)
		for {
			n, rErr := cConn.Read(buf)
			if n > 0 {
				cp := make([]byte, n)
				copy(cp, buf[:n])
				ctrlCh <- cp
			}
			if rErr != nil {
				return
			}
		}
	})

	pipe := newMemStreamPipe("ses_unexpected_audio_hdr")
	sess, err := StartSession(context.Background(), SessionConfig{
		SessionID:         "ses_unexpected_audio_hdr",
		Serial:            "CustomROM_SDK34",
		SDKInt:            34,
		PhysicalWidth:     1080,
		PhysicalHeight:    2400,
		ADB:               mockADB,
		Pipe:              pipe,
		ServerJarPath:     tmpJar,
		DialRetryInterval: 5 * time.Millisecond,
		HandshakeTimeout:  time.Second,
		FirstFrameWait:    60 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("StartSession() fallback on unexpected audio codecID failed: %v", err)
	}
	defer sess.Stop()

	if sess.AudioActive() {
		t.Fatal("expected AudioActive() == false after falling back to 2-socket audio=false")
	}

	mockADB.mu.Lock()
	cmds := append([]string(nil), mockADB.commands...)
	mockADB.mu.Unlock()
	if len(cmds) != 2 || !strings.Contains(cmds[0], "audio=true") || !strings.Contains(cmds[1], "audio=false") {
		t.Fatalf("expected 2 launch attempts (audio=true -> audio=false), got %v", cmds)
	}

	pipe.downCh <- protocol.EncodeKeyFrame(100, protocol.KeyEvent{Action: protocol.KeyActionClick, KeyCode: 3})
	select {
	case <-ctrlCh:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for control packet on 2-socket fallback connection")
	}
}

func TestSession_StaleScrcpyServerCleanupBeforeSoftwareFallback(t *testing.T) {
	tmpJar := filepath.Join(t.TempDir(), "scrcpy-server.jar")
	if err := os.WriteFile(tmpJar, []byte("mock-jar"), 0o644); err != nil {
		t.Fatal(err)
	}

	mockADB := newMockScrcpyADB(func(attempt int, cmd string, ln net.Listener, shellServer net.Conn) {
		defer shellServer.Close()
		if attempt <= 2 {
			// Both hardware encoder levels fail immediately.
			_, _ = shellServer.Write([]byte("ERROR: MediaCodec hardware encoder busy\n"))
			return
		}
		// Level 3 software encoder succeeds.
		vConn, err := ln.Accept()
		if err != nil {
			return
		}
		defer vConn.Close()
		_, _ = vConn.Write([]byte{0x00})
		cConn, err := ln.Accept()
		if err != nil {
			return
		}
		defer cConn.Close()
		var devMeta [64]byte
		copy(devMeta[:], "StaleCleanupPhone")
		_, _ = vConn.Write(devMeta[:])
		var codecMeta [12]byte
		binary.BigEndian.PutUint32(codecMeta[0:4], 0x68323634)
		binary.BigEndian.PutUint32(codecMeta[4:8], 540)
		binary.BigEndian.PutUint32(codecMeta[8:12], 1200)
		_, _ = vConn.Write(codecMeta[:])
		_ = writeMockScrcpyFrame(vConn, true, false, 0, []byte{0x00, 0x00, 0x00, 0x01, 0x67, 0x42, 0x00, 0x1e})
		_, _ = io.Copy(io.Discard, cConn)
	})

	pipe := newMemStreamPipe("ses_stale_cleanup")
	sess, err := StartSession(context.Background(), SessionConfig{
		SessionID:         "ses_stale_cleanup",
		Serial:            "StaleDevice",
		SDKInt:            28,
		PhysicalWidth:     1080,
		PhysicalHeight:    2400,
		ADB:               mockADB,
		Pipe:              pipe,
		ServerJarPath:     tmpJar,
		DialRetryInterval: 5 * time.Millisecond,
		HandshakeTimeout:  500 * time.Millisecond,
		FirstFrameWait:    50 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("StartSession() error: %v", err)
	}
	defer sess.Stop()

	if sess.EncoderDesc() != "level3-sw-omx" {
		t.Fatalf("EncoderDesc() = %q, want level3-sw-omx", sess.EncoderDesc())
	}

	mockADB.mu.Lock()
	cleanups := append([]string(nil), mockADB.cleanupCommands...)
	mockADB.mu.Unlock()
	if len(cleanups) != 1 {
		t.Fatalf("expected exactly 1 stale scrcpy cleanup call after HW failures, got %d (%v)", len(cleanups), cleanups)
	}
	if !strings.Contains(cleanups[0], "aerotest-scrcpy-server") || strings.Contains(cleanups[0], "app_process") {
		t.Fatalf("cleanup command must strictly target aerotest-scrcpy-server without broad app_process match: %q", cleanups[0])
	}
}
