package scrcpy

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"net"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/yingshuaichen/aero-android/pkg/protocol"
)

// --- Go Native Fuzz Targets ---

func FuzzParseH264SPSDimensions(f *testing.F) {
	// Baseline 1080x1920 and 720x1280 SPS Annex-B seeds
	f.Add([]byte{0x00, 0x00, 0x00, 0x01, 0x67, 0x42, 0xc0, 0x28, 0xd9, 0x00, 0x44, 0x04, 0x7f, 0x84, 0x42, 0x35})
	f.Add([]byte{0x00, 0x00, 0x01, 0x67, 0x64, 0x00, 0x28, 0xac, 0xd9, 0x40, 0x78, 0x02, 0x27, 0xe5, 0xc0, 0x44, 0x00, 0x00, 0x03, 0x00, 0x04})
	f.Add([]byte{0x00, 0x00, 0x00, 0x01, 0x67, 0xf4, 0x00, 0x1e, 0x00, 0x00, 0x03, 0x00})
	f.Add([]byte{})

	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 64*1024 {
			return
		}
		_, _, _ = ParseH264SPSDimensions(data)
		_ = unescapeH264RBSP(data)
		_ = findH264NALUnit(data, 7)
	})
}

func FuzzReadScrcpyDeviceMessageAndControlWire(f *testing.F) {
	// Valid DeviceMsgClipboard
	var clipBuf bytes.Buffer
	clipBuf.WriteByte(byte(DeviceMsgClipboard))
	_ = binary.Write(&clipBuf, binary.BigEndian, uint32(5))
	clipBuf.WriteString("hello")

	// Valid DeviceMsgAckClipboard
	var ackBuf bytes.Buffer
	ackBuf.WriteByte(byte(DeviceMsgAckClipboard))
	_ = binary.Write(&ackBuf, binary.BigEndian, uint64(42))

	// Valid DeviceMsgUHIDOutput
	var uhidBuf bytes.Buffer
	uhidBuf.WriteByte(byte(DeviceMsgUHIDOutput))
	_ = binary.Write(&uhidBuf, binary.BigEndian, uint16(1))
	_ = binary.Write(&uhidBuf, binary.BigEndian, uint16(3))
	uhidBuf.Write([]byte{1, 2, 3})

	f.Add(clipBuf.Bytes())
	f.Add(ackBuf.Bytes())
	f.Add(uhidBuf.Bytes())
	f.Add([]byte{0, 0xff, 0xff, 0xff, 0xff})
	f.Add([]byte{})

	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 64*1024 {
			return
		}
		_, _ = ReadScrcpyDeviceMessage(bytes.NewReader(data))

		s := string(data)
		pkt := EncodeScrcpyTextInject(s)
		// Validate framing structure of all emitted TYPE_INJECT_TEXT chunks.
		pos := 0
		for pos < len(pkt) {
			if pos+5 > len(pkt) {
				t.Fatalf("malformed text inject header at %d/%d", pos, len(pkt))
			}
			if pkt[pos] != scrcpyCtrlInjectText {
				t.Fatalf("unexpected control type %d", pkt[pos])
			}
			n := int(binary.BigEndian.Uint32(pkt[pos+1 : pos+5]))
			if n <= 0 || n > MaxInjectTextChunkBytes || pos+5+n > len(pkt) {
				t.Fatalf("invalid chunk len %d at %d/%d", n, pos, len(pkt))
			}
			chunk := pkt[pos+5 : pos+5+n]
			if !utf8.Valid(chunk) {
				t.Fatalf("chunk is not valid UTF-8")
			}
			pos += 5 + n
		}

		cbPkt := EncodeScrcpySetClipboard(1, true, s)
		if len(cbPkt) < 14 || cbPkt[0] != scrcpyCtrlSetClipboard {
			t.Fatalf("malformed clipboard packet")
		}
		cbLen := int(binary.BigEndian.Uint32(cbPkt[10:14]))
		if cbLen != len(cbPkt)-14 || !utf8.Valid(cbPkt[14:]) {
			t.Fatalf("clipboard payload length or UTF-8 mismatch")
		}

		_, _, _, _ = transcodeScreencapToJPEG(data)
	})
}

// --- Chaos / Concurrency / Disconnect Resilience Tests ---

func TestChaos_ScrcpyReadLoops_TruncatedVideoAudioControlAndCancel(t *testing.T) {
	// Exercise videoReadLoop, audioReadLoop, and controlReadLoop directly with truncated / oversized
	// frames and abrupt disconnects under -race.
	for round := 0; round < 5; round++ {
		vServer, vClient := net.Pipe()
		aServer, aClient := net.Pipe()
		cServer, cClient := net.Pipe()

		pipeServer, pipeClient := net.Pipe()
		_ = pipeServer.Close()
		_ = pipeClient.Close()

		ctx, cancel := context.WithCancel(context.Background())
		var exitErrMu sync.Mutex
		var exitCalled int

		s := &Session{
			id:                  "chaos-scrcpy",
			serial:              "SER-CHAOS",
			physWidth:           1080,
			physHeight:          2400,
			pipe:                &noopChaosPipe{},
			ctx:                 ctx,
			cancel:              cancel,
			controlWriteTimeout: 200 * time.Millisecond,
			onExit: func(_ error) {
				exitErrMu.Lock()
				exitCalled++
				exitErrMu.Unlock()
			},
		}

		procCtx, procCancel := context.WithCancel(ctx)
		proc := &encoderProc{
			ctx:         procCtx,
			cancel:      procCancel,
			desc:        "chaos-level1",
			codedWidth:  720,
			codedHeight: 1600,
			videoConn:   vClient,
			audioConn:   aClient,
			controlConn: cClient,
			metaSentCh:  make(chan struct{}),
		}
		proc.audioActive.Store(true)
		s.setActiveProc(proc, protocol.ResolveQualityPreset(protocol.QualityHD))
		s.launchProcLoops(proc)

		// Blast malformed/truncated packets on all 3 sockets then drop abruptly.
		go func(r int) {
			defer vServer.Close()
			var hdr [12]byte
			if r%2 == 0 {
				// Valid PTS, claim 1024 bytes, send 12 bytes and close
				binary.BigEndian.PutUint64(hdr[0:8], uint64(1)<<62|1000)
				binary.BigEndian.PutUint32(hdr[8:12], 1024)
				_, _ = vServer.Write(hdr[:])
				_, _ = vServer.Write([]byte{0, 0, 0, 1, 0x65, 0x88, 1, 2, 3, 4, 5, 6})
			} else {
				// Oversized packet length (> 16 MiB)
				binary.BigEndian.PutUint32(hdr[8:12], maxScrcpyVideoPacketBytes+100)
				_, _ = vServer.Write(hdr[:])
			}
		}(round)

		go func() {
			defer aServer.Close()
			var hdr [12]byte
			binary.BigEndian.PutUint32(hdr[8:12], maxScrcpyAudioPacketBytes+10)
			_, _ = aServer.Write(hdr[:])
		}()

		go func() {
			defer cServer.Close()
			// Unknown control message type
			_, _ = cServer.Write([]byte{0xfe, 0x00, 0x01})
		}()

		// Concurrently attempt control writes & stop.
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 5; i++ {
				pkt := EncodeScrcpyTouch(protocol.TouchEvent{Action: protocol.TouchActionDown, X: 100, Y: 200, ScreenWidth: 720, ScreenHeight: 1600})
				_ = s.writeControlBytes(pkt[:])
			}
		}()

		time.Sleep(30 * time.Millisecond)
		s.shutdown(nil)
		proc.stop(nil, "SER-CHAOS")
		wg.Wait()
	}
}

type noopChaosPipe struct {
	closeOnce sync.Once
	closed    chan struct{}
}

func (p *noopChaosPipe) SessionID() string { return "noop-chaos" }
func (p *noopChaosPipe) SendBinaryFrame(ctx context.Context, _ []byte) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	default:
		return nil
	}
}
func (p *noopChaosPipe) RecvBinaryFrame(ctx context.Context) ([]byte, error) {
	<-ctx.Done()
	return nil, io.EOF
}
func (p *noopChaosPipe) Close() error { return nil }

func TestRegression_H264SPSCropUint32AdditionDoesNotOverflow(t *testing.T) {
	// Verify that craftable large cropLeft + cropRight values cannot wrap uint32 to 0
	// and bypass the subW >= width check.
	// Encode minimal Baseline SPS: profile_idc=66, flags=0, level=30, sps_id=0,
	// log2_max_frame_num_minus4=0, poc_type=0, log2_max_poc_lsb_minus4=0, max_num_ref_frames=1,
	// gaps=0, pic_width_in_mbs_minus1=1 (32px), pic_height_in_map_units_minus1=1 (32px),
	// frame_mbs_only=1, direct_8x8=0, frame_cropping_flag=1,
	// cropLeft=0x80000000, cropRight=0x80000000 (sum wraps uint32 -> 0!), cropTop=0, cropBottom=0.
	type bw struct {
		bytes []byte
		cur   byte
		bits  int
	}
	writeBit := func(w *bw, b uint32) {
		w.cur = (w.cur << 1) | byte(b&1)
		w.bits++
		if w.bits == 8 {
			w.bytes = append(w.bytes, w.cur)
			w.cur = 0
			w.bits = 0
		}
	}
	writeBits := func(w *bw, v uint64, n int) {
		for i := n - 1; i >= 0; i-- {
			writeBit(w, uint32((v>>i)&1))
		}
	}
	writeUE := func(w *bw, v uint32) {
		codeNum := uint64(v) + 1
		bits := 0
		for tmp := codeNum; tmp > 1; tmp >>= 1 {
			bits++
		}
		for i := 0; i < bits; i++ {
			writeBit(w, 0)
		}
		writeBits(w, codeNum, bits+1)
	}

	var w bw
	writeBits(&w, 66, 8) // profile_idc
	writeBits(&w, 0, 8)  // constraint flags
	writeBits(&w, 30, 8) // level_idc
	writeUE(&w, 0)       // sps_id
	writeUE(&w, 0)       // log2_max_frame_num_minus4
	writeUE(&w, 0)       // poc_type
	writeUE(&w, 0)       // log2_max_pic_order_cnt_lsb_minus4
	writeUE(&w, 1)       // max_num_ref_frames
	writeBit(&w, 0)      // gaps_in_frame_num_value_allowed_flag
	writeUE(&w, 1)       // pic_width_in_mbs_minus1 -> 32px
	writeUE(&w, 1)       // pic_height_in_map_units_minus1 -> 32px
	writeBit(&w, 1)      // frame_mbs_only_flag
	writeBit(&w, 0)      // direct_8x8_inference_flag
	writeBit(&w, 1)      // frame_cropping_flag
	writeUE(&w, 0x80000000)
	writeUE(&w, 0x80000000)
	writeUE(&w, 0)
	writeUE(&w, 0)
	if w.bits > 0 {
		w.cur <<= (8 - w.bits)
		w.bytes = append(w.bytes, w.cur)
	}

	// Escape any 0x00 0x00 0x00..0x03 sequences into RBSP emulation prevention bytes.
	var nal []byte
	nal = append(nal, 0x00, 0x00, 0x00, 0x01, 0x67)
	zeros := 0
	for _, b := range w.bytes {
		if zeros == 2 && b <= 3 {
			nal = append(nal, 0x03)
			zeros = 0
		}
		nal = append(nal, b)
		if b == 0 {
			zeros++
		} else {
			zeros = 0
		}
	}

	if width, height, ok := ParseH264SPSDimensions(nal); ok {
		t.Fatalf("expected oversized uint32 cropLeft+cropRight to be rejected, got %dx%d", width, height)
	}
}

// --- Benchmarks ---

func BenchmarkParseH264SPSDimensions(b *testing.B) {
	// Real H.264 High Profile 1080p SPS Annex-B payload
	sps := []byte{0x00, 0x00, 0x00, 0x01, 0x67, 0x64, 0x00, 0x28, 0xac, 0xd9, 0x40, 0x44, 0x04, 0x7f, 0x84, 0x42, 0x35}
	b.SetBytes(int64(len(sps)))
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_, _, _ = ParseH264SPSDimensions(sps)
	}
}

func BenchmarkEncodeScrcpyTouch(b *testing.B) {
	ev := protocol.TouchEvent{
		Action:       protocol.TouchActionMove,
		PointerID:    1,
		X:            540,
		Y:            1200,
		ScreenWidth:  1080,
		ScreenHeight: 2400,
		Pressure:     65535,
	}
	b.SetBytes(32)
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_ = EncodeScrcpyTouch(ev)
	}
}

func BenchmarkReadScrcpyDeviceMessage(b *testing.B) {
	var raw bytes.Buffer
	raw.WriteByte(byte(DeviceMsgClipboard))
	_ = binary.Write(&raw, binary.BigEndian, uint32(24))
	raw.WriteString("AeroTest clipboard bench")
	wire := raw.Bytes()

	b.SetBytes(int64(len(wire)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := ReadScrcpyDeviceMessage(bytes.NewReader(wire)); err != nil {
			b.Fatal(err)
		}
	}
}
