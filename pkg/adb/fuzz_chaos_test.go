package adb

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"net"
	"strings"
	"sync"
	"testing"
	"time"
)

// --- Go Native Fuzz Targets ---

func FuzzParseUIAutomatorXML(f *testing.F) {
	seedXML := `UI hierchary dumped to: /data/local/tmp/aerotest-uidump.xml
<?xml version='1.0' encoding='UTF-8' standalone='yes' ?>
<hierarchy rotation="0">
  <node index="0" text="" resource-id="" class="android.widget.FrameLayout" package="com.example.demo" content-desc="" checkable="false" checked="false" clickable="false" enabled="true" focusable="false" scrollable="false" selected="false" bounds="[0,0][1080,2400]">
    <node index="0" text="Don't stop" resource-id="com.example.demo:id/btn_pay" class="android.widget.Button" package="com.example.demo" content-desc="Pay Now" clickable="true" enabled="true" bounds="[48,1800][1032,1940]" />
  </node>
</hierarchy>`
	f.Add(seedXML)
	f.Add(`<hierarchy rotation="1"><node class="android.view.View" bounds="[0,0][2400,1080]"/></hierarchy>`)
	f.Add(`<hierarchy></hierarchy>`)
	f.Add(``)

	f.Fuzz(func(t *testing.T, raw string) {
		if len(raw) > 256*1024 {
			return
		}
		if res, err := ParseUIAutomatorXML("SER-FUZZ", raw, 1080, 2400); err == nil {
			EnrichCompactSnapshot(&res)
		}
		_ = QuoteXPathLiteral(raw)
	})
}

func FuzzParseDumpsysAndDeviceParsers(f *testing.F) {
	dumpsysTop := `ACTIVITY com.example.demo/.MainActivity 12345 pid=999
  Local Activity State:
    mResumed=true
  View Hierarchy:
    DecorView@1a2b3c[MainActivity]
      android.widget.LinearLayout{a1b2c3 V.E...... ........ 0,0-1080,2400}
        android.widget.Button{d4e5f6 VFE...C.. ........ 40,200-500,320 #7f080001 app:id/submit_btn}`
	winDump := `  Window #1 Window{abc123 u0 com.bank.app/com.bank.app.LoginActivity}:
    ty=BASE_APPLICATION fl=0x81812100 isVisible=true isOnScreen=true
  mCurrentFocus=Window{abc123 u0 com.bank.app/com.bank.app.LoginActivity}`
	pkgDump := `android.intent.action.MAIN:
  a1b2 com.example.app/.MainActivity filter 1
    Category: "android.intent.category.LAUNCHER"
  c3d4 com.example.app/com.chuckerteam.chucker.DebugActivity filter 2
    Category: "android.intent.category.LAUNCHER"`

	f.Add(dumpsysTop)
	f.Add(winDump)
	f.Add(pkgDump)
	f.Add("Physical size: 1080x2400\nOverride size: 720x1600\n")
	f.Add("  level: 85\n  temperature: 345\n")
	f.Add("mWakefulness=Awake\nDisplay Power: state=ON\n")
	f.Add("emulator-5554\tdevice\nPIXEL-01\toffline\n")
	f.Add("package:com.example.a\npackage:com.example.b\n")
	f.Add("")

	f.Fuzz(func(t *testing.T, raw string) {
		if len(raw) > 256*1024 {
			return
		}
		if res, err := ParseDumpsysActivityTop("SER-FUZZ", raw, 1080, 2400); err == nil {
			EnrichCompactSnapshot(&res)
		}
		_ = ParseWindowDumpFlagSecure(raw)
		_ = ParsePowerScreenOn(raw)
		_ = SelectPrimaryLauncherActivity(raw, "com.example.app")
		_ = parseDeviceLines(raw)
		_, _, _ = parseWMSize(raw)
		_, _, _ = parseBatteryInfo(raw)
		_ = parsePackageLines(raw)
		_, _ = parsePSNamesOutput(raw)
		_ = parseLegacyPSOutput(raw)
	})
}

func FuzzADBWireLengthPrefixed(f *testing.F) {
	f.Add([]byte("0000"))
	f.Add([]byte("0005hello"))
	f.Add([]byte("fffftruncated"))
	f.Add([]byte("ZZZZinvalid"))
	f.Add([]byte{})

	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 128*1024 {
			return
		}
		_, _ = readLengthPrefixedString(bytes.NewReader(data))
	})
}

// --- Chaos / Concurrency / Disconnect Resilience Tests ---

func TestChaos_ADBClient_TruncatedSmartSocketAndCancel(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()

	var connSeq int
	var mu sync.Mutex
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			idx := connSeq
			connSeq++
			mu.Unlock()
			go func(conn net.Conn, n int) {
				defer conn.Close()
				buf := make([]byte, 512)
				_ = conn.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
				_, _ = conn.Read(buf)
				switch n % 5 {
				case 0:
					// Abrupt EOF right after reading request
					return
				case 1:
					// Truncated status tag
					_, _ = conn.Write([]byte("OK"))
				case 2:
					// OKAY + invalid hex length
					_, _ = conn.Write([]byte("OKAYZZZZ"))
				case 3:
					// OKAY + claimed 256 bytes, only 4 bytes sent then disconnect
					_, _ = conn.Write([]byte("OKAY0100abcd"))
				case 4:
					// FAIL with truncated reason
					_, _ = conn.Write([]byte("FAIL0020short"))
				}
			}(c, idx)
		}
	}()

	client := NewClientWithConfig(Config{
		Addr:           ln.Addr().String(),
		CommandTimeout: 250 * time.Millisecond,
	})

	var wg sync.WaitGroup
	for i := 0; i < 15; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
			defer cancel()
			switch idx % 3 {
			case 0:
				_, _ = client.ListDevices(ctx)
			case 1:
				_ = client.TrackDevices(ctx, func(_ map[string]string) {})
			case 2:
				_, _ = client.ShellCommand(ctx, "SER-CHAOS", "getprop ro.product.model")
			}
		}(i)
	}
	wg.Wait()
}

func TestChaos_ADBPullFile_TruncatedSyncStream(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()

	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				readReq := func() bool {
					var lh [4]byte
					if _, err := conn.Read(lh[:]); err != nil {
						return false
					}
					buf := make([]byte, 256)
					_, _ = conn.Read(buf)
					_, _ = conn.Write([]byte("OKAY"))
					return true
				}
				if !readReq() || !readReq() {
					return
				}
				// Drain RECV header + path
				buf := make([]byte, 256)
				_, _ = conn.Read(buf)
				// Send DATA claiming 4096 bytes then send 10 bytes and drop socket
				var hdr [8]byte
				copy(hdr[0:4], "DATA")
				binary.LittleEndian.PutUint32(hdr[4:8], 4096)
				_, _ = conn.Write(hdr[:])
				_, _ = conn.Write([]byte("0123456789"))
			}(c)
		}
	}()

	client := NewClientWithConfig(Config{
		Addr:           ln.Addr().String(),
		CommandTimeout: 500 * time.Millisecond,
	})
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	if _, err := client.PullFile(ctx, "SER-1", "/sdcard/test.bin", 1024*1024); err == nil {
		t.Fatal("expected error for truncated ADB sync DATA stream")
	}
}

func TestChaos_U2CircuitBreaker_ConcurrentTripsAndResets(t *testing.T) {
	b := &u2BreakerState{disabledTil: make(map[string]time.Time)}
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			serial := fmt.Sprintf("SER-%d", idx%4)
			for j := 0; j < 200; j++ {
				switch j % 3 {
				case 0:
					b.trip(serial, time.Millisecond)
				case 1:
					_ = b.isOpen(serial)
				case 2:
					b.reset(serial)
				}
			}
		}(i)
	}
	wg.Wait()
}

// --- Benchmarks ---

func BenchmarkParseUIAutomatorXML(b *testing.B) {
	var sb strings.Builder
	sb.WriteString(`<?xml version='1.0' encoding='UTF-8' standalone='yes' ?><hierarchy rotation="0"><node index="0" class="android.widget.FrameLayout" package="com.example.shop" enabled="true" bounds="[0,0][1080,2400]">`)
	for i := 0; i < 80; i++ {
		fmt.Fprintf(&sb, `<node index="%d" text="Item %d" resource-id="com.example.shop:id/item_%d" class="android.widget.Button" package="com.example.shop" content-desc="Action %d" clickable="true" enabled="true" bounds="[%d,%d][%d,%d]"/>`,
			i, i, i, i, (i%2)*520+20, (i/2)*110+120, (i%2)*520+500, (i/2)*110+210)
	}
	sb.WriteString(`</node></hierarchy>`)
	rawXML := sb.String()

	b.SetBytes(int64(len(rawXML)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		res, err := ParseUIAutomatorXML("PIXEL-BENCH", rawXML, 1080, 2400)
		if err != nil {
			b.Fatal(err)
		}
		EnrichCompactSnapshot(&res)
	}
}

func BenchmarkParseDumpsysActivityTop(b *testing.B) {
	var sb strings.Builder
	sb.WriteString("ACTIVITY com.example.shop/.MainActivity 1234 pid=999\n  mResumed=true\n  View Hierarchy:\n    DecorView@1234[MainActivity]\n")
	for i := 0; i < 80; i++ {
		fmt.Fprintf(&sb, "      android.widget.Button{%06x VFE...C.. ........ %d,%d-%d,%d #7f08%04x app:id/btn_%d}\n",
			i+1, 20, i*60, 500, i*60+50, i+1, i)
	}
	raw := sb.String()
	b.SetBytes(int64(len(raw)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := ParseDumpsysActivityTop("PIXEL-BENCH", raw, 1080, 2400); err != nil {
			b.Fatal(err)
		}
	}
}
