package protocol

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
)

const (
	DefaultWorkspaceID = "default"

	PlatformAndroid = "android"

	ConnectionUSB  = "usb"
	ConnectionWiFi = "wifi"

	UIDumpSourceAeroU2          = "aero_u2"
	UIDumpSourceYADB            = "yadb"
	UIDumpSourceUIAutomator     = "uiautomator"
	UIDumpSourceDumpsysActivity = "dumpsys_activity"

	DegradedModeUIAutomatorFallback = "uiautomator_fallback"

	AutomationActionTap        = "tap"
	AutomationActionDoubleTap  = "doubleTap"
	AutomationActionLongPress  = "longPress"
	AutomationActionSwipe      = "swipe"
	AutomationActionInputText  = "inputText"
	AutomationActionClearText  = "clearText"
	AutomationActionKeyEvent   = "keyEvent"
	AutomationActionScreenshot = "screenshot"
	AutomationActionLock       = "lock"
	AutomationActionUnlock     = "unlock"

	MaxCDPPreEnableDomains = 8
)

var (
	androidPackageNamePattern = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9_]*(\.[a-zA-Z0-9_]+)+$`)
	logcatFilterTokenPattern  = regexp.MustCompile(`^(\*|[A-Za-z0-9_./$-]{1,64}):[VDIWEFSvdiwefs]$`)
	cdpDomainPattern          = regexp.MustCompile(`^[A-Z][A-Za-z0-9]{1,47}$`)
	cdpMethodPattern          = regexp.MustCompile(`^[A-Z][A-Za-z0-9]{1,47}\.[a-z][A-Za-z0-9]{1,63}$`)
	safeWebViewIDPattern      = regexp.MustCompile(`^[a-zA-Z0-9_.:-]{1,128}$`)
)

// StreamPipe represents one bidirectional binary frame stream for live screen/audio & control.
type StreamPipe interface {
	SessionID() string
	SendBinaryFrame(ctx context.Context, frame []byte) error
	RecvBinaryFrame(ctx context.Context) ([]byte, error)
	Close() error
}

type DeviceState string

const (
	DeviceStateOffline DeviceState = "OFFLINE"
	DeviceStateIdle    DeviceState = "IDLE"
	DeviceStateBusy    DeviceState = "BUSY"
)

type DeviceSupervisorState string

const (
	SupervisorStateProbing      DeviceSupervisorState = "probing"
	SupervisorStateUnauthorized DeviceSupervisorState = "unauthorized"
	SupervisorStateWarmingUp    DeviceSupervisorState = "warming_up"
	SupervisorStateReady        DeviceSupervisorState = "ready"
	SupervisorStateDegraded     DeviceSupervisorState = "degraded"
	SupervisorStateRecovering   DeviceSupervisorState = "recovering"
)

type DeviceSnapshot struct {
	Serial           string                `json:"serial"`
	WorkspaceID      string                `json:"workspaceId,omitempty"`
	Alias            string                `json:"alias,omitempty"`
	Platform         string                `json:"platform"`
	ConnectionType   string                `json:"connectionType,omitempty"`
	Brand            string                `json:"brand"`
	Model            string                `json:"model"`
	AndroidVersion   string                `json:"androidVersion,omitempty"`
	OSVersion        string                `json:"osVersion,omitempty"`
	SDKInt           int                   `json:"sdkInt,omitempty"`
	ABI              string                `json:"abi,omitempty"`
	Width            int                   `json:"width"`
	Height           int                   `json:"height"`
	Battery          int                   `json:"battery"`
	BatteryTempC     float64               `json:"batteryTempC,omitempty"`
	FlagSecure       bool                  `json:"flagSecure,omitempty"`
	SupervisorState  DeviceSupervisorState `json:"supervisorState,omitempty"`
	SupervisorReason string                `json:"supervisorReason,omitempty"`
	State            DeviceState           `json:"state"`
	LastOnlineAt     int64                 `json:"lastOnlineAt"`
}

func (d DeviceSnapshot) EffectivePlatform() string {
	p := strings.ToLower(strings.TrimSpace(d.Platform))
	if p == "" {
		return PlatformAndroid
	}
	return p
}

func (d DeviceSnapshot) IsAndroid() bool {
	return d.EffectivePlatform() == PlatformAndroid
}

func (d DeviceSnapshot) IsHarmonyOS() bool {
	if d.EffectivePlatform() == "harmonyos" {
		return true
	}
	return strings.Contains(strings.ToLower(d.EffectiveOSVersion()), "harmonyos")
}

func (d DeviceSnapshot) EffectiveOSVersion() string {
	if strings.TrimSpace(d.OSVersion) != "" {
		return strings.TrimSpace(d.OSVersion)
	}
	return strings.TrimSpace(d.AndroidVersion)
}

func (d DeviceSnapshot) EffectiveConnectionType() string {
	switch strings.ToLower(strings.TrimSpace(d.ConnectionType)) {
	case ConnectionWiFi, "network", "tcp", "wlan":
		return ConnectionWiFi
	default:
		return ConnectionUSB
	}
}

type QualityPresetName string

const (
	QualityFluent   QualityPresetName = "fluent"
	QualityHD       QualityPresetName = "hd"
	QualityOriginal QualityPresetName = "original"
)

type QualityConfig struct {
	MaxSize uint16 `json:"maxSize"`
	BitRate uint32 `json:"bitRate"`
	MaxFPS  uint16 `json:"maxFps"`
}

// AlignMacroblock16 rounds v down to the nearest multiple of 16 (minimum 16 when > 0)
// to satisfy MediaCodec H.264 macroblock alignment across vendor Android hardware encoders.
func AlignMacroblock16(v uint16) uint16 {
	if v == 0 {
		return 0
	}
	aligned := v &^ 15
	if aligned < 16 {
		return 16
	}
	return aligned
}

func ResolveQualityPreset(preset QualityPresetName) QualityConfig {
	switch preset {
	case QualityFluent:
		return QualityConfig{MaxSize: 544, BitRate: 1_500_000, MaxFPS: 30}
	case QualityOriginal:
		return QualityConfig{MaxSize: 1088, BitRate: 6_000_000, MaxFPS: 60}
	case QualityHD:
		fallthrough
	default:
		return QualityConfig{MaxSize: 720, BitRate: 3_000_000, MaxFPS: 60}
	}
}

type LocatorStrategy string

const (
	LocatorID              LocatorStrategy = "id"
	LocatorAccessibilityID LocatorStrategy = "accessibilityId"
	LocatorText            LocatorStrategy = "text"
	LocatorXPath           LocatorStrategy = "xpath"
)

type UIBounds struct {
	Left   int `json:"left"`
	Top    int `json:"top"`
	Right  int `json:"right"`
	Bottom int `json:"bottom"`
}

type UILocators struct {
	ByID                string `json:"byId,omitempty"`
	ByAccessibilityID   string `json:"byAccessibilityId,omitempty"`
	ByText              string `json:"byText,omitempty"`
	XPath               string `json:"xpath"`
	SemanticFingerprint string `json:"semanticFingerprint"`
}

type UINode struct {
	ID          string     `json:"id"`
	Index       int        `json:"index"`
	ClassName   string     `json:"className"`
	PackageName string     `json:"packageName"`
	ResourceID  string     `json:"resourceId"`
	Text        string     `json:"text"`
	ContentDesc string     `json:"contentDesc"`
	Checkable   bool       `json:"checkable"`
	Checked     bool       `json:"checked"`
	Clickable   bool       `json:"clickable"`
	Enabled     bool       `json:"enabled"`
	Focusable   bool       `json:"focusable"`
	Scrollable  bool       `json:"scrollable"`
	Selected    bool       `json:"selected"`
	Bounds      UIBounds   `json:"bounds"`
	Locators    UILocators `json:"locators"`
	Children    []UINode   `json:"children,omitempty"`
}

type CompactUIElement struct {
	Ref                 string          `json:"ref"`
	Alias               string          `json:"alias,omitempty"`
	NodeID              string          `json:"nodeId,omitempty"`
	Text                string          `json:"text,omitempty"`
	ContentDesc         string          `json:"contentDesc,omitempty"`
	ResourceID          string          `json:"resourceId,omitempty"`
	ClassName           string          `json:"className,omitempty"`
	Clickable           bool            `json:"clickable"`
	Editable            bool            `json:"editable"`
	Scrollable          bool            `json:"scrollable"`
	Bounds              UIBounds        `json:"bounds"`
	CenterX             int             `json:"centerX"`
	CenterY             int             `json:"centerY"`
	RecommendedStrategy LocatorStrategy `json:"recommendedStrategy,omitempty"`
	RecommendedSelector string          `json:"recommendedSelector,omitempty"`
	RecommendedUnique   bool            `json:"recommendedUnique,omitempty"`
}

type UIHierarchyResult struct {
	Serial          string             `json:"serial"`
	WindowTitle     string             `json:"windowTitle,omitempty"`
	Width           int                `json:"width"`
	Height          int                `json:"height"`
	DumpSource      string             `json:"dumpSource"`
	CapturedAt      int64              `json:"capturedAt"`
	SnapshotID      string             `json:"snapshotId,omitempty"`
	CompactElements []CompactUIElement `json:"compactElements,omitempty"`
	Root            UINode             `json:"root"`
}

type AppPackageInfo struct {
	PackageName string `json:"packageName"`
	AppName     string `json:"appName,omitempty"`
	VersionName string `json:"versionName,omitempty"`
	IconBase64  string `json:"iconBase64,omitempty"`
	IsSystem    bool   `json:"isSystem"`
	IsRunning   bool   `json:"isRunning"`
}

type FilePushResult struct {
	RemotePath string `json:"remotePath"`
	SizeBytes  int64  `json:"sizeBytes"`
}

type DeviceFileEntry struct {
	Name      string `json:"name"`
	Path      string `json:"path"`
	IsDir     bool   `json:"isDir"`
	SizeBytes int64  `json:"sizeBytes"`
	ModTime   string `json:"modTime,omitempty"`
}

type WebViewTarget struct {
	ID                   string `json:"id"`
	SocketName           string `json:"socketName"`
	PackageName          string `json:"packageName,omitempty"`
	Type                 string `json:"type"`
	Title                string `json:"title"`
	URL                  string `json:"url"`
	DevToolsFrontendURL  string `json:"devtoolsFrontendUrl,omitempty"`
	WebSocketDebuggerURL string `json:"webSocketDebuggerUrl,omitempty"`
	Inspectable          bool   `json:"inspectable"`
}

type WebViewEvalResult struct {
	Result  string `json:"result"`
	Type    string `json:"type,omitempty"`
	IsError bool   `json:"isError"`
}

type WebViewCDPCommandResult struct {
	Method       string          `json:"method"`
	Result       json.RawMessage `json:"result,omitempty"`
	IsError      bool            `json:"isError"`
	ErrorCode    int             `json:"errorCode,omitempty"`
	ErrorMessage string          `json:"errorMessage,omitempty"`
}

type AndroidToastEvent struct {
	PackageName string `json:"packageName,omitempty"`
	Text        string `json:"text"`
	TimestampMs int64  `json:"timestampMs"`
}

type AutomationActionPayload struct {
	Serial     string `json:"serial"`
	Action     string `json:"action"`
	X          int    `json:"x,omitempty"`
	Y          int    `json:"y,omitempty"`
	EndX       int    `json:"endX,omitempty"`
	EndY       int    `json:"endY,omitempty"`
	DurationMs int    `json:"durationMs,omitempty"`
	KeyCode    int    `json:"keyCode,omitempty"`
	Text       string `json:"text,omitempty"`
}

type AutomationActionResult struct {
	ScreenshotBase64 string `json:"screenshotBase64,omitempty"`
	Message          string `json:"message,omitempty"`
}

type AndroidControlStatus struct {
	Serial         string  `json:"serial"`
	Brand          string  `json:"brand,omitempty"`
	Model          string  `json:"model,omitempty"`
	OSVersion      string  `json:"osVersion,omitempty"`
	SDKInt         int     `json:"sdkInt,omitempty"`
	ABI            string  `json:"abi,omitempty"`
	ConnectionType string  `json:"connectionType,omitempty"`
	ScreenEngine   string  `json:"screenEngine"`
	UITreeEngine   string  `json:"uiTreeEngine"`
	U2Resident     bool    `json:"u2Resident"`
	IMEInstalled   bool    `json:"imeInstalled"`
	Width          int     `json:"width,omitempty"`
	Height         int     `json:"height,omitempty"`
	Battery        int     `json:"battery,omitempty"`
	BatteryTempC   float64 `json:"batteryTempC,omitempty"`
	Message        string  `json:"message,omitempty"`
}

// ValidatePackageName strictly validates an Android package identifier (e.g. com.example.app).
func ValidatePackageName(pkg string) error {
	if !androidPackageNamePattern.MatchString(pkg) {
		return fmt.Errorf("invalid package name %q", pkg)
	}
	return nil
}

// ValidateLogcatFilterSpec validates an Android logcat filterSpec string safely.
func ValidateLogcatFilterSpec(spec string) ([]string, error) {
	if strings.ContainsAny(spec, "\r\n") {
		return nil, fmt.Errorf("invalid logcat filterSpec %q: newline characters are not allowed", spec)
	}
	for i := 0; i < len(spec); i++ {
		ch := spec[i]
		if ch != ' ' && ch != '\t' && (ch < 0x20 || ch == 0x7f) {
			return nil, fmt.Errorf("invalid logcat filterSpec %q: control characters are not allowed", spec)
		}
	}
	trimmed := strings.Trim(spec, " \t")
	if trimmed == "" {
		return nil, nil
	}
	tokens := strings.Fields(trimmed)
	for _, tok := range tokens {
		if strings.HasPrefix(tok, "-") {
			return nil, fmt.Errorf("invalid logcat filterSpec %q: option flag %q is not allowed", spec, tok)
		}
		if !logcatFilterTokenPattern.MatchString(tok) {
			return nil, fmt.Errorf("invalid logcat filterSpec token %q in %q", tok, spec)
		}
	}
	return tokens, nil
}

// ValidateWebViewSocketNameForPlatform validates Android DevTools abstract Unix socket names.
func ValidateWebViewSocketNameForPlatform(_ string, socketName string) error {
	s := strings.TrimSpace(socketName)
	if s == "" || s == "." || s == ".." || strings.Contains(s, "..") || !safeWebViewIDPattern.MatchString(s) {
		return fmt.Errorf("invalid webview socketName %q", socketName)
	}
	if strings.HasPrefix(s, "ios_webkit") {
		return fmt.Errorf("socketName %q is not valid on Android", socketName)
	}
	if !strings.Contains(s, "devtools_remote") {
		return fmt.Errorf("socketName %q is not a recognized *_devtools_remote socket", socketName)
	}
	return nil
}

// ValidateWebViewTargetID validates a CDP page target ID.
func ValidateWebViewTargetID(targetID string) error {
	t := strings.TrimSpace(targetID)
	if t == "" || t == "." || t == ".." || strings.Contains(t, "..") || !safeWebViewIDPattern.MatchString(t) {
		return fmt.Errorf("invalid webview targetId %q", targetID)
	}
	return nil
}

// ValidateCDPDomain validates a CDP protocol domain name (e.g. DOM, Page, Network).
func ValidateCDPDomain(domain string) error {
	d := strings.TrimSpace(domain)
	if !cdpDomainPattern.MatchString(d) {
		return fmt.Errorf("invalid CDP domain %q", domain)
	}
	return nil
}

// ValidateCDPMethod validates a CDP JSON-RPC method name (e.g. DOM.getDocument).
func ValidateCDPMethod(method string) error {
	m := strings.TrimSpace(method)
	if !cdpMethodPattern.MatchString(m) {
		return fmt.Errorf("invalid CDP method %q", method)
	}
	return nil
}

// ErrStaleSnapshot is returned when a ref tap/input fails expectedSnapshotId validation.
var ErrStaleSnapshot = errors.New("STALE_SNAPSHOT")
