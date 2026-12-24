package scrcpy

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"image/jpeg"
	"image/png"
	"io"
	"math"
	"net"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/yingshuaichen/aero-android/pkg/adb"
	"github.com/yingshuaichen/aero-android/pkg/deps"
	"github.com/yingshuaichen/aero-android/pkg/protocol"
)

const (
	RemoteServerJarPath       = "/data/local/tmp/aerotest-scrcpy-server.jar"
	scrcpyCodecIDH264         = 0x68323634 // 'h264'
	scrcpyAudioCodecIDRAW     = 0x72617720 // 'raw '
	scrcpyAudioStreamDisabled = 0x00000000
	scrcpyAudioStreamError    = 0x00000001
	maxScrcpyVideoPacketBytes = 16 * 1024 * 1024
	maxScrcpyAudioPacketBytes = 1 * 1024 * 1024
	defaultAudioSampleRate    = 48000
	defaultAudioChannels      = 2
	maxLegacyScreencapBytes   = 32 * 1024 * 1024
	maxShellLogBytes          = 8 * 1024
	legacyScreencapDesc       = "level4-legacy-screencap"
	legacyJPEGQuality         = 75

	defaultHandshakeTimeout    = 3 * time.Second
	defaultDialRetryInterval   = 40 * time.Millisecond
	defaultControlWriteTimeout = 2 * time.Second
	defaultFirstFrameWait      = 400 * time.Millisecond
)

// ADBTransport abstracts the pure-Go ADB Smart Socket operations required by a Scrcpy session.
// *adb.Client implements this interface directly.
type ADBTransport interface {
	PushFile(ctx context.Context, serial string, localPath string, remotePath string, perm uint32) error
	ForwardLocalAbstract(ctx context.Context, serial string, localPort int, abstractName string) error
	RemoveForward(ctx context.Context, serial string, localPort int) error
	OpenShellStream(ctx context.Context, serial string, cmd string) (net.Conn, error)
}

// DeviceServiceDialer is an optional extension of ADBTransport implemented by *adb.Client.
// When available, Scrcpy dials `localabstract:scrcpy_<scid>` directly over the ADB 5037
// Smart Socket (`host:transport:<serial>` -> `localabstract:scrcpy_<scid>`), requiring zero
// ephemeral host `adb forward` ports and working seamlessly across container boundaries
// (e.g. `AEROTEST_ADB_SERVER_ADDR=host.docker.internal:5037`).
type DeviceServiceDialer interface {
	DialDeviceService(ctx context.Context, serial string, service string) (net.Conn, error)
}

// SessionConfig configures a single device's Scrcpy v2.7 streaming and control session.
type SessionConfig struct {
	SessionID      string
	Serial         string
	SDKInt         int
	DisableAudio   bool
	PhysicalWidth  uint16
	PhysicalHeight uint16
	Quality        protocol.QualityConfig
	ADB            ADBTransport
	Deps           *deps.Manager
	Pipe           protocol.StreamPipe
	ServerJarPath  string

	// OnExit is invoked asynchronously at most once if the session terminates unexpectedly
	// (e.g. USB unplug, Scrcpy crash, or StreamPipe EOF while not explicitly stopped via Stop()).
	OnExit func(err error)

	// OnTouchFallback is invoked at most once when the session activates `adb shell input` touch fallback
	// (either on Level 4 legacy screencap startup or upon Chinese-ROM INJECT_EVENTS SecurityException).
	OnTouchFallback func()

	HandshakeTimeout    time.Duration
	DialRetryInterval   time.Duration
	ControlWriteTimeout time.Duration
	FirstFrameWait      time.Duration
}

type encoderAttemptSpec struct {
	Name              string
	MaxSize           uint16
	BitRate           uint32
	MaxFPS            uint16
	VideoEncoder      string
	VideoCodecOptions string
}

type rawVideoPacket struct {
	ptsAndFlags uint64
	payload     []byte
}

type cappedLogBuffer struct {
	mu               sync.Mutex
	buf              bytes.Buffer
	tail             string
	onSecurityDenied func()
	deniedFired      atomic.Bool
}

func (b *cappedLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	rem := maxShellLogBytes - b.buf.Len()
	if rem > 0 {
		if len(p) <= rem {
			_, _ = b.buf.Write(p)
		} else {
			_, _ = b.buf.Write(p[:rem])
		}
	}
	cb := b.onSecurityDenied
	var hitDenied bool
	if cb != nil && !b.deniedFired.Load() {
		window := b.tail + string(p)
		lower := strings.ToLower(window)
		if strings.Contains(lower, "securityexception") || strings.Contains(lower, "inject_events") {
			hitDenied = true
		}
		if len(window) > 128 {
			b.tail = window[len(window)-128:]
		} else {
			b.tail = window
		}
	}
	b.mu.Unlock()

	if hitDenied && b.deniedFired.CompareAndSwap(false, true) {
		cb()
	}
	return len(p), nil
}

func (b *cappedLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return strings.TrimSpace(b.buf.String())
}

type encoderProc struct {
	ctx         context.Context
	cancel      context.CancelFunc
	stopping    atomic.Bool
	stopOnce    sync.Once
	wg          sync.WaitGroup
	desc        string
	legacyMode  bool
	localPort   int
	codedWidth  uint16
	codedHeight uint16
	videoConn   net.Conn
	audioConn   net.Conn
	audioActive atomic.Bool
	metaSentCh  chan struct{}
	controlConn net.Conn
	shellConn   net.Conn
	shellDone   chan struct{}
	shellLog    *cappedLogBuffer
	firstPacket *rawVideoPacket
	firstJPEG   []byte
}

func (p *encoderProc) stop(adbClient ADBTransport, serial string) {
	p.stopOnce.Do(func() {
		p.stopping.Store(true)
		p.cancel()
		if p.videoConn != nil {
			_ = p.videoConn.Close()
		}
		if p.audioConn != nil {
			_ = p.audioConn.Close()
		}
		if p.controlConn != nil {
			_ = p.controlConn.Close()
		}
		if p.shellConn != nil {
			_ = p.shellConn.Close()
		}
		p.wg.Wait()
		if p.localPort > 0 && adbClient != nil {
			rmCtx, rmCancel := context.WithTimeout(context.Background(), 3*time.Second)
			_ = adbClient.RemoveForward(rmCtx, serial, p.localPort)
			rmCancel()
		}
	})
}

// Session manages the lifecycle, live quality switching, H.264/PCM framing, and binary control
// injection of an active Scrcpy v2.7 session bound to a protocol.StreamPipe.
type Session struct {
	id                    string
	serial                string
	sdkInt                int
	disableAudio          bool
	audioFallbackDisabled atomic.Bool
	physWidth             uint16
	physHeight            uint16
	adb                   ADBTransport
	pipe                  protocol.StreamPipe
	serverJarPath         string
	onExit                func(err error)
	handshakeTimeout      time.Duration
	dialRetryInterval     time.Duration
	controlWriteTimeout   time.Duration
	firstFrameWait        time.Duration

	ctx    context.Context
	cancel context.CancelFunc

	pipeWriteMu sync.Mutex
	procMu      sync.Mutex
	ctrlMu      sync.Mutex

	stateMu          sync.RWMutex
	activeProc       *encoderProc
	currentQuality   protocol.QualityConfig
	preferredEncoder string
	codedWidth       uint16
	codedHeight      uint16
	lastLegacyMeta   protocol.ScreenMeta
	lastLegacyJPEG   []byte

	touchFallback         atomic.Bool
	touchFallbackNotified atomic.Bool
	onTouchFallback       func()
	aeroIMEActive         atomic.Bool
	prevIMEMu             sync.Mutex
	prevIME               string
	shellInputCh          chan shellInputTask
	qualityCh             chan protocol.QualityConfig
	clipSeq               atomic.Uint64

	stoppedByCaller atomic.Bool
	closeOnce       sync.Once
	sessionWG       sync.WaitGroup
}

type shellInputTask struct {
	rawCmd       string
	nonASCIIText string
}

type shellTouchTracker struct {
	active bool
	downX  int
	downY  int
	downAt time.Time
}

// StartSession pushes scrcpy-server v2.7, runs the non-deadlocking dual-socket handshake
// with 3-level encoder self-healing fallback, and starts bidirectional media/control loops.
func StartSession(ctx context.Context, cfg SessionConfig) (*Session, error) {
	if strings.TrimSpace(cfg.Serial) == "" {
		return nil, errors.New("scrcpy: device serial must not be empty")
	}
	if cfg.ADB == nil {
		return nil, errors.New("scrcpy: ADB transport must not be nil")
	}
	if cfg.Pipe == nil {
		return nil, errors.New("scrcpy: StreamPipe must not be nil")
	}

	jarPath := strings.TrimSpace(cfg.ServerJarPath)
	if jarPath == "" {
		mgr := cfg.Deps
		if mgr == nil {
			mgr = deps.NewManager()
		}
		resolved, err := mgr.ResolveScrcpyServer()
		if err != nil {
			return nil, fmt.Errorf("scrcpy: resolve server jar: %w", err)
		}
		jarPath = resolved
	}

	hsTimeout := cfg.HandshakeTimeout
	if hsTimeout <= 0 {
		hsTimeout = defaultHandshakeTimeout
	}
	retryInterval := cfg.DialRetryInterval
	if retryInterval <= 0 {
		retryInterval = defaultDialRetryInterval
	}
	ctrlWriteTimeout := cfg.ControlWriteTimeout
	if ctrlWriteTimeout <= 0 {
		ctrlWriteTimeout = defaultControlWriteTimeout
	}
	firstWait := cfg.FirstFrameWait
	if firstWait <= 0 {
		firstWait = defaultFirstFrameWait
	}

	quality := normalizeQualityConfig(cfg.Quality)
	sessCtx, sessCancel := context.WithCancel(context.Background())

	s := &Session{
		id:                  cfg.SessionID,
		serial:              cfg.Serial,
		sdkInt:              cfg.SDKInt,
		disableAudio:        cfg.DisableAudio,
		physWidth:           cfg.PhysicalWidth,
		physHeight:          cfg.PhysicalHeight,
		adb:                 cfg.ADB,
		pipe:                cfg.Pipe,
		serverJarPath:       jarPath,
		onExit:              cfg.OnExit,
		onTouchFallback:     cfg.OnTouchFallback,
		handshakeTimeout:    hsTimeout,
		dialRetryInterval:   retryInterval,
		controlWriteTimeout: ctrlWriteTimeout,
		firstFrameWait:      firstWait,
		ctx:                 sessCtx,
		cancel:              sessCancel,
		currentQuality:      quality,
		shellInputCh:        make(chan shellInputTask, 64),
		qualityCh:           make(chan protocol.QualityConfig, 1),
	}

	var (
		proc *encoderProc
		err  error
	)
	if s.sdkInt > 0 && s.sdkInt < 21 {
		proc, err = s.startLegacyScreencapProc(ctx)
	} else {
		proc, err = s.startEncoderWithFallback(ctx, quality)
		if err != nil && ctx.Err() == nil && s.ctx.Err() == nil {
			if legacyProc, legacyErr := s.startLegacyScreencapProc(ctx); legacyErr == nil {
				proc = legacyProc
				err = nil
			} else {
				err = fmt.Errorf("%w; level4-legacy-screencap: %v", err, legacyErr)
			}
		}
	}
	if err != nil {
		sessCancel()
		return nil, err
	}

	s.setActiveProc(proc, quality)
	s.launchProcLoops(proc)
	if s.touchFallback.Load() {
		s.notifyTouchFallback()
	}

	s.sessionWG.Add(3)
	go s.downstreamReadLoop()
	go s.qualityWorkerLoop()
	go s.shellInputWorkerLoop()

	// Non-blocking background activation of AeroTest's self-authored lightweight IME
	// (only when real Deps manager is provided; preserves zero-overhead unit test mocks).
	if cfg.Deps != nil {
		s.sessionWG.Add(1)
		go func(depsMgr *deps.Manager) {
			defer s.sessionWG.Done()
			apkPath, rErr := depsMgr.ResolveAeroTestIME()
			if rErr != nil {
				return
			}
			imeCtx, imeCancel := context.WithTimeout(s.ctx, 25*time.Second)
			defer imeCancel()
			prev, aErr := adb.ActivateAeroTestIME(imeCtx, s.adb, apkPath, s.serial)
			if aErr == nil {
				s.prevIMEMu.Lock()
				s.prevIME = prev
				s.prevIMEMu.Unlock()
				s.aeroIMEActive.Store(true)
			}
		}(cfg.Deps)
	}

	return s, nil
}

// IsTouchFallback returns true when downstream controls have self-healed to `adb shell input`
// (either due to Chinese-ROM INJECT_EVENTS SecurityException or Level 4 legacy screencap mode).
func (s *Session) IsTouchFallback() bool {
	return s.touchFallback.Load()
}

// AeroTestIMEActive reports whether AeroTest's self-authored Android IME is active on this session.
func (s *Session) AeroTestIMEActive() bool {
	return s.aeroIMEActive.Load()
}

func (s *Session) enableTouchFallback() {
	s.touchFallback.Store(true)
	s.notifyTouchFallback()
}

func (s *Session) notifyTouchFallback() {
	if s.touchFallbackNotified.CompareAndSwap(false, true) && s.onTouchFallback != nil {
		go s.onTouchFallback()
	}
}

// SetClipboard writes UTF-8 text to the Android clipboard via Scrcpy's Binder ClipboardManager
// control channel (paste=false), which does not require INJECT_EVENTS permission.
func (s *Session) SetClipboard(_ context.Context, text string) error {
	proc := s.getActiveProc()
	if proc == nil || proc.legacyMode || proc.stopping.Load() || proc.controlConn == nil {
		return errors.New("scrcpy: control clipboard channel unavailable")
	}
	seq := s.clipSeq.Add(1)
	pkt := EncodeScrcpySetClipboard(seq, false, text)
	return s.writeControlBytes(pkt)
}

// ID returns the session identifier.
func (s *Session) ID() string { return s.id }

// Serial returns the bound Android device serial.
func (s *Session) Serial() string { return s.serial }

// EncoderDesc returns the active encoder fallback level description (e.g. "level1-hw-baseline").
func (s *Session) EncoderDesc() string {
	s.stateMu.RLock()
	defer s.stateMu.RUnlock()
	if s.activeProc == nil {
		return ""
	}
	return s.activeProc.desc
}

// AudioActive reports whether Scrcpy v2.7 internal audio capture is currently streaming on this session.
func (s *Session) AudioActive() bool {
	s.stateMu.RLock()
	proc := s.activeProc
	s.stateMu.RUnlock()
	return proc != nil && proc.audioActive.Load()
}

// CurrentQuality returns the active quality configuration.
func (s *Session) CurrentQuality() protocol.QualityConfig {
	s.stateMu.RLock()
	defer s.stateMu.RUnlock()
	return s.currentQuality
}

// UpdateQuality restarts the underlying Scrcpy encoder process with new parameters while keeping
// the outer StreamPipe open so the client seamlessly transitions to the new resolution/bitrate.
func (s *Session) UpdateQuality(ctx context.Context, quality protocol.QualityConfig) error {
	if s.ctx.Err() != nil {
		return errors.New("scrcpy: session already closed")
	}
	norm := normalizeQualityConfig(quality)

	s.procMu.Lock()
	defer s.procMu.Unlock()

	if s.ctx.Err() != nil {
		return errors.New("scrcpy: session already closed")
	}

	s.stateMu.RLock()
	oldProc := s.activeProc
	isLegacy := oldProc != nil && oldProc.legacyMode
	s.stateMu.RUnlock()

	if isLegacy {
		s.stateMu.Lock()
		s.currentQuality = norm
		s.stateMu.Unlock()
		return nil
	}

	if oldProc != nil {
		oldProc.stop(s.adb, s.serial)
	}

	startCtx, cancelStart := mergeCancelContext(ctx, s.ctx)
	defer cancelStart()

	newProc, err := s.startEncoderWithFallback(startCtx, norm)
	if err != nil {
		go s.failUnexpected(fmt.Errorf("scrcpy live quality switch failed: %w", err))
		return err
	}

	s.setActiveProc(newProc, norm)
	s.launchProcLoops(newProc)
	return nil
}

func mergeCancelContext(primary, secondary context.Context) (context.Context, context.CancelFunc) {
	if primary == nil || primary == secondary {
		return secondary, func() {}
	}
	merged, cancel := context.WithCancel(primary)
	stop := context.AfterFunc(secondary, cancel)
	return merged, func() {
		stop()
		cancel()
	}
}

// RequestKeyframe refreshes the Scrcpy encoder at the current quality so a clean SPS/PPS + IDR
// keyframe sequence is emitted onto the StreamPipe immediately (or replays the latest JPEG in Level 4 mode).
func (s *Session) RequestKeyframe(ctx context.Context) error {
	s.stateMu.RLock()
	isLegacy := s.activeProc != nil && s.activeProc.legacyMode
	meta := s.lastLegacyMeta
	jpegBytes := s.lastLegacyJPEG
	s.stateMu.RUnlock()

	if isLegacy {
		if len(jpegBytes) == 0 {
			return nil
		}
		nowUs := nowMicros()
		if meta.CodedWidth > 0 && meta.CodedHeight > 0 {
			if err := s.sendPipeFrame(ctx, protocol.EncodeScreenMetaFrame(nowUs, meta)); err != nil {
				return err
			}
		}
		return s.sendPipeFrame(ctx, protocol.EncodeJPEGFrame(nowUs, jpegBytes))
	}
	return s.UpdateQuality(ctx, s.CurrentQuality())
}

// Stop terminates the Scrcpy process, closes both sockets and the StreamPipe, removes the ADB TCP
// forward, and waits for all background goroutines to exit cleanly.
func (s *Session) Stop() error {
	s.stoppedByCaller.Store(true)
	s.shutdown(nil)
	s.sessionWG.Wait()
	// Ensure any late IME activation finishes recording prevIME and restore synchronously before Stop returns.
	s.restorePrevIMESync()
	return nil
}

func (s *Session) restorePrevIMESync() {
	s.prevIMEMu.Lock()
	restoreIME := s.prevIME
	s.prevIME = ""
	s.prevIMEMu.Unlock()
	if restoreIME != "" {
		rCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		adb.RestoreIME(rCtx, s.adb, s.serial, restoreIME)
	}
}

func (s *Session) failUnexpected(err error) {
	if s.stoppedByCaller.Load() {
		return
	}
	s.shutdown(err)
}

func (s *Session) shutdown(unexpectedErr error) {
	s.closeOnce.Do(func() {
		s.cancel()

		s.procMu.Lock()
		s.stateMu.Lock()
		proc := s.activeProc
		s.activeProc = nil
		s.stateMu.Unlock()
		if proc != nil {
			proc.stop(s.adb, s.serial)
		}
		s.procMu.Unlock()

		_ = s.pipe.Close()

		// For unexpected exits (not Stop()), restore user's original IME asynchronously.
		// When Stop() is called, Stop() waits on sessionWG and restores synchronously so the
		// activation goroutine cannot race and leave the device stuck on headless AeroTestIME.
		if !s.stoppedByCaller.Load() {
			s.prevIMEMu.Lock()
			restoreIME := s.prevIME
			s.prevIME = ""
			s.prevIMEMu.Unlock()
			if restoreIME != "" {
				go func(prev string) {
					rCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
					defer cancel()
					adb.RestoreIME(rCtx, s.adb, s.serial, prev)
				}(restoreIME)
			}
		}

		if unexpectedErr != nil && !s.stoppedByCaller.Load() && s.onExit != nil {
			go s.onExit(unexpectedErr)
		}
	})
}

func (s *Session) setActiveProc(proc *encoderProc, quality protocol.QualityConfig) {
	s.stateMu.Lock()
	s.activeProc = proc
	s.currentQuality = quality
	s.codedWidth = proc.codedWidth
	s.codedHeight = proc.codedHeight
	s.stateMu.Unlock()
}

func (s *Session) setCodedDimensions(w, h uint16) {
	s.stateMu.Lock()
	s.codedWidth = w
	s.codedHeight = h
	s.stateMu.Unlock()
}

func (s *Session) getCodedDimensions() (uint16, uint16) {
	s.stateMu.RLock()
	defer s.stateMu.RUnlock()
	return s.codedWidth, s.codedHeight
}

func (s *Session) getActiveProc() *encoderProc {
	s.stateMu.RLock()
	defer s.stateMu.RUnlock()
	return s.activeProc
}

func normalizeQualityConfig(q protocol.QualityConfig) protocol.QualityConfig {
	def := protocol.ResolveQualityPreset(protocol.QualityHD)
	if q.MaxSize == 0 {
		q.MaxSize = def.MaxSize
	}
	q.MaxSize = protocol.AlignMacroblock16(q.MaxSize)
	if q.BitRate == 0 {
		q.BitRate = def.BitRate
	}
	if q.MaxFPS == 0 {
		q.MaxFPS = def.MaxFPS
	}
	return q
}

func buildEncoderFallbackSpecs(q protocol.QualityConfig, sdkInt int) []encoderAttemptSpec {
	aligned := protocol.AlignMacroblock16(q.MaxSize)
	swMaxSize := min(aligned, uint16(720))
	specs := []encoderAttemptSpec{
		{
			Name:              "level1-hw-baseline",
			MaxSize:           aligned,
			BitRate:           q.BitRate,
			MaxFPS:            q.MaxFPS,
			VideoCodecOptions: "i-frame-interval=2,profile=1",
		},
		{
			Name:    "level2-hw-default",
			MaxSize: aligned,
			BitRate: q.BitRate,
			MaxFPS:  q.MaxFPS,
		},
		{
			Name:         "level3-sw-omx",
			MaxSize:      swMaxSize,
			BitRate:      q.BitRate,
			MaxFPS:       q.MaxFPS,
			VideoEncoder: "OMX.google.h264.encoder",
		},
	}
	if sdkInt >= 29 {
		specs = append(specs, encoderAttemptSpec{
			Name:         "level3b-sw-c2",
			MaxSize:      swMaxSize,
			BitRate:      q.BitRate,
			MaxFPS:       q.MaxFPS,
			VideoEncoder: "c2.android.avc.encoder",
		})
	}
	return specs
}

type audioHandshakeError struct {
	err error
}

func (e *audioHandshakeError) Error() string {
	return e.err.Error()
}

func (e *audioHandshakeError) Unwrap() error {
	return e.err
}

func (s *Session) shouldEnableAudio() bool {
	return s.sdkInt >= 30 && !s.disableAudio && !s.audioFallbackDisabled.Load()
}

const staleScrcpyCleanupCmd = "pkill -f 'aerotest-scrcpy-server' 2>/dev/null || (ps -ef 2>/dev/null || ps -A -o PID,ARGS 2>/dev/null || ps 2>/dev/null) | while read -r line; do case \"$line\" in *aerotest-scrcpy-server*) set -- $line; case \"$1\" in ''|*[!0-9]*) [ -n \"$2\" ] && kill -9 \"$2\" 2>/dev/null ;; *) kill -9 \"$1\" 2>/dev/null ;; esac ;; esac; done; true"

// CleanupStaleScrcpyServers terminates only leftover `aerotest-scrcpy-server` processes on `serial`
// without affecting unrelated app_process helpers (such as yadb or uiautomator).
func CleanupStaleScrcpyServers(ctx context.Context, transport ADBTransport, serial string) error {
	if transport == nil || strings.TrimSpace(serial) == "" {
		return nil
	}
	cCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()

	conn, err := transport.OpenShellStream(cCtx, serial, staleScrcpyCleanupCmd)
	if err != nil {
		return err
	}
	defer conn.Close()

	stopWatch := context.AfterFunc(cCtx, func() { _ = conn.Close() })
	defer stopWatch()
	if dl, ok := cCtx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(conn, 4096))
	return nil
}

func (s *Session) cleanupStaleScrcpyServers(ctx context.Context) {
	_ = CleanupStaleScrcpyServers(ctx, s.adb, s.serial)
}

func (s *Session) startEncoderWithFallback(ctx context.Context, q protocol.QualityConfig) (*encoderProc, error) {
	specs := buildEncoderFallbackSpecs(q, s.sdkInt)
	s.stateMu.RLock()
	prefName := s.preferredEncoder
	s.stateMu.RUnlock()
	if prefName != "" {
		specs = prioritizeEncoderSpec(specs, prefName)
	}
	wantAudio := s.shouldEnableAudio()
	var errs []string
	triedHW := false
	cleanedStale := false

	for _, spec := range specs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if err := s.ctx.Err(); err != nil {
			return nil, err
		}

		isSW := spec.VideoEncoder != ""
		if isSW && triedHW && !cleanedStale {
			cleanedStale = true
			s.cleanupStaleScrcpyServers(ctx)
		}
		if !isSW {
			triedHW = true
		}

		if wantAudio {
			proc, err := s.tryStartSingleEncoder(ctx, spec, true)
			if err == nil {
				s.stateMu.Lock()
				s.preferredEncoder = spec.Name
				s.stateMu.Unlock()
				return proc, nil
			}
			if ctx.Err() != nil || s.ctx.Err() != nil {
				return nil, err
			}
			var audioErr *audioHandshakeError
			if errors.As(err, &audioErr) {
				s.audioFallbackDisabled.Store(true)
				wantAudio = false
				proc2, err2 := s.tryStartSingleEncoder(ctx, spec, false)
				if err2 == nil {
					s.stateMu.Lock()
					s.preferredEncoder = spec.Name
					s.stateMu.Unlock()
					return proc2, nil
				}
				errs = append(errs, fmt.Sprintf("%s: %v (audio-fallback: %v)", spec.Name, err2, audioErr.err))
				continue
			}
			errs = append(errs, fmt.Sprintf("%s: %v", spec.Name, err))
			continue
		}

		proc, err := s.tryStartSingleEncoder(ctx, spec, false)
		if err == nil {
			s.stateMu.Lock()
			s.preferredEncoder = spec.Name
			s.stateMu.Unlock()
			return proc, nil
		}
		errs = append(errs, fmt.Sprintf("%s: %v", spec.Name, err))
	}
	if triedHW && !cleanedStale {
		s.cleanupStaleScrcpyServers(ctx)
	}
	return nil, fmt.Errorf("scrcpy all encoder levels failed on %s (%s)", s.serial, strings.Join(errs, "; "))
}

func prioritizeEncoderSpec(specs []encoderAttemptSpec, preferredName string) []encoderAttemptSpec {
	idx := -1
	for i, sp := range specs {
		if sp.Name == preferredName {
			idx = i
			break
		}
	}
	if idx <= 0 {
		return specs
	}
	reordered := make([]encoderAttemptSpec, 0, len(specs))
	reordered = append(reordered, specs[idx])
	reordered = append(reordered, specs[:idx]...)
	reordered = append(reordered, specs[idx+1:]...)
	return reordered
}

func (s *Session) tryStartSingleEncoder(parentCtx context.Context, spec encoderAttemptSpec, enableAudio bool) (*encoderProc, error) {
	scid, err := randomSCID31()
	if err != nil {
		return nil, err
	}
	scidHex := fmt.Sprintf("%08x", scid)
	abstractName := "scrcpy_" + scidHex
	// Use a per-attempt scid-scoped JAR path so Scrcpy's async CleanUp.unlinkSelf() from a
	// failed fallback level or previous quality switch never unlinks the newly pushed JAR.
	remoteJarPath := fmt.Sprintf("/data/local/tmp/aerotest-scrcpy-server-%s.jar", scidHex)

	// Mode 0444 (read-only) complies with Android 14–16 Safer Dynamic Code Loading.
	if err := s.adb.PushFile(parentCtx, s.serial, s.serverJarPath, remoteJarPath, 0o444); err != nil {
		return nil, fmt.Errorf("push server jar to %s: %w", s.serial, err)
	}
	removePreShellJar := func() {
		rmCtx, rmCancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer rmCancel()
		if conn, rmErr := s.adb.OpenShellStream(rmCtx, s.serial, "rm -f "+remoteJarPath); rmErr == nil {
			_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
			_, _ = io.Copy(io.Discard, conn)
			_ = conn.Close()
		}
	}

	directDialer, useDirectService := s.adb.(DeviceServiceDialer)
	var localPort int
	if !useDirectService {
		localPort, err = s.allocateAndForwardPort(parentCtx, abstractName)
		if err != nil {
			removePreShellJar()
			return nil, err
		}
	}

	procCtx, procCancel := context.WithCancel(s.ctx)
	stopParentWatch := context.AfterFunc(parentCtx, procCancel)
	defer stopParentWatch()

	shellLog := &cappedLogBuffer{
		onSecurityDenied: func() {
			s.enableTouchFallback()
		},
	}
	shellDone := make(chan struct{})

	proc := &encoderProc{
		ctx:        procCtx,
		cancel:     procCancel,
		desc:       spec.Name,
		localPort:  localPort,
		metaSentCh: make(chan struct{}),
		shellDone:  shellDone,
		shellLog:   shellLog,
	}

	cleanupFailed := func() {
		proc.stop(s.adb, s.serial)
	}

	hsDeadline := time.Now().Add(s.handshakeTimeout)
	if dl, ok := parentCtx.Deadline(); ok && dl.Before(hsDeadline) {
		hsDeadline = dl
	}
	hsRem := time.Until(hsDeadline)
	if hsRem <= 0 {
		cleanupFailed()
		removePreShellJar()
		return nil, fmt.Errorf("scrcpy handshake deadline exceeded before launch on %s", s.serial)
	}
	hsTimer := time.AfterFunc(hsRem+50*time.Millisecond, procCancel)
	defer hsTimer.Stop()

	launchCmd := buildScrcpyLaunchCommand(remoteJarPath, scidHex, spec, enableAudio)
	shellConn, err := s.adb.OpenShellStream(procCtx, s.serial, launchCmd)
	if err != nil {
		cleanupFailed()
		removePreShellJar()
		return nil, fmt.Errorf("open app_process stream: %w", err)
	}
	proc.shellConn = shellConn

	proc.wg.Add(1)
	go func() {
		defer proc.wg.Done()
		defer close(shellDone)
		_, _ = io.Copy(shellLog, shellConn)
	}()

	targetAddr := fmt.Sprintf("127.0.0.1:%d", localPort)
	targetService := "localabstract:" + abstractName

	dialScrcpyStream := func(timeout time.Duration) (net.Conn, error) {
		if useDirectService {
			// Pass procCtx (which carries no deadline) so trackedConn stays open for the lifetime
			// of encoderProc without leaving a short dial deadline on the upgraded stream.
			return directDialer.DialDeviceService(procCtx, s.serial, targetService)
		}
		d := net.Dialer{Timeout: timeout}
		return d.DialContext(parentCtx, "tcp", targetAddr)
	}

	wrapPreAudioErr := func(baseErr error) error {
		if enableAudio {
			return &audioHandshakeError{err: baseErr}
		}
		return baseErr
	}

	// Step 1: Retry dialing videoConn until scrcpy-server writes the 0x00 dummy byte.
	var videoConn net.Conn
	var audioConn net.Conn
	var controlConn net.Conn
	for {
		if err := parentCtx.Err(); err != nil {
			cleanupFailed()
			return nil, err
		}
		if err := s.ctx.Err(); err != nil {
			cleanupFailed()
			return nil, err
		}
		now := time.Now()
		if !now.Before(hsDeadline) {
			logTail := shellLog.String()
			cleanupFailed()
			return nil, wrapPreAudioErr(fmt.Errorf("timed out waiting for video dummy byte (log: %s)", logTail))
		}

		dialTimeout := 300 * time.Millisecond
		if rem := time.Until(hsDeadline); rem < dialTimeout {
			dialTimeout = rem
		}
		vc, dialErr := dialScrcpyStream(dialTimeout)
		if dialErr != nil {
			if isChanClosed(shellDone) {
				logTail := shellLog.String()
				cleanupFailed()
				return nil, wrapPreAudioErr(fmt.Errorf("app_process exited before socket bind: %v (log: %s)", dialErr, logTail))
			}
			if err := sleepWithContext(parentCtx, s.dialRetryInterval); err != nil {
				cleanupFailed()
				return nil, err
			}
			continue
		}

		readWait := 250 * time.Millisecond
		if rem := time.Until(hsDeadline); rem < readWait {
			readWait = rem
		}
		_ = vc.SetReadDeadline(time.Now().Add(readWait))
		var dummy [1]byte
		_, readErr := io.ReadFull(vc, dummy[:])
		_ = vc.SetReadDeadline(time.Time{})
		if readErr != nil {
			_ = vc.Close()
			if isChanClosed(shellDone) {
				logTail := shellLog.String()
				cleanupFailed()
				return nil, wrapPreAudioErr(fmt.Errorf("app_process exited during dummy read: %v (log: %s)", readErr, logTail))
			}
			if err := sleepWithContext(parentCtx, s.dialRetryInterval); err != nil {
				cleanupFailed()
				return nil, err
			}
			continue
		}
		if dummy[0] != 0x00 {
			_ = vc.Close()
			cleanupFailed()
			return nil, wrapPreAudioErr(fmt.Errorf("unexpected video dummy byte 0x%02x", dummy[0]))
		}

		// Step 2 (CRITICAL): Immediately dial audioConn (when enableAudio) and controlConn BEFORE reading 64-byte device meta!
		// Scrcpy v2.7 DesktopConnection.open() blocks in localServerSocket.accept() for audioSocket (when audio=true)
		// and then controlSocket right after sending the single dummy byte on videoSocket.
		// Neither audioConn nor controlConn sends a dummy byte.
		var ac net.Conn
		if enableAudio {
			audioDialTimeout := 300 * time.Millisecond
			if rem := time.Until(hsDeadline); rem > audioDialTimeout {
				audioDialTimeout = rem
			}
			var audioDialErr error
			ac, audioDialErr = dialScrcpyStream(audioDialTimeout)
			if audioDialErr != nil {
				_ = vc.Close()
				cleanupFailed()
				return nil, &audioHandshakeError{err: fmt.Errorf("dial audio socket: %w", audioDialErr)}
			}
		}

		ctrlDialTimeout := 300 * time.Millisecond
		if rem := time.Until(hsDeadline); rem > ctrlDialTimeout {
			ctrlDialTimeout = rem
		}
		cc, ctrlDialErr := dialScrcpyStream(ctrlDialTimeout)
		if ctrlDialErr != nil {
			_ = vc.Close()
			if ac != nil {
				_ = ac.Close()
			}
			cleanupFailed()
			return nil, wrapPreAudioErr(fmt.Errorf("dial control socket: %w", ctrlDialErr))
		}

		videoConn = vc
		audioConn = ac
		controlConn = cc
		break
	}

	if !hsTimer.Stop() {
		_ = videoConn.Close()
		if audioConn != nil {
			_ = audioConn.Close()
		}
		_ = controlConn.Close()
		cleanupFailed()
		return nil, wrapPreAudioErr(fmt.Errorf("timed out waiting for scrcpy socket handshake (log: %s)", shellLog.String()))
	}

	proc.videoConn = videoConn
	proc.audioConn = audioConn
	proc.controlConn = controlConn

	type audioHeaderResult struct {
		codecID uint32
		err     error
	}
	var audioHdrCh chan audioHeaderResult
	if enableAudio && audioConn != nil {
		audioHdrCh = make(chan audioHeaderResult, 1)
		audioWait := max(200*time.Millisecond, s.firstFrameWait*3)
		audioDeadline := time.Now().Add(audioWait)
		if hsDeadline.Before(audioDeadline) {
			audioDeadline = hsDeadline
		}
		proc.wg.Add(1)
		go func(ac net.Conn, dl time.Time) {
			defer proc.wg.Done()
			_ = ac.SetReadDeadline(dl)
			var hdr [4]byte
			_, rErr := io.ReadFull(ac, hdr[:])
			_ = ac.SetReadDeadline(time.Time{})
			if rErr != nil {
				audioHdrCh <- audioHeaderResult{err: rErr}
				return
			}
			audioHdrCh <- audioHeaderResult{codecID: binary.BigEndian.Uint32(hdr[:])}
		}(audioConn, audioDeadline)
	}

	wrapIfAudioUnconfirmed := func(vErr error) error {
		if audioHdrCh == nil {
			return vErr
		}
		select {
		case aRes := <-audioHdrCh:
			if aRes.err == nil && (aRes.codecID == scrcpyAudioCodecIDRAW || aRes.codecID == scrcpyAudioStreamDisabled || aRes.codecID == scrcpyAudioStreamError) {
				return vErr
			}
		default:
		}
		return &audioHandshakeError{err: vErr}
	}

	// Step 3: Read 64-byte device name and 12-byte video codec meta on videoConn.
	_ = videoConn.SetReadDeadline(hsDeadline)
	var devMeta [64]byte
	if _, err := io.ReadFull(videoConn, devMeta[:]); err != nil {
		logTail := shellLog.String()
		cleanupFailed()
		return nil, wrapIfAudioUnconfirmed(fmt.Errorf("read 64-byte device meta: %w (log: %s)", err, logTail))
	}

	var codecMeta [12]byte
	if _, err := io.ReadFull(videoConn, codecMeta[:]); err != nil {
		logTail := shellLog.String()
		cleanupFailed()
		return nil, wrapIfAudioUnconfirmed(fmt.Errorf("read 12-byte codec meta: %w (log: %s)", err, logTail))
	}
	_ = videoConn.SetReadDeadline(time.Time{})

	if audioHdrCh != nil {
		aRes := <-audioHdrCh
		if aRes.err != nil {
			logTail := shellLog.String()
			cleanupFailed()
			return nil, &audioHandshakeError{
				err: fmt.Errorf("read 4-byte audio codec meta: %w (log: %s)", aRes.err, logTail),
			}
		}
		switch aRes.codecID {
		case scrcpyAudioCodecIDRAW:
			proc.audioActive.Store(true)
		case scrcpyAudioStreamDisabled, scrcpyAudioStreamError:
			// Device OS disabled or rejected internal audio capture (0x00000000 / 0x00000001):
			// close audioConn cleanly and proceed with video + control with zero impact.
			_ = audioConn.Close()
			proc.audioConn = nil
			proc.audioActive.Store(false)
		default:
			logTail := shellLog.String()
			cleanupFailed()
			return nil, &audioHandshakeError{
				err: fmt.Errorf("unexpected scrcpy audio codec header 0x%08x (log: %s)", aRes.codecID, logTail),
			}
		}
	}

	codecID := binary.BigEndian.Uint32(codecMeta[0:4])
	codedW := binary.BigEndian.Uint32(codecMeta[4:8])
	codedH := binary.BigEndian.Uint32(codecMeta[8:12])
	if codecID != scrcpyCodecIDH264 || codedW == 0 || codedW > 0xFFFF || codedH == 0 || codedH > 0xFFFF {
		logTail := shellLog.String()
		cleanupFailed()
		return nil, fmt.Errorf("invalid codec meta id=0x%08x size=%dx%d (log: %s)", codecID, codedW, codedH, logTail)
	}
	proc.codedWidth = uint16(codedW)
	proc.codedHeight = uint16(codedH)

	// Step 4: Probe first video packet (within firstFrameWait) so MediaCodec.configure() crashes
	// that happen right AFTER Streamer.writeVideoHeader() are caught and trigger fallback cleanly!
	_ = videoConn.SetReadDeadline(time.Now().Add(s.firstFrameWait))
	var firstHdr [12]byte
	nHdr, firstErr := io.ReadFull(videoConn, firstHdr[:])
	_ = videoConn.SetReadDeadline(time.Time{})

	if firstErr == nil {
		pkt, pktErr := readVideoPayloadFromHeader(videoConn, firstHdr, hsDeadline)
		if pktErr != nil {
			logTail := shellLog.String()
			cleanupFailed()
			return nil, fmt.Errorf("read initial video packet payload: %w (log: %s)", pktErr, logTail)
		}
		proc.firstPacket = pkt
	} else if isNetTimeout(firstErr) && !isChanClosed(shellDone) {
		if nHdr > 0 {
			// Finish reading the partially arrived 12-byte frame header so stream framing stays aligned.
			_ = videoConn.SetReadDeadline(hsDeadline)
			_, restErr := io.ReadFull(videoConn, firstHdr[nHdr:])
			_ = videoConn.SetReadDeadline(time.Time{})
			if restErr != nil {
				logTail := shellLog.String()
				cleanupFailed()
				return nil, fmt.Errorf("complete partial initial frame header: %w (log: %s)", restErr, logTail)
			}
			pkt, pktErr := readVideoPayloadFromHeader(videoConn, firstHdr, hsDeadline)
			if pktErr != nil {
				logTail := shellLog.String()
				cleanupFailed()
				return nil, fmt.Errorf("read initial video payload after partial header: %w (log: %s)", pktErr, logTail)
			}
			proc.firstPacket = pkt
		}
		// If nHdr == 0 and shell is still alive, encoder initialized cleanly (e.g. phone screen is asleep).
	} else {
		logTail := shellLog.String()
		cleanupFailed()
		return nil, fmt.Errorf("encoder stream closed before first frame: %v (log: %s)", firstErr, logTail)
	}

	if !stopParentWatch() {
		cleanupFailed()
		if err := parentCtx.Err(); err != nil {
			return nil, err
		}
		return nil, procCtx.Err()
	}

	return proc, nil
}

func readVideoPayloadFromHeader(r net.Conn, hdr [12]byte, deadline time.Time) (*rawVideoPacket, error) {
	ptsAndFlags := binary.BigEndian.Uint64(hdr[0:8])
	packetSize := binary.BigEndian.Uint32(hdr[8:12])
	if packetSize > maxScrcpyVideoPacketBytes {
		return nil, fmt.Errorf("scrcpy packet size %d exceeds maximum %d", packetSize, maxScrcpyVideoPacketBytes)
	}
	payload := make([]byte, packetSize)
	if packetSize > 0 {
		_ = r.SetReadDeadline(deadline)
		_, err := io.ReadFull(r, payload)
		_ = r.SetReadDeadline(time.Time{})
		if err != nil {
			return nil, err
		}
	}
	return &rawVideoPacket{
		ptsAndFlags: ptsAndFlags,
		payload:     payload,
	}, nil
}

func (s *Session) launchProcLoops(proc *encoderProc) {
	if proc.legacyMode {
		proc.wg.Add(1)
		go s.legacyScreencapLoop(proc)
		return
	}
	proc.wg.Add(2)
	go s.videoReadLoop(proc)
	go s.controlReadLoop(proc)
	if proc.audioActive.Load() && proc.audioConn != nil {
		proc.wg.Add(1)
		go s.audioReadLoop(proc)
	}
}

func (s *Session) startLegacyScreencapProc(parentCtx context.Context) (*encoderProc, error) {
	firstJPEG, w, h, err := s.captureSingleScreencapJPEG(parentCtx)
	if err != nil {
		return nil, err
	}
	s.touchFallback.Store(true)

	procCtx, procCancel := context.WithCancel(s.ctx)
	return &encoderProc{
		ctx:         procCtx,
		cancel:      procCancel,
		desc:        legacyScreencapDesc,
		legacyMode:  true,
		codedWidth:  w,
		codedHeight: h,
		firstJPEG:   firstJPEG,
	}, nil
}

func (s *Session) captureSingleScreencapJPEG(parentCtx context.Context) ([]byte, uint16, uint16, error) {
	timeout := max(3*time.Second, s.handshakeTimeout)
	capCtx, cancel := context.WithTimeout(parentCtx, timeout)
	defer cancel()

	conn, err := s.adb.OpenShellStream(capCtx, s.serial, "screencap -p")
	if err != nil {
		return nil, 0, 0, fmt.Errorf("adb screencap -p open on %s: %w", s.serial, err)
	}
	defer conn.Close()

	stopWatch := context.AfterFunc(capCtx, func() {
		_ = conn.Close()
	})
	defer stopWatch()
	if dl, ok := capCtx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	}

	raw, err := io.ReadAll(io.LimitReader(conn, maxLegacyScreencapBytes+1))
	if err != nil {
		if capCtx.Err() != nil {
			return nil, 0, 0, fmt.Errorf("adb screencap -p timeout on %s: %w", s.serial, capCtx.Err())
		}
		return nil, 0, 0, fmt.Errorf("adb screencap -p read on %s: %w", s.serial, err)
	}
	if len(raw) == 0 {
		return nil, 0, 0, fmt.Errorf("adb screencap -p returned empty output on %s", s.serial)
	}
	if len(raw) > maxLegacyScreencapBytes {
		return nil, 0, 0, fmt.Errorf("adb screencap -p exceeded %d bytes on %s", maxLegacyScreencapBytes, s.serial)
	}

	return transcodeScreencapToJPEG(raw)
}

func transcodeScreencapToJPEG(raw []byte) ([]byte, uint16, uint16, error) {
	// Normalize Android 4.4 / 5.0 PTY ONLCR (`\n -> \r\n`) corruption in PNG signature (`\x89PNG\r\r\n\x1a\r\n`).
	if crlfIdx := bytes.Index(raw, []byte{0x89, 'P', 'N', 'G', '\r', '\r', '\n'}); crlfIdx >= 0 {
		raw = bytes.ReplaceAll(raw[crlfIdx:], []byte("\r\n"), []byte("\n"))
	} else if pngIdx := bytes.Index(raw, []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}); pngIdx > 0 {
		raw = raw[pngIdx:]
	}

	if bytes.HasPrefix(raw, []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}) {
		img, err := png.Decode(bytes.NewReader(raw))
		if err != nil {
			return nil, 0, 0, fmt.Errorf("decode screencap PNG: %w", err)
		}
		b := img.Bounds()
		w, h := b.Dx(), b.Dy()
		if w <= 0 || h <= 0 || w > 0xFFFF || h > 0xFFFF {
			return nil, 0, 0, fmt.Errorf("invalid screencap PNG dimensions %dx%d", w, h)
		}
		var out bytes.Buffer
		if err := jpeg.Encode(&out, img, &jpeg.Options{Quality: legacyJPEGQuality}); err != nil {
			return nil, 0, 0, fmt.Errorf("encode screencap JPEG: %w", err)
		}
		return out.Bytes(), uint16(w), uint16(h), nil
	}

	if soi := bytes.Index(raw, []byte{0xff, 0xd8}); soi >= 0 {
		cand := raw[soi:]
		if cfg, err := jpeg.DecodeConfig(bytes.NewReader(cand)); err == nil && cfg.Width > 0 && cfg.Height > 0 && cfg.Width <= 0xFFFF && cfg.Height <= 0xFFFF {
			return cand, uint16(cfg.Width), uint16(cfg.Height), nil
		}
	}

	return nil, 0, 0, errors.New("screencap output is not a valid PNG or JPEG image")
}

func (s *Session) legacyScreencapLoop(proc *encoderProc) {
	defer proc.wg.Done()

	var lastMeta protocol.ScreenMeta
	emitLegacy := func(jpegBytes []byte, codedW, codedH uint16) error {
		physW, physH := s.effectivePhysicalSize(codedW, codedH)
		rot := inferRotation(codedW, codedH, physW, physH)
		meta := protocol.ScreenMeta{
			Rotation:       rot,
			CodedWidth:     codedW,
			CodedHeight:    codedH,
			PhysicalWidth:  physW,
			PhysicalHeight: physH,
		}
		s.setCodedDimensions(codedW, codedH)
		s.stateMu.Lock()
		s.lastLegacyMeta = meta
		s.lastLegacyJPEG = bytes.Clone(jpegBytes)
		s.stateMu.Unlock()

		nowUs := nowMicros()
		if meta != lastMeta {
			lastMeta = meta
			if err := s.sendPipeFrame(proc.ctx, protocol.EncodeScreenMetaFrame(nowUs, meta)); err != nil {
				return err
			}
		}
		return s.sendPipeFrame(proc.ctx, protocol.EncodeJPEGFrame(nowUs, jpegBytes))
	}

	if len(proc.firstJPEG) > 0 {
		first := proc.firstJPEG
		proc.firstJPEG = nil
		if err := emitLegacy(first, proc.codedWidth, proc.codedHeight); err != nil {
			if !proc.stopping.Load() && s.ctx.Err() == nil {
				go s.failUnexpected(fmt.Errorf("send initial legacy screencap frame: %w", err))
			}
			return
		}
	}

	consecutiveFailures := 0
	for {
		if proc.stopping.Load() || proc.ctx.Err() != nil {
			return
		}
		q := s.CurrentQuality()
		fps := int(q.MaxFPS)
		if fps <= 0 || fps > 12 {
			fps = 10
		}
		interval := time.Second / time.Duration(fps)
		if err := sleepWithContext(proc.ctx, interval); err != nil {
			return
		}

		t0 := time.Now()
		jpegBytes, w, h, capErr := s.captureSingleScreencapJPEG(proc.ctx)
		if capErr != nil {
			if proc.stopping.Load() || proc.ctx.Err() != nil {
				return
			}
			consecutiveFailures++
			if consecutiveFailures >= 5 {
				go s.failUnexpected(fmt.Errorf("legacy screencap stream lost on %s: %w", s.serial, capErr))
				return
			}
			continue
		}
		consecutiveFailures = 0
		if err := emitLegacy(jpegBytes, w, h); err != nil {
			if !proc.stopping.Load() && proc.ctx.Err() == nil {
				go s.failUnexpected(fmt.Errorf("send legacy screencap frame: %w", err))
			}
			return
		}
		_ = t0
	}
}

func (s *Session) videoReadLoop(proc *encoderProc) {
	defer proc.wg.Done()
	var metaCloseOnce sync.Once
	signalMetaSent := func() {
		if proc.metaSentCh != nil {
			metaCloseOnce.Do(func() { close(proc.metaSentCh) })
		}
	}
	defer signalMetaSent()

	curCodedW := proc.codedWidth
	curCodedH := proc.codedHeight
	physW, physH := s.effectivePhysicalSize(curCodedW, curCodedH)
	rotation := inferRotation(curCodedW, curCodedH, physW, physH)

	// Always emit 0x04 SCREEN_META first for this encoder stream.
	initMeta := protocol.EncodeScreenMetaFrame(nowMicros(), protocol.ScreenMeta{
		Rotation:       rotation,
		CodedWidth:     curCodedW,
		CodedHeight:    curCodedH,
		PhysicalWidth:  physW,
		PhysicalHeight: physH,
	})
	if err := s.sendPipeFrame(proc.ctx, initMeta); err != nil {
		if !proc.stopping.Load() && s.ctx.Err() == nil {
			go s.failUnexpected(fmt.Errorf("send initial SCREEN_META: %w", err))
		}
		return
	}
	signalMetaSent()

	emitPacket := func(ptsAndFlags uint64, payload []byte) error {
		if len(payload) == 0 {
			return nil
		}
		isConfig := (ptsAndFlags & (uint64(1) << 63)) != 0
		isKeyFrame := (ptsAndFlags & (uint64(1) << 62)) != 0
		pts := ptsAndFlags &^ ((uint64(1) << 63) | (uint64(1) << 62))

		if isConfig {
			if spsW, spsH, ok := ParseH264SPSDimensions(payload); ok && spsW > 0 && spsH > 0 {
				if spsW != curCodedW || spsH != curCodedH {
					curCodedW = spsW
					curCodedH = spsH
					s.setCodedDimensions(curCodedW, curCodedH)
					rotation = inferRotation(curCodedW, curCodedH, physW, physH)
					rotMeta := protocol.EncodeScreenMetaFrame(nowMicros(), protocol.ScreenMeta{
						Rotation:       rotation,
						CodedWidth:     curCodedW,
						CodedHeight:    curCodedH,
						PhysicalWidth:  physW,
						PhysicalHeight: physH,
					})
					if err := s.sendPipeFrame(proc.ctx, rotMeta); err != nil {
						return err
					}
				}
			}
			return s.sendPipeFrame(proc.ctx, protocol.EncodeVideoFrame(protocol.FrameVideoConfig, rotation, nowMicros(), payload))
		}
		if isKeyFrame {
			return s.sendPipeFrame(proc.ctx, protocol.EncodeVideoFrame(protocol.FrameVideoKeyframe, 1, pts, payload))
		}
		return s.sendPipeFrame(proc.ctx, protocol.EncodeVideoFrame(protocol.FrameVideoPFrame, 0, pts, payload))
	}

	if proc.firstPacket != nil {
		pkt := proc.firstPacket
		proc.firstPacket = nil
		if err := emitPacket(pkt.ptsAndFlags, pkt.payload); err != nil {
			if !proc.stopping.Load() && s.ctx.Err() == nil {
				go s.failUnexpected(fmt.Errorf("send first video frame: %w", err))
			}
			return
		}
	}

	var hdr [12]byte
	for {
		if _, err := io.ReadFull(proc.videoConn, hdr[:]); err != nil {
			if proc.stopping.Load() || s.ctx.Err() != nil {
				return
			}
			go s.failUnexpected(fmt.Errorf("scrcpy video stream ended: %w", err))
			return
		}

		ptsAndFlags := binary.BigEndian.Uint64(hdr[0:8])
		packetSize := binary.BigEndian.Uint32(hdr[8:12])
		if packetSize > maxScrcpyVideoPacketBytes {
			if !proc.stopping.Load() && s.ctx.Err() == nil {
				go s.failUnexpected(fmt.Errorf("scrcpy video packet size %d exceeds 16MiB limit", packetSize))
			}
			return
		}
		if packetSize == 0 {
			continue
		}

		payload := make([]byte, packetSize)
		if _, err := io.ReadFull(proc.videoConn, payload); err != nil {
			if proc.stopping.Load() || s.ctx.Err() != nil {
				return
			}
			go s.failUnexpected(fmt.Errorf("scrcpy video payload read failed: %w", err))
			return
		}

		if err := emitPacket(ptsAndFlags, payload); err != nil {
			if proc.stopping.Load() || s.ctx.Err() != nil {
				return
			}
			go s.failUnexpected(fmt.Errorf("stream pipe send video frame failed: %w", err))
			return
		}
	}
}

func (s *Session) audioReadLoop(proc *encoderProc) {
	defer proc.wg.Done()
	defer func() {
		proc.audioActive.Store(false)
		if proc.audioConn != nil {
			_ = proc.audioConn.Close()
		}
	}()

	// Wait for 0x04 SCREEN_META to be emitted first on StreamPipe so initial frame ordering stays deterministic.
	if proc.metaSentCh != nil {
		select {
		case <-proc.metaSentCh:
		case <-proc.ctx.Done():
			return
		}
	}

	audioCfg := protocol.EncodeAudioConfigFrame(nowMicros(), protocol.AudioConfig{
		SampleRate: defaultAudioSampleRate,
		Channels:   defaultAudioChannels,
		Codec:      protocol.AudioCodecPCMS16LE,
	})
	if err := s.sendPipeFrame(proc.ctx, audioCfg); err != nil {
		return
	}

	var hdr [12]byte
	for {
		if _, err := io.ReadFull(proc.audioConn, hdr[:]); err != nil {
			// Audio EOF/error exits cleanly without tearing down the active video/control session.
			return
		}
		ptsAndFlags := binary.BigEndian.Uint64(hdr[0:8])
		packetSize := binary.BigEndian.Uint32(hdr[8:12])
		if packetSize > maxScrcpyAudioPacketBytes {
			return
		}
		if packetSize == 0 {
			continue
		}

		payload := make([]byte, packetSize)
		if _, err := io.ReadFull(proc.audioConn, payload); err != nil {
			return
		}
		// Skip config packets if any; raw s16le PCM uses unflagged PTS frames.
		if (ptsAndFlags & (uint64(1) << 63)) != 0 {
			continue
		}
		ptsUs := ptsAndFlags & ((uint64(1) << 62) - 1)
		if err := s.sendPipeFrame(proc.ctx, protocol.EncodeAudioPacketFrame(ptsUs, payload)); err != nil {
			return
		}
	}
}

func (s *Session) controlReadLoop(proc *encoderProc) {
	defer proc.wg.Done()

	for {
		msg, err := ReadScrcpyDeviceMessage(proc.controlConn)
		if err != nil {
			return
		}
		if msg.Type == DeviceMsgClipboard {
			frame := protocol.EncodeClipboardEventFrame(nowMicros(), msg.ClipboardText)
			if sendErr := s.sendPipeFrame(proc.ctx, frame); sendErr != nil {
				return
			}
		}
	}
}

func (s *Session) qualityWorkerLoop() {
	defer s.sessionWG.Done()
	for {
		select {
		case <-s.ctx.Done():
			return
		case q := <-s.qualityCh:
			_ = s.UpdateQuality(s.ctx, q)
		}
	}
}

func (s *Session) enqueueQualityUpdate(q protocol.QualityConfig) {
	// Replace any pending unstarted quality request with the latest one.
	select {
	case <-s.qualityCh:
	default:
	}
	select {
	case s.qualityCh <- q:
	case <-s.ctx.Done():
	}
}

func (s *Session) downstreamReadLoop() {
	defer s.sessionWG.Done()

	var shellTouch shellTouchTracker

	for {
		raw, err := s.pipe.RecvBinaryFrame(s.ctx)
		if err != nil {
			if s.ctx.Err() != nil || s.stoppedByCaller.Load() {
				return
			}
			s.failUnexpected(fmt.Errorf("stream pipe closed: %w", err))
			return
		}

		hdr, payload, decErr := protocol.DecodeFrame(raw)
		if decErr != nil {
			continue
		}

		switch hdr.Type {
		case protocol.FramePing:
			_ = s.sendPipeFrame(s.ctx, protocol.EncodePongFrame(hdr.TimestampUs))

		case protocol.FrameSetQuality:
			q, err := protocol.DecodeSetQuality(hdr, payload)
			if err == nil {
				s.enqueueQualityUpdate(q)
			}

		case protocol.FrameTouchEvent:
			ev, err := protocol.DecodeTouchEvent(hdr, payload)
			if err == nil {
				if ev.ScreenWidth == 0 || ev.ScreenHeight == 0 {
					cw, ch := s.getCodedDimensions()
					ev.ScreenWidth, ev.ScreenHeight = cw, ch
				}
				// Always track DOWN/UP coordinates so if INJECT_EVENTS SecurityException is detected on DOWN,
				// the corresponding UP seamlessly fires `adb shell input tap` without dropping the user's tap!
				fallbackCmd := s.trackShellFallbackTouch(&shellTouch, ev)
				if s.touchFallback.Load() {
					if fallbackCmd != "" {
						s.enqueueShellInput(fallbackCmd)
					}
				} else {
					pkt := EncodeScrcpyTouch(ev)
					if wErr := s.writeControlBytes(pkt[:]); wErr != nil && s.touchFallback.Load() && fallbackCmd != "" {
						s.enqueueShellInput(fallbackCmd)
					}
				}
			}

		case protocol.FrameScrollEvent:
			ev, err := protocol.DecodeScrollEvent(hdr, payload)
			if err == nil {
				if ev.ScreenWidth == 0 || ev.ScreenHeight == 0 {
					cw, ch := s.getCodedDimensions()
					ev.ScreenWidth, ev.ScreenHeight = cw, ch
				}
				if s.touchFallback.Load() {
					if cmd := s.buildShellScrollCmd(ev); cmd != "" {
						s.enqueueShellInput(cmd)
					}
				} else {
					pkt := EncodeScrcpyScroll(ev)
					_ = s.writeControlBytes(pkt)
				}
			}

		case protocol.FrameKeyEvent:
			ev, err := protocol.DecodeKeyEvent(hdr, payload)
			if err == nil {
				if s.touchFallback.Load() {
					if ev.Action != protocol.KeyActionUp {
						s.enqueueShellInput(fmt.Sprintf("input keyevent %d", ev.KeyCode))
					}
				} else {
					pkt, encErr := EncodeScrcpyKey(ev)
					if encErr == nil {
						_ = s.writeControlBytes(pkt)
					}
				}
			}

		case protocol.FrameTextInject:
			text, err := protocol.DecodeTextInject(hdr, payload)
			if err == nil && text != "" {
				clean := sanitizeAndroidShellText(text)
				if clean != "" && !isAllPrintableASCII(clean) && s.aeroIMEActive.Load() {
					s.enqueueShellInput(adb.BuildAeroTestIMEInputCmd(clean))
				} else if s.touchFallback.Load() {
					if clean != "" {
						if isAllPrintableASCII(clean) {
							s.enqueueShellInput(buildFallbackShellTextCmd(clean))
						} else if s.SetClipboard(s.ctx, clean) == nil {
							s.enqueueShellInput("input keyevent 279")
						} else {
							s.enqueueShellNonASCIIText(clean)
						}
					}
				} else if !isAllPrintableASCII(text) {
					// Scrcpy TYPE_INJECT_TEXT only supports ASCII; use clipboard+paste for UTF-8/CJK/Emoji.
					seq := s.clipSeq.Add(1)
					pkt := EncodeScrcpySetClipboard(seq, true, text)
					if len(pkt) > 0 {
						_ = s.writeControlBytes(pkt)
					}
				} else {
					pkt := EncodeScrcpyTextInject(text)
					if len(pkt) > 0 {
						_ = s.writeControlBytes(pkt)
					}
				}
			}

		case protocol.FrameSetClipboard:
			paste, text, err := protocol.DecodeSetClipboard(hdr, payload)
			if err == nil {
				if s.touchFallback.Load() {
					wroteClip := false
					if proc := s.getActiveProc(); proc != nil && !proc.legacyMode {
						if s.SetClipboard(s.ctx, text) == nil {
							wroteClip = true
						}
					}
					if paste && text != "" {
						clean := sanitizeAndroidShellText(text)
						if clean != "" {
							if wroteClip {
								s.enqueueShellInput("input keyevent 279")
							} else if isAllPrintableASCII(clean) {
								s.enqueueShellInput(buildFallbackShellTextCmd(clean))
							} else {
								s.enqueueShellNonASCIIText(clean)
							}
						}
					} else if !paste && !wroteClip && text != "" {
						if clean := sanitizeAndroidShellText(text); clean != "" {
							s.enqueueShellInput("cmd clipboard set-text " + shellQuoteSingle(clean) + " >/dev/null 2>&1")
						}
					}
				} else {
					seq := s.clipSeq.Add(1)
					pkt := EncodeScrcpySetClipboard(seq, paste, text)
					_ = s.writeControlBytes(pkt)
				}
			}

		case protocol.FrameDeviceCommand:
			cmd, err := protocol.DecodeDeviceCommand(hdr, payload)
			if err == nil {
				if cmd == protocol.DeviceCmdRotate {
					s.forceRotateDevice(s.ctx)
					continue
				}
				if s.touchFallback.Load() {
					if shellCmd := buildFallbackDeviceCmd(cmd); shellCmd != "" {
						s.enqueueShellInput(shellCmd)
					} else if pkt, encErr := EncodeScrcpyDeviceCommand(cmd); encErr == nil {
						_ = s.writeControlBytes(pkt)
					}
				} else {
					if pkt, encErr := EncodeScrcpyDeviceCommand(cmd); encErr == nil {
						if wErr := s.writeControlBytes(pkt); wErr != nil {
							if shellCmd := buildFallbackDeviceCmd(cmd); shellCmd != "" {
								s.enqueueShellInput(shellCmd)
							}
						}
					}
				}
			}
		}
	}
}

func (s *Session) shellInputWorkerLoop() {
	defer s.sessionWG.Done()
	for {
		select {
		case <-s.ctx.Done():
			return
		case task := <-s.shellInputCh:
			if task.rawCmd != "" {
				s.execFallbackShellCmd(task.rawCmd)
			} else if task.nonASCIIText != "" {
				s.execFallbackNonASCIIText(task.nonASCIIText)
			}
		}
	}
}

func (s *Session) enqueueShellInput(cmd string) {
	if cmd == "" {
		return
	}
	select {
	case <-s.ctx.Done():
	case s.shellInputCh <- shellInputTask{rawCmd: cmd}:
	default:
	}
}

func (s *Session) enqueueShellNonASCIIText(text string) {
	if text == "" {
		return
	}
	select {
	case <-s.ctx.Done():
	case s.shellInputCh <- shellInputTask{nonASCIIText: text}:
	default:
	}
}

func (s *Session) execFallbackNonASCIIText(clean string) {
	imeOut := s.readFallbackShellOutput("settings get secure default_input_method", 3*time.Second)
	if adb.IsAeroTestIME(imeOut) {
		s.execFallbackShellCmd(adb.BuildAeroTestIMEInputCmd(clean))
		return
	}
	if strings.Contains(strings.ToLower(imeOut), "adbkeyboard") {
		b64 := base64.StdEncoding.EncodeToString([]byte(clean))
		s.execFallbackShellCmd("am broadcast -a ADB_INPUT_B64 --es msg " + shellQuoteSingle(b64))
		return
	}
	s.execFallbackShellCmd(buildFallbackShellTextCmd(clean))
}

func (s *Session) readFallbackShellOutput(cmd string, timeout time.Duration) string {
	cCtx, cancel := context.WithTimeout(s.ctx, timeout)
	defer cancel()

	conn, err := s.adb.OpenShellStream(cCtx, s.serial, cmd)
	if err != nil {
		return ""
	}
	defer conn.Close()

	stopWatch := context.AfterFunc(cCtx, func() {
		_ = conn.Close()
	})
	defer stopWatch()
	if dl, ok := cCtx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	}
	out, _ := io.ReadAll(io.LimitReader(conn, 4096))
	return strings.TrimSpace(string(out))
}

func (s *Session) execFallbackShellCmd(cmd string) {
	cCtx, cancel := context.WithTimeout(s.ctx, 4*time.Second)
	defer cancel()

	conn, err := s.adb.OpenShellStream(cCtx, s.serial, cmd)
	if err != nil {
		return
	}
	defer conn.Close()

	stopWatch := context.AfterFunc(cCtx, func() {
		_ = conn.Close()
	})
	defer stopWatch()
	if dl, ok := cCtx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	}
	_, _ = io.Copy(io.Discard, conn)
}

func (s *Session) scaleToDisplayPixels(x, y, screenW, screenH uint16) (int, int, int, int) {
	cw, ch := s.getCodedDimensions()
	physW, physH := s.effectivePhysicalSize(cw, ch)
	dispW, dispH := int(physW), int(physH)
	if dispW <= 0 || dispH <= 0 {
		dispW, dispH = int(screenW), int(screenH)
	}
	if screenW > 0 && screenH > 0 && dispW > 0 && dispH > 0 {
		if (screenW > screenH) != (dispW > dispH) {
			dispW, dispH = dispH, dispW
		}
		px := int(math.Round(float64(x) * float64(dispW) / float64(screenW)))
		py := int(math.Round(float64(y) * float64(dispH) / float64(screenH)))
		return clampCoord(px, 0, dispW), clampCoord(py, 0, dispH), dispW, dispH
	}
	return int(x), int(y), max(1, dispW), max(1, dispH)
}

func (s *Session) trackShellFallbackTouch(tr *shellTouchTracker, ev protocol.TouchEvent) string {
	px, py, _, _ := s.scaleToDisplayPixels(ev.X, ev.Y, ev.ScreenWidth, ev.ScreenHeight)

	switch ev.Action {
	case protocol.TouchActionDown:
		tr.active = true
		tr.downX = px
		tr.downY = py
		tr.downAt = time.Now()
		return ""

	case protocol.TouchActionCancel:
		tr.active = false
		return ""

	case protocol.TouchActionUp:
		startX, startY := px, py
		var durMs int64
		if tr.active {
			startX = tr.downX
			startY = tr.downY
			durMs = time.Since(tr.downAt).Milliseconds()
			tr.active = false
		}
		dist := math.Hypot(float64(px-startX), float64(py-startY))
		if dist <= 12.0 {
			if durMs >= 450 {
				if durMs > 3000 {
					durMs = 3000
				}
				return fmt.Sprintf("input swipe %d %d %d %d %d", startX, startY, startX, startY, durMs)
			}
			return fmt.Sprintf("input tap %d %d", px, py)
		}
		if durMs < 120 {
			durMs = 220
		} else if durMs > 2000 {
			durMs = 2000
		}
		return fmt.Sprintf("input swipe %d %d %d %d %d", startX, startY, px, py, durMs)

	default:
		return ""
	}
}

func (s *Session) buildShellScrollCmd(ev protocol.ScrollEvent) string {
	px, py, dispW, dispH := s.scaleToDisplayPixels(ev.X, ev.Y, ev.ScreenWidth, ev.ScreenHeight)
	dx := int(ev.HScroll) * 10
	dy := int(ev.VScroll) * 10
	if dx == 0 && dy == 0 {
		return ""
	}
	if dx > 400 {
		dx = 400
	} else if dx < -400 {
		dx = -400
	}
	if dy > 500 {
		dy = 500
	} else if dy < -500 {
		dy = -500
	}
	toX := clampCoord(px+dx, 10, max(10, dispW-10))
	toY := clampCoord(py+dy, 10, max(10, dispH-10))
	if toX == px && toY == py {
		return ""
	}
	return fmt.Sprintf("input swipe %d %d %d %d 180", px, py, toX, toY)
}

func sanitizeAndroidShellText(text string) string {
	return strings.Map(func(r rune) rune {
		if r == 0 || r == '\r' || r == '\n' {
			return -1
		}
		return r
	}, strings.ToValidUTF8(text, ""))
}

func isAllPrintableASCII(s string) bool {
	for _, r := range s {
		if r < 0x20 || r > 0x7e {
			return false
		}
	}
	return true
}

func shellQuoteSingle(v string) string {
	return "'" + strings.ReplaceAll(v, "'", `'\''`) + "'"
}

func buildFallbackShellTextCmd(text string) string {
	clean := sanitizeAndroidShellText(text)
	if clean == "" {
		return ""
	}
	if isAllPrintableASCII(clean) {
		escaped := strings.ReplaceAll(clean, " ", "%s")
		return "input text " + shellQuoteSingle(escaped)
	}
	q := shellQuoteSingle(clean)
	return fmt.Sprintf("cmd clipboard set-text %s >/dev/null 2>&1; input keyevent 279", q)
}

// ScreenRotator may be optionally implemented by ADBTransport (*adb.Client implements it)
// to forcefully rotate an Android display via `accelerometer_rotation 0` + `user_rotation`.
type ScreenRotator interface {
	GetScreenRotation(ctx context.Context, serial string) (int, error)
	SetScreenRotation(ctx context.Context, serial string, rotation int) error
}

var _ ScreenRotator = (*adb.Client)(nil)

func (s *Session) forceRotateDevice(ctx context.Context) {
	if rot, ok := s.adb.(ScreenRotator); ok && rot != nil {
		go func() {
			rCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			cur, err := rot.GetScreenRotation(rCtx, s.serial)
			if err != nil {
				cur = 0
			}
			next := 1
			if cur == 1 || cur == 3 {
				next = 0
			}
			_ = rot.SetScreenRotation(rCtx, s.serial, next)
		}()
		return
	}
	if shellCmd := buildFallbackDeviceCmd(protocol.DeviceCmdRotate); shellCmd != "" {
		s.enqueueShellInput(shellCmd)
	}
}

func buildFallbackDeviceCmd(cmd protocol.DeviceCommandType) string {
	switch cmd {
	case protocol.DeviceCmdRotate:
		return `r=$(settings get system user_rotation 2>/dev/null); settings put system accelerometer_rotation 0; if [ "$r" = "1" ] || [ "$r" = "3" ]; then settings put system user_rotation 0; else settings put system user_rotation 1; fi`
	case protocol.DeviceCmdScreenPowerOff, protocol.DeviceCmdScreenPowerOn:
		return "input keyevent 26"
	case protocol.DeviceCmdExpandNotifications:
		return "cmd statusbar expand-notifications"
	case protocol.DeviceCmdVolumeUp:
		return "input keyevent 24"
	case protocol.DeviceCmdVolumeDown:
		return "input keyevent 25"
	case protocol.DeviceCmdVolumeMute:
		return "input keyevent 164"
	default:
		return ""
	}
}

func clampCoord(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

func (s *Session) sendPipeFrame(ctx context.Context, frame []byte) error {
	s.pipeWriteMu.Lock()
	defer s.pipeWriteMu.Unlock()
	return s.pipe.SendBinaryFrame(ctx, frame)
}

func (s *Session) writeControlBytes(data []byte) error {
	if len(data) == 0 {
		return nil
	}
	s.ctrlMu.Lock()
	defer s.ctrlMu.Unlock()

	proc := s.getActiveProc()
	if proc == nil || proc.stopping.Load() || proc.controlConn == nil {
		return nil
	}

	_ = proc.controlConn.SetWriteDeadline(time.Now().Add(s.controlWriteTimeout))
	defer func() {
		_ = proc.controlConn.SetWriteDeadline(time.Time{})
	}()

	for len(data) > 0 {
		n, err := proc.controlConn.Write(data)
		if err != nil {
			return err
		}
		if n == 0 {
			return io.ErrShortWrite
		}
		data = data[n:]
	}
	return nil
}

func (s *Session) allocateAndForwardPort(ctx context.Context, abstractName string) (int, error) {
	var lastErr error
	for i := 0; i < 3; i++ {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			return 0, fmt.Errorf("allocate local tcp port: %w", err)
		}
		port := ln.Addr().(*net.TCPAddr).Port
		_ = ln.Close()

		if err := s.adb.ForwardLocalAbstract(ctx, s.serial, port, abstractName); err != nil {
			lastErr = err
			continue
		}
		return port, nil
	}
	return 0, fmt.Errorf("forward localabstract:%s failed: %w", abstractName, lastErr)
}

func (s *Session) effectivePhysicalSize(codedW, codedH uint16) (uint16, uint16) {
	if s.physWidth > 0 && s.physHeight > 0 {
		return s.physWidth, s.physHeight
	}
	return codedW, codedH
}

func inferRotation(codedW, codedH, physW, physH uint16) uint16 {
	if physW == 0 || physH == 0 || codedW == 0 || codedH == 0 {
		return 0
	}
	physLandscape := physW > physH
	codedLandscape := codedW > codedH
	if physLandscape != codedLandscape {
		return 90
	}
	return 0
}

func buildScrcpyLaunchCommand(remoteJarPath, scidHex string, spec encoderAttemptSpec, enableAudio bool) string {
	if remoteJarPath == "" {
		remoteJarPath = RemoteServerJarPath
	}
	audioOpt := "audio=false"
	if enableAudio {
		audioOpt = "audio=true audio_codec=raw"
	}
	var b strings.Builder
	fmt.Fprintf(&b,
		"CLASSPATH=%s app_process / com.genymobile.scrcpy.Server 2.7 scid=%s log_level=info tunnel_forward=true video=true %s control=true cleanup=true send_device_meta=true send_frame_meta=true send_dummy_byte=true send_codec_meta=true video_codec=h264 max_size=%d video_bit_rate=%d max_fps=%d",
		remoteJarPath, scidHex, audioOpt, spec.MaxSize, spec.BitRate, spec.MaxFPS,
	)
	if spec.VideoEncoder != "" {
		b.WriteString(" video_encoder=")
		b.WriteString(spec.VideoEncoder)
	}
	if spec.VideoCodecOptions != "" {
		b.WriteString(" video_codec_options=")
		b.WriteString(spec.VideoCodecOptions)
	}
	b.WriteString("; rm -f ")
	b.WriteString(remoteJarPath)
	return b.String()
}

func randomSCID31() (uint32, error) {
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		return 0, fmt.Errorf("generate scrcpy scid: %w", err)
	}
	v := binary.BigEndian.Uint32(b[:]) & 0x7fffffff
	if v == 0 {
		v = 1
	}
	return v, nil
}

func nowMicros() uint64 {
	return uint64(time.Now().UnixMicro())
}

func isChanClosed(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

func sleepWithContext(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func isNetTimeout(err error) bool {
	if errors.Is(err, os.ErrDeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

// ParseH264SPSDimensions extracts the cropped display width and height from an H.264 Annex-B
// configuration packet containing an SPS NAL unit (nal_unit_type == 7).
func ParseH264SPSDimensions(annexB []byte) (uint16, uint16, bool) {
	spsNAL := findH264NALUnit(annexB, 7)
	if len(spsNAL) < 4 {
		return 0, 0, false
	}
	rbsp := unescapeH264RBSP(spsNAL[1:]) // skip 1-byte NAL header
	br := &bitReader{data: rbsp}

	profileIDC, ok := br.readBits(8)
	if !ok {
		return 0, 0, false
	}
	if _, ok := br.readBits(16); !ok { // constraint flags (8) + level_idc (8)
		return 0, 0, false
	}
	if _, ok := br.readUE(); !ok { // seq_parameter_set_id
		return 0, 0, false
	}

	chromaFormatIDC := uint32(1)
	switch profileIDC {
	case 100, 110, 122, 244, 44, 83, 86, 118, 128, 138, 139, 134, 135:
		chromaFormatIDC, ok = br.readUE()
		if !ok {
			return 0, 0, false
		}
		if chromaFormatIDC == 3 {
			if _, ok := br.readBit(); !ok {
				return 0, 0, false
			}
		}
		if _, ok := br.readUE(); !ok { // bit_depth_luma_minus8
			return 0, 0, false
		}
		if _, ok := br.readUE(); !ok { // bit_depth_chroma_minus8
			return 0, 0, false
		}
		if _, ok := br.readBit(); !ok { // qpprime_y_zero_transform_bypass_flag
			return 0, 0, false
		}
		scalingPresent, ok := br.readBit()
		if !ok {
			return 0, 0, false
		}
		if scalingPresent == 1 {
			limit := 8
			if chromaFormatIDC == 3 {
				limit = 12
			}
			for i := 0; i < limit; i++ {
				listPresent, ok := br.readBit()
				if !ok {
					return 0, 0, false
				}
				if listPresent == 1 {
					size := 16
					if i >= 6 {
						size = 64
					}
					if !br.skipScalingList(size) {
						return 0, 0, false
					}
				}
			}
		}
	}

	if _, ok := br.readUE(); !ok { // log2_max_frame_num_minus4
		return 0, 0, false
	}
	pocType, ok := br.readUE()
	if !ok {
		return 0, 0, false
	}
	switch pocType {
	case 0:
		if _, ok := br.readUE(); !ok {
			return 0, 0, false
		}
	case 1:
		if _, ok := br.readBit(); !ok {
			return 0, 0, false
		}
		if _, ok := br.readSE(); !ok {
			return 0, 0, false
		}
		if _, ok := br.readSE(); !ok {
			return 0, 0, false
		}
		numRef, ok := br.readUE()
		if !ok || numRef > 256 {
			return 0, 0, false
		}
		for i := uint32(0); i < numRef; i++ {
			if _, ok := br.readSE(); !ok {
				return 0, 0, false
			}
		}
	}

	if _, ok := br.readUE(); !ok { // max_num_ref_frames
		return 0, 0, false
	}
	if _, ok := br.readBit(); !ok { // gaps_in_frame_num_value_allowed_flag
		return 0, 0, false
	}
	picWidthInMbsMinus1, ok := br.readUE()
	if !ok {
		return 0, 0, false
	}
	picHeightInMapUnitsMinus1, ok := br.readUE()
	if !ok {
		return 0, 0, false
	}
	frameMbsOnlyFlag, ok := br.readBit()
	if !ok {
		return 0, 0, false
	}
	if frameMbsOnlyFlag == 0 {
		if _, ok := br.readBit(); !ok {
			return 0, 0, false
		}
	}
	if _, ok := br.readBit(); !ok { // direct_8x8_inference_flag
		return 0, 0, false
	}
	frameCroppingFlag, ok := br.readBit()
	if !ok {
		return 0, 0, false
	}

	var cropLeft, cropRight, cropTop, cropBottom uint32
	if frameCroppingFlag == 1 {
		if cropLeft, ok = br.readUE(); !ok {
			return 0, 0, false
		}
		if cropRight, ok = br.readUE(); !ok {
			return 0, 0, false
		}
		if cropTop, ok = br.readUE(); !ok {
			return 0, 0, false
		}
		if cropBottom, ok = br.readUE(); !ok {
			return 0, 0, false
		}
	}

	width := (uint64(picWidthInMbsMinus1) + 1) * 16
	height := (2 - uint64(frameMbsOnlyFlag)) * (uint64(picHeightInMapUnitsMinus1) + 1) * 16

	var cropUnitX, cropUnitY uint64 = 1, 2 - uint64(frameMbsOnlyFlag)
	switch chromaFormatIDC {
	case 1:
		cropUnitX = 2
		cropUnitY = 2 * (2 - uint64(frameMbsOnlyFlag))
	case 2:
		cropUnitX = 2
		cropUnitY = 2 - uint64(frameMbsOnlyFlag)
	}

	subW := (uint64(cropLeft) + uint64(cropRight)) * cropUnitX
	subH := (uint64(cropTop) + uint64(cropBottom)) * cropUnitY
	if subW >= width || subH >= height {
		return 0, 0, false
	}
	width -= subW
	height -= subH
	if width == 0 || width > 0xFFFF || height == 0 || height > 0xFFFF {
		return 0, 0, false
	}
	return uint16(width), uint16(height), true
}

func findH264NALUnit(data []byte, targetType uint8) []byte {
	i := 0
	n := len(data)
	for i < n {
		start, hdrIdx := nextAnnexBStartCode(data, i)
		if start < 0 || hdrIdx >= n {
			return nil
		}
		nextStart, _ := nextAnnexBStartCode(data, hdrIdx)
		var nal []byte
		if nextStart < 0 {
			nal = data[hdrIdx:]
			i = n
		} else {
			nal = data[hdrIdx:nextStart]
			i = nextStart
		}
		if len(nal) > 0 && (nal[0]&0x1F) == targetType {
			return nal
		}
	}
	return nil
}

func nextAnnexBStartCode(data []byte, from int) (startIdx int, afterIdx int) {
	n := len(data)
	for i := from; i+2 < n; i++ {
		if data[i] == 0 && data[i+1] == 0 {
			if data[i+2] == 1 {
				return i, i + 3
			}
			if i+3 < n && data[i+2] == 0 && data[i+3] == 1 {
				return i, i + 4
			}
		}
	}
	return -1, -1
}

func unescapeH264RBSP(nalBody []byte) []byte {
	out := make([]byte, 0, len(nalBody))
	zeros := 0
	for _, b := range nalBody {
		if zeros == 2 && b == 0x03 {
			zeros = 0
			continue
		}
		out = append(out, b)
		if b == 0 {
			zeros++
		} else {
			zeros = 0
		}
	}
	return out
}

type bitReader struct {
	data   []byte
	bitPos int
}

func (r *bitReader) readBit() (uint32, bool) {
	byteIdx := r.bitPos >> 3
	if byteIdx >= len(r.data) {
		return 0, false
	}
	shift := 7 - (r.bitPos & 7)
	val := (r.data[byteIdx] >> shift) & 1
	r.bitPos++
	return uint32(val), true
}

func (r *bitReader) readBits(n int) (uint32, bool) {
	if n < 0 || n > 32 {
		return 0, false
	}
	var v uint32
	for i := 0; i < n; i++ {
		b, ok := r.readBit()
		if !ok {
			return 0, false
		}
		v = (v << 1) | b
	}
	return v, true
}

func (r *bitReader) readUE() (uint32, bool) {
	zeros := 0
	for {
		b, ok := r.readBit()
		if !ok {
			return 0, false
		}
		if b == 1 {
			break
		}
		zeros++
		if zeros > 31 {
			return 0, false
		}
	}
	if zeros == 0 {
		return 0, true
	}
	rest, ok := r.readBits(zeros)
	if !ok {
		return 0, false
	}
	return ((uint32(1) << zeros) - 1) + rest, true
}

func (r *bitReader) readSE() (int32, bool) {
	ue, ok := r.readUE()
	if !ok {
		return 0, false
	}
	val := int32((ue + 1) >> 1)
	if (ue & 1) == 0 {
		val = -val
	}
	return val, true
}

func (r *bitReader) skipScalingList(size int) bool {
	lastScale := int32(8)
	nextScale := int32(8)
	for j := 0; j < size; j++ {
		if nextScale != 0 {
			delta, ok := r.readSE()
			if !ok {
				return false
			}
			nextScale = (lastScale + delta + 256) % 256
		}
		if nextScale != 0 {
			lastScale = nextScale
		}
	}
	return true
}
