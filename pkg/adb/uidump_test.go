package adb

import (
	"context"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/yingshuaichen/aero-android/pkg/protocol"
)

func TestQuoteXPathLiteral(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"Login", "'Login'"},
		{`Say "Hello"`, `'Say "Hello"'`},
		{"Don't", `concat('Don', "'", 't')`},
		{`It's Bob's "phone"`, `concat('It', "'", 's Bob', "'", 's "phone"')`},
		{"'", `"'"`},
		{"'quoted'", `concat("'", 'quoted', "'")`},
	}
	for _, tc := range cases {
		if got := QuoteXPathLiteral(tc.in); got != tc.want {
			t.Fatalf("QuoteXPathLiteral(%q) = %s, want %s", tc.in, got, tc.want)
		}
	}
}

func TestPopulateNodeLocators_InnerClassWildcardSiblingIndex(t *testing.T) {
	root := protocol.UINode{
		ClassName:   "android.widget.FrameLayout",
		PackageName: "com.example.app",
		Children: []protocol.UINode{
			{ClassName: "android.widget.TextView", PackageName: "com.example.app"},
			{ClassName: "com.example.Foo$Bar", PackageName: "com.example.app"},
			{ClassName: "com.example.Baz$Qux", PackageName: "com.example.app"},
			{ClassName: "android.widget.TextView", PackageName: "com.example.app"},
		},
	}
	PopulateNodeLocators(&root)

	want := []string{
		"/hierarchy/android.widget.FrameLayout[1]/android.widget.TextView[1]",
		"/hierarchy/android.widget.FrameLayout[1]/*[2]",
		"/hierarchy/android.widget.FrameLayout[1]/*[3]",
		"/hierarchy/android.widget.FrameLayout[1]/android.widget.TextView[2]",
	}
	for i, wantXPath := range want {
		if got := root.Children[i].Locators.XPath; got != wantXPath {
			t.Fatalf("child[%d] (%s) XPath = %q, want %q", i, root.Children[i].ClassName, got, wantXPath)
		}
	}
}

func TestClient_DumpUIHierarchy_UIAutomatorAndLocators(t *testing.T) {
	srv := newMockADBServer(t)
	xmlPayload := `UI hierchary dumped to: /data/local/tmp/aerotest-uidump.xml
<?xml version='1.0' encoding='UTF-8' standalone='yes' ?><hierarchy rotation="0">` +
		`<node index="0" text="" resource-id="" class="android.widget.FrameLayout" package="com.example.shop" content-desc="" checkable="false" checked="false" clickable="false" enabled="true" focusable="false" scrollable="false" selected="false" bounds="[0,0][576,1440]">` +
		`<node index="0" text="Welcome" resource-id="com.example.shop:id/header_title" class="android.widget.TextView" package="com.example.shop" content-desc="" checkable="false" checked="false" clickable="false" enabled="true" focusable="false" scrollable="false" selected="false" bounds="[24,48][552,120]" />` +
		`<node index="1" text="" resource-id="" class="android.widget.ImageButton" package="com.example.shop" content-desc="User's Profile" checkable="false" checked="false" clickable="true" enabled="true" focusable="true" scrollable="false" selected="false" bounds="[500,48][560,108]" />` +
		`<node index="2" text="Don't have an account?" resource-id="" class="android.widget.TextView" package="com.example.shop" content-desc="" checkable="false" checked="false" clickable="true" enabled="true" focusable="true" scrollable="false" selected="false" bounds="[24,140][420,190]" />` +
		`<node index="3" text="" resource-id="com.example.shop:id/recycler" class="androidx.recyclerview.widget.RecyclerView" package="com.example.shop" content-desc="" checkable="false" checked="false" clickable="false" enabled="true" focusable="true" scrollable="true" selected="false" bounds="[0,200][576,1200]">` +
		`<node index="0" text="Buy" resource-id="com.example.shop:id/item_btn" class="android.widget.Button" package="com.example.shop" content-desc="" checkable="false" checked="false" clickable="true" enabled="true" focusable="true" scrollable="false" selected="false" bounds="[24,220][200,300]" />` +
		`<node index="1" text="Buy" resource-id="com.example.shop:id/item_btn" class="android.widget.Button" package="com.example.shop" content-desc="" checkable="false" checked="false" clickable="true" enabled="true" focusable="true" scrollable="false" selected="false" bounds="[24,320][200,400]" />` +
		`</node>` +
		`</node></hierarchy>`

	srv.SetShellOutput(uiAutomatorDumpCmd, xmlPayload)
	client := NewClientWithConfig(Config{Addr: srv.Addr()})

	res, err := client.DumpUIHierarchy(context.Background(), "Qin2Pro1911000823", 576, 1440)
	if err != nil {
		t.Fatalf("DumpUIHierarchy(uiautomator) error: %v", err)
	}
	if res.DumpSource != protocol.UIDumpSourceUIAutomator {
		t.Fatalf("DumpSource = %q, want %q", res.DumpSource, protocol.UIDumpSourceUIAutomator)
	}
	if res.Width != 576 || res.Height != 1440 {
		t.Fatalf("dimensions = %dx%d, want 576x1440", res.Width, res.Height)
	}
	if len(res.Root.Children) != 4 {
		t.Fatalf("expected 4 children on root, got %d", len(res.Root.Children))
	}

	// 1. Unique resource-id -> //*[@resource-id='...']
	header := res.Root.Children[0]
	if header.ID != "0.0" || header.Locators.XPath != `//*[@resource-id='com.example.shop:id/header_title']` {
		t.Fatalf("unexpected header node/xpath: id=%q xpath=%q", header.ID, header.Locators.XPath)
	}
	if header.Locators.SemanticFingerprint != "com.example.shop|com.example.shop:id/header_title|android.widget.TextView|Welcome" {
		t.Fatalf("unexpected header semanticFingerprint: %q", header.Locators.SemanticFingerprint)
	}

	// 2. Unique content-desc with single quote -> concat(...)
	profileBtn := res.Root.Children[1]
	wantDescXPath := `//*[@content-desc=concat('User', "'", 's Profile')]`
	if profileBtn.Locators.XPath != wantDescXPath {
		t.Fatalf("profileBtn xpath = %q, want %q", profileBtn.Locators.XPath, wantDescXPath)
	}
	if profileBtn.Locators.SemanticFingerprint != "com.example.shop||android.widget.ImageButton|User's Profile" {
		t.Fatalf("unexpected profileBtn semanticFingerprint: %q", profileBtn.Locators.SemanticFingerprint)
	}

	// 3. Unique text with single quote ("Don't have an account?") -> concat(...)
	dontNode := res.Root.Children[2]
	wantTextXPath := `//android.widget.TextView[@text=concat('Don', "'", 't have an account?')]`
	if dontNode.Locators.XPath != wantTextXPath {
		t.Fatalf("dontNode xpath = %q, want %q", dontNode.Locators.XPath, wantTextXPath)
	}

	// 4. Duplicate list-item resource-id & duplicate text -> unique hierarchical XPath fallback
	recycler := res.Root.Children[3]
	if !recycler.Scrollable || len(recycler.Children) != 2 {
		t.Fatalf("unexpected recycler node: %+v", recycler)
	}
	btn1 := recycler.Children[0]
	btn2 := recycler.Children[1]
	wantBtn1XPath := "/hierarchy/android.widget.FrameLayout[1]/androidx.recyclerview.widget.RecyclerView[1]/android.widget.Button[1]"
	wantBtn2XPath := "/hierarchy/android.widget.FrameLayout[1]/androidx.recyclerview.widget.RecyclerView[1]/android.widget.Button[2]"
	if btn1.Locators.XPath != wantBtn1XPath {
		t.Fatalf("duplicate list item 1 xpath = %q, want %q", btn1.Locators.XPath, wantBtn1XPath)
	}
	if btn2.Locators.XPath != wantBtn2XPath {
		t.Fatalf("duplicate list item 2 xpath = %q, want %q", btn2.Locators.XPath, wantBtn2XPath)
	}
}

func TestClient_DumpUIHierarchy_DumpsysActivityFallback(t *testing.T) {
	srv := newMockADBServer(t)
	// Simulate dynamic video/animation blocking uiautomator idle state!
	srv.SetShellOutput(uiAutomatorDumpCmd, "ERROR: could not get idle state.\n")

	dumpsysPayload := `TASK com.android.systemui id=693 userId=0
  ACTIVITY com.android.systemui/.recents.RecentsActivity e505c9b pid=968
    Local Activity bcaaea0 State:
      mResumed=false mStopped=true mFinished=false
    View Hierarchy:
      DecorView@da9bdbb[RecentsActivity]
        android.widget.FrameLayout{2b6f2d8 V.E...... .......D 0,0-576,1440}
TASK com.example.shop id=701 userId=0
  ACTIVITY com.example.shop/.MainActivity 3077d39 pid=2048
    Local Activity be6c39f State:
      mResumed=true mStopped=false mFinished=false
    View Hierarchy:
      DecorView@201c689[MainActivity]
        android.widget.LinearLayout{f6bbd90 V.E...... ........ 0,0-576,1440}
          android.widget.FrameLayout{60ca053 V.E...... ........ 0,80-576,1440 #1020002 android:id/content}
            android.widget.LinearLayout{d39ce8d V.E..V... ........ 16,24-560,424 #7f080010 app:id/card_container}
              android.widget.TextView{5f8a1b2 VFED..C.. ..S..... 20,30-320,90 #7f0800a1 app:id/title}
    Looper (main, tid 2) {d418bab}
      (Total messages: 0, polling=false, quitting=false)
`
	srv.SetShellOutput("dumpsys activity top", dumpsysPayload)

	client := NewClientWithConfig(Config{Addr: srv.Addr()})
	res, err := client.DumpUIHierarchy(context.Background(), "Qin2Pro1911000823", 576, 1440)
	if err != nil {
		t.Fatalf("DumpUIHierarchy(dumpsys_activity fallback) error: %v", err)
	}
	if res.DumpSource != protocol.UIDumpSourceDumpsysActivity {
		t.Fatalf("DumpSource = %q, want %q", res.DumpSource, protocol.UIDumpSourceDumpsysActivity)
	}
	if res.WindowTitle != "com.example.shop/.MainActivity" {
		t.Fatalf("WindowTitle = %q, want com.example.shop/.MainActivity", res.WindowTitle)
	}

	// Traverse down to TextView (#7f0800a1 app:id/title):
	// DecorView (0,0) -> LinearLayout (0,0) -> FrameLayout (0,80) -> LinearLayout (16, 80+24=104) -> TextView (16+20=36, 104+30=134 .. 16+320=336, 104+90=194)
	if len(res.Root.Children) != 1 || len(res.Root.Children[0].Children) != 1 || len(res.Root.Children[0].Children[0].Children) != 1 {
		t.Fatalf("unexpected parsed tree structure: %+v", res.Root)
	}
	cardContainer := res.Root.Children[0].Children[0].Children[0]
	if !cardContainer.Scrollable {
		t.Fatalf("expected card_container with V scrollbar flag to be scrollable: %+v", cardContainer)
	}
	if len(cardContainer.Children) != 1 {
		t.Fatalf("expected 1 child in cardContainer, got %d", len(cardContainer.Children))
	}
	titleView := cardContainer.Children[0]
	wantBounds := protocol.UIBounds{Left: 36, Top: 134, Right: 336, Bottom: 194}
	if titleView.Bounds != wantBounds {
		t.Fatalf("accumulated absolute bounds = %+v, want %+v", titleView.Bounds, wantBounds)
	}
	if !titleView.Focusable || !titleView.Enabled || !titleView.Clickable || !titleView.Selected {
		t.Fatalf("expected Focusable/Enabled/Clickable/Selected=true from VFED..C.. ..S....., got %+v", titleView)
	}
	if titleView.ResourceID != "com.example.shop:id/title" {
		t.Fatalf("ResourceID = %q, want com.example.shop:id/title", titleView.ResourceID)
	}
	if titleView.Locators.XPath != `//*[@resource-id='com.example.shop:id/title']` {
		t.Fatalf("XPath = %q, want //*[@resource-id='com.example.shop:id/title']", titleView.Locators.XPath)
	}
}

func TestClient_DumpUIHierarchy_CompressedSDCardRetryRecovery(t *testing.T) {
	srv := newMockADBServer(t)
	// First attempt fails with idle state / SELinux /data/local/tmp error; retry on /sdcard/window_dump.xml succeeds!
	srv.SetShellOutput(uiAutomatorDumpCmd, "ERROR: could not get idle state.\n")
	srv.SetShellOutput(uiAutomatorCompressedRetryCmd, `UI hierchary dumped to: /sdcard/window_dump.xml
<?xml version='1.0' encoding='UTF-8' standalone='yes' ?><hierarchy rotation="0">`+
		`<node index="0" text="重试成功" resource-id="com.demo:id/ok" class="android.widget.Button" package="com.demo" content-desc="" checkable="false" checked="false" clickable="true" enabled="true" focusable="true" scrollable="false" selected="false" bounds="[10,20][210,100]" />`+
		`</hierarchy>`)

	client := NewClientWithConfig(Config{Addr: srv.Addr()})
	res, err := client.DumpUIHierarchy(context.Background(), "VivoPhone01", 1080, 2400)
	if err != nil {
		t.Fatalf("DumpUIHierarchy(compressed retry) error: %v", err)
	}
	if res.DumpSource != protocol.UIDumpSourceUIAutomator || res.Root.Text != "重试成功" {
		t.Fatalf("expected compressed retry to recover UIAutomator XML, got: %+v", res)
	}
}

func TestUIDump_RealHardware_Qin2Pro(t *testing.T) {
	probeConn, err := net.DialTimeout("tcp", DefaultServerAddr, 300*time.Millisecond)
	if err != nil {
		t.Skipf("local ADB server %s not running: %v", DefaultServerAddr, err)
	}
	_ = probeConn.Close()

	client := NewClientWithConfig(Config{Addr: DefaultServerAddr})
	devices, err := client.ListDevices(context.Background())
	if err != nil || devices["Qin2Pro1911000823"] != "device" {
		t.Skipf("Qin2Pro1911000823 not attached (devices=%v, err=%v)", devices, err)
	}

	res, err := client.DumpUIHierarchy(context.Background(), "Qin2Pro1911000823", 576, 1440)
	if err != nil {
		t.Fatalf("DumpUIHierarchy(Qin2Pro1911000823) error: %v", err)
	}
	if res.DumpSource != protocol.UIDumpSourceUIAutomator && res.DumpSource != protocol.UIDumpSourceDumpsysActivity {
		t.Fatalf("unexpected DumpSource %q", res.DumpSource)
	}
	if res.Width <= 0 || res.Height <= 0 {
		t.Fatalf("invalid dimensions %dx%d", res.Width, res.Height)
	}
	if res.Root.ID == "" || res.Root.Locators.XPath == "" || !strings.Contains(res.Root.Locators.SemanticFingerprint, "|") {
		t.Fatalf("root locators not populated: %+v", res.Root)
	}
	nodeCount := countUINodes(res.Root)
	if nodeCount < 2 {
		t.Fatalf("expected > 1 UI nodes on live Qin 2 Pro screen, got %d", nodeCount)
	}
	t.Logf("Qin 2 Pro live UI dump succeeded: source=%s size=%dx%d nodes=%d rootClass=%s",
		res.DumpSource, res.Width, res.Height, nodeCount, res.Root.ClassName)
}

func countUINodes(n protocol.UINode) int {
	total := 1
	for _, c := range n.Children {
		total += countUINodes(c)
	}
	return total
}

func TestClient_DumpUIHierarchyDualEngine_YADBPrimaryAndFallback(t *testing.T) {
	xmlPayload := `<?xml version='1.0' encoding='UTF-8' standalone='yes' ?><hierarchy rotation="0">` +
		`<node index="0" text="FastYADB" resource-id="com.demo:id/btn" class="android.widget.Button" package="com.demo" content-desc="" checkable="false" checked="false" clickable="true" enabled="true" focusable="true" scrollable="false" selected="false" bounds="[0,0][540,960]" />` +
		`</hierarchy>`

	t.Run("yadb primary succeeds in fast path", func(t *testing.T) {
		srv := newMockADBServer(t)
		srv.SetShellOutput(yadbCheckCmd, "YADB_OK\n")
		srv.SetShellOutput(yadbDumpCmd, xmlPayload)
		client := NewClientWithConfig(Config{Addr: srv.Addr()})

		res, engine, err := client.DumpUIHierarchyDualEngine(context.Background(), "SER-YADB-1", 540, 960)
		if err != nil {
			t.Fatalf("DumpUIHierarchyDualEngine error: %v", err)
		}
		if engine != "yadb" {
			t.Fatalf("engine = %q, want %q", engine, "yadb")
		}
		if res.DumpSource != protocol.UIDumpSourceYADB {
			t.Fatalf("DumpSource = %q, want %q", res.DumpSource, protocol.UIDumpSourceYADB)
		}
		if res.Root.Text != "FastYADB" {
			t.Fatalf("root text = %q, want FastYADB", res.Root.Text)
		}
	})

	t.Run("yadb empty tree seamlessly falls back to uiautomator", func(t *testing.T) {
		srv := newMockADBServer(t)
		srv.SetShellOutput(yadbCheckCmd, "YADB_OK\n")
		srv.SetShellOutput(yadbDumpCmd, "<hierarchy rotation=\"0\"></hierarchy>")
		srv.SetShellOutput(uiAutomatorDumpCmd, xmlPayload)
		client := NewClientWithConfig(Config{Addr: srv.Addr()})

		res, engine, err := client.DumpUIHierarchyDualEngine(context.Background(), "SER-YADB-2", 540, 960)
		if err != nil {
			t.Fatalf("DumpUIHierarchyDualEngine fallback error: %v", err)
		}
		if engine != protocol.DegradedModeUIAutomatorFallback {
			t.Fatalf("engine = %q, want %q", engine, protocol.DegradedModeUIAutomatorFallback)
		}
		if res.DumpSource != protocol.UIDumpSourceUIAutomator {
			t.Fatalf("DumpSource = %q, want %q", res.DumpSource, protocol.UIDumpSourceUIAutomator)
		}
	})
}
