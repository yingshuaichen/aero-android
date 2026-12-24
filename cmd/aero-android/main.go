package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/yingshuaichen/aero-android/pkg/android"
	"github.com/yingshuaichen/aero-android/pkg/mcp"
	"github.com/yingshuaichen/aero-android/pkg/protocol"
	"github.com/yingshuaichen/aero-android/pkg/server"
)

// version can be overridden at build time via -ldflags "-X main.version=0.3.0".
var version = "0.3.1"

func main() {
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	if len(args) == 0 {
		printUsage()
		return 0
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	cmd := strings.ToLower(strings.TrimSpace(args[0]))
	rest := args[1:]

	switch cmd {
	case "up", "serve":
		return runServe(ctx, rest)
	case "mcp":
		return runMCP(ctx, rest)
	case "skill":
		return runSkill(rest)
	case "devices", "device", "ls":
		return runDevices(ctx, rest)
	case "doctor":
		return runDoctor(ctx, rest)
	case "status":
		return runStatus(ctx, rest)
	case "wireless":
		return runWireless(ctx, rest)
	case "screenshot", "shot":
		return runScreenshot(ctx, rest)
	case "ui-tree", "tree":
		return runUITree(ctx, rest)
	case "tap":
		return runTap(ctx, rest)
	case "swipe":
		return runSwipe(ctx, rest)
	case "input":
		return runInput(ctx, rest)
	case "key":
		return runKey(ctx, rest)
	case "app", "apps":
		return runApp(ctx, rest)
	case "logs":
		return runLogs(ctx, rest)
	case "file", "files":
		return runFile(ctx, rest)
	case "webview", "webviews":
		return runWebView(ctx, rest)
	case "u2", "toasts":
		return runU2(ctx, cmd, rest)
	case "version", "-v", "--version":
		fmt.Printf("aero-android %s (%s/%s)\n", version, runtime.GOOS, runtime.GOARCH)
		return 0
	case "help", "-h", "--help":
		printUsage()
		return 0
	default:
		fmt.Fprintf(os.Stderr, "aero-android: unknown command %q (run `aero-android help`)\n", cmd)
		return 2
	}
}

func newDefaultManager() *android.Manager {
	return android.NewManager(android.ManagerConfig{EnableU2: true})
}

func runServe(ctx context.Context, args []string) int {
	fs := flag.NewFlagSet("aero-android up", flag.ContinueOnError)
	listen := fs.String("listen", "127.0.0.1:8787", "HTTP/WebSocket listen address")
	noOpen := fs.Bool("no-open", false, "Do not auto-open browser")
	adbAddr := fs.String("adb-addr", "", "ADB server host:port (defaults to 127.0.0.1:5037)")
	noAudio := fs.Bool("no-audio", false, "Disable 48kHz audio streaming")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}

	mgr := android.NewManager(android.ManagerConfig{
		ADBAddr:      *adbAddr,
		DisableAudio: *noAudio,
		EnableU2:     true,
	})
	srv, err := server.New(server.Config{Version: version, Manager: mgr})
	if err != nil {
		fmt.Fprintf(os.Stderr, "aero-android up: %v\n", err)
		return 1
	}
	defer srv.Close()

	httpSrv := &http.Server{Addr: *listen, Handler: srv, ReadHeaderTimeout: 10 * time.Second}
	urlStr := "http://" + *listen
	if strings.HasPrefix(*listen, ":") {
		urlStr = "http://127.0.0.1" + *listen
	} else if strings.HasPrefix(*listen, "0.0.0.0:") {
		urlStr = "http://127.0.0.1:" + strings.TrimPrefix(*listen, "0.0.0.0:")
	} else if strings.HasPrefix(*listen, "[::]:") {
		urlStr = "http://127.0.0.1:" + strings.TrimPrefix(*listen, "[::]:")
	}
	fmt.Printf("aero-android %s listening on %s\n", version, urlStr)
	fmt.Printf("  Web Remote (60fps Scrcpy + 48kHz Audio · Multi-Tab Pool): %s\n", urlStr)
	fmt.Printf("  Streamable HTTP MCP Endpoint:                             %s/api/v1/mcp\n", urlStr)

	if !*noOpen && !strings.EqualFold(os.Getenv("CI"), "true") {
		go func() { time.Sleep(350 * time.Millisecond); openBrowser(urlStr) }()
	}

	errCh := make(chan error, 1)
	go func() {
		if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()

	select {
	case <-ctx.Done():
		shutCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(shutCtx)
		return 0
	case err := <-errCh:
		if err != nil {
			fmt.Fprintf(os.Stderr, "aero-android up: %v\n", err)
			return 1
		}
		return 0
	}
}

func runMCP(ctx context.Context, args []string) int {
	if len(args) > 0 && strings.EqualFold(args[0], "install") {
		fs := flag.NewFlagSet("aero-android mcp install", flag.ContinueOnError)
		client := fs.String("client", "print", "Target client: "+mcp.SupportedMCPClients)
		configPath := fs.String("config", "", "Explicit target MCP JSON config path")
		name := fs.String("name", "aero-android", "Entry name under mcpServers")
		dryRun := fs.Bool("dry-run", false, "Preview without modifying files")
		useNPX := fs.Bool("npx", false, "Register portable 'npx -y aero-android mcp' command instead of absolute binary path")
		if err := fs.Parse(args[1:]); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return 0
			}
			return 2
		}
		res, err := mcp.InstallClientConfig(mcp.InstallOptions{
			Client: *client, ConfigPath: *configPath, Name: *name, DryRun: *dryRun, UseNPX: *useNPX,
		})
		if err != nil {
			fmt.Fprintf(os.Stderr, "aero-android mcp install: %v\n", err)
			return 1
		}
		return printJSON(res)
	}

	fs := flag.NewFlagSet("aero-android mcp", flag.ContinueOnError)
	serverURL := fs.String("server", mcp.DefaultLocalServerURL, "Running aero-android up URL for shared stream pool")
	directOnly := fs.Bool("direct", false, "Disable auto-attaching to a running aero-android up server")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	srv := mcp.NewServer(version, newDefaultManager())
	if err := srv.ServeStdioSmart(ctx, *serverURL, *directOnly, os.Stdin, os.Stdout, os.Stderr); err != nil {
		fmt.Fprintf(os.Stderr, "aero-android mcp: %v\n", err)
		return 1
	}
	return 0
}

func runSkill(args []string) int {
	if len(args) == 0 || !strings.EqualFold(args[0], "install") {
		fmt.Fprintln(os.Stderr, "usage: aero-android skill install --target <"+mcp.SupportedSkillTargets+"> [--dir <path>]")
		return 2
	}
	fs := flag.NewFlagSet("aero-android skill install", flag.ContinueOnError)
	target := fs.String("target", "", "Target AI tool: "+mcp.SupportedSkillTargets)
	dir := fs.String("dir", "", "Target directory when --target=dir")
	if err := fs.Parse(args[1:]); err != nil {
		return 2
	}
	res, err := mcp.InstallSkill(mcp.SkillInstallOptions{Target: *target, Dir: *dir})
	if err != nil {
		fmt.Fprintf(os.Stderr, "aero-android skill install: %v\n", err)
		return 1
	}
	return printJSON(res)
}

func runDevices(ctx context.Context, args []string) int {
	fs := flag.NewFlagSet("aero-android devices", flag.ContinueOnError)
	jsonOut := fs.Bool("json", false, "Emit JSON output")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	list, err := newDefaultManager().DiscoverDevices(ctx)
	if err != nil {
		fmt.Fprintf(os.Stderr, "aero-android devices: %v\n", err)
		return 1
	}
	if *jsonOut {
		return printJSON(map[string]any{"devices": list, "count": len(list)})
	}
	if len(list) == 0 {
		fmt.Println("No online Android devices detected.")
		return 0
	}
	for _, d := range list {
		fmt.Printf("%-26s  %-18s  %-16s  API %-2d  %-4s  %dx%d  %d%%\n",
			d.Serial, d.Model, d.EffectiveOSVersion(), d.SDKInt, d.EffectiveConnectionType(), d.Width, d.Height, d.Battery)
	}
	return 0
}

func runDoctor(ctx context.Context, args []string) int {
	fs := flag.NewFlagSet("aero-android doctor", flag.ContinueOnError)
	jsonOut := fs.Bool("json", false, "Emit JSON output")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	checks := newDefaultManager().Doctor(ctx)
	if *jsonOut {
		return printJSON(map[string]any{"version": version, "checks": checks})
	}
	for _, c := range checks {
		fmt.Printf("[%s] %-14s %s\n", strings.ToUpper(c.Status), c.ID, c.Summary)
		if c.Hint != "" {
			fmt.Printf("      hint: %s\n", c.Hint)
		}
	}
	return 0
}

func runStatus(ctx context.Context, args []string) int {
	fs := flag.NewFlagSet("aero-android status", flag.ContinueOnError)
	serial := fs.String("serial", "", "Android serial")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	st, err := newDefaultManager().InspectStatus(ctx, *serial)
	if err != nil {
		fmt.Fprintf(os.Stderr, "aero-android status: %v\n", err)
		return 1
	}
	return printJSON(st)
}

func runWireless(ctx context.Context, args []string) int {
	fs := flag.NewFlagSet("aero-android wireless", flag.ContinueOnError)
	serial := fs.String("serial", "", "USB Android serial")
	port := fs.Int("port", 5555, "TCP/IP ADB port")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	ep, err := newDefaultManager().EnableWirelessADB(ctx, *serial, *port)
	if err != nil {
		fmt.Fprintf(os.Stderr, "aero-android wireless: %v\n", err)
		return 1
	}
	return printJSON(map[string]any{"ok": true, "endpoint": ep})
}

func runScreenshot(ctx context.Context, args []string) int {
	fs := flag.NewFlagSet("aero-android screenshot", flag.ContinueOnError)
	serial := fs.String("serial", "", "Android serial")
	outPath := fs.String("out", "screenshot.png", "Output PNG path")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	raw, mime, err := newDefaultManager().Screenshot(ctx, *serial)
	if err != nil {
		fmt.Fprintf(os.Stderr, "aero-android screenshot: %v\n", err)
		return 1
	}
	if err := os.WriteFile(*outPath, raw, 0o644); err != nil {
		fmt.Fprintf(os.Stderr, "aero-android screenshot: %v\n", err)
		return 1
	}
	fmt.Printf("saved %d bytes (%s) -> %s\n", len(raw), mime, *outPath)
	return 0
}

func runUITree(ctx context.Context, args []string) int {
	fs := flag.NewFlagSet("aero-android ui-tree", flag.ContinueOnError)
	serial := fs.String("serial", "", "Android serial")
	jsonOut := fs.Bool("json", false, "Emit JSON")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	tree, err := newDefaultManager().DumpUI(ctx, *serial)
	if err != nil {
		fmt.Fprintf(os.Stderr, "aero-android ui-tree: %v\n", err)
		return 1
	}
	if *jsonOut {
		return printJSON(tree)
	}
	fmt.Printf("snapshot=%s source=%s size=%dx%d elements=%d\n",
		tree.SnapshotID, tree.DumpSource, tree.Width, tree.Height, len(tree.CompactElements))
	for _, el := range tree.CompactElements {
		label := el.Text
		if label == "" {
			label = el.ContentDesc
		}
		if label == "" {
			label = el.ResourceID
		}
		fmt.Printf("  %-5s  (%4d,%4d)  %-28s  %s\n", el.Ref, el.CenterX, el.CenterY, el.ClassName, label)
	}
	return 0
}

func runTap(ctx context.Context, args []string) int {
	fs := flag.NewFlagSet("aero-android tap", flag.ContinueOnError)
	serial := fs.String("serial", "", "Android serial")
	snap := fs.String("snapshot", "", "Expected snapshotId guard")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	pos := fs.Args()
	mgr := newDefaultManager()
	if len(pos) == 1 && (strings.HasPrefix(pos[0], "#") || strings.HasPrefix(pos[0], "@") || strings.HasPrefix(strings.ToUpper(pos[0]), "E")) {
		el, err := mgr.TapRef(ctx, *serial, pos[0], *snap)
		if err != nil {
			fmt.Fprintf(os.Stderr, "aero-android tap: %v\n", err)
			return 1
		}
		return printJSON(map[string]any{"ok": true, "tapped": el})
	}
	if len(pos) != 2 {
		fmt.Fprintln(os.Stderr, "usage: aero-android tap [--serial <id>] [--snapshot <snap>] <#E1 | x y>")
		return 2
	}
	x, err1 := strconv.Atoi(pos[0])
	y, err2 := strconv.Atoi(pos[1])
	if err1 != nil || err2 != nil {
		fmt.Fprintln(os.Stderr, "aero-android tap: x and y must be integers")
		return 2
	}
	res, err := mgr.ExecuteAction(ctx, protocol.AutomationActionPayload{Serial: *serial, Action: protocol.AutomationActionTap, X: x, Y: y})
	if err != nil {
		fmt.Fprintf(os.Stderr, "aero-android tap: %v\n", err)
		return 1
	}
	return printJSON(map[string]any{"ok": true, "message": res.Message})
}

func runSwipe(ctx context.Context, args []string) int {
	fs := flag.NewFlagSet("aero-android swipe", flag.ContinueOnError)
	serial := fs.String("serial", "", "Android serial")
	dur := fs.Int("duration", 300, "Duration ms")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	pos := fs.Args()
	if len(pos) != 4 {
		fmt.Fprintln(os.Stderr, "usage: aero-android swipe [--serial <id>] [--duration 300] <x1> <y1> <x2> <y2>")
		return 2
	}
	vals := make([]int, 4)
	for i, s := range pos {
		v, err := strconv.Atoi(s)
		if err != nil {
			fmt.Fprintln(os.Stderr, "aero-android swipe: coordinates must be integers")
			return 2
		}
		vals[i] = v
	}
	res, err := newDefaultManager().ExecuteAction(ctx, protocol.AutomationActionPayload{
		Serial: *serial, Action: protocol.AutomationActionSwipe, X: vals[0], Y: vals[1], EndX: vals[2], EndY: vals[3], DurationMs: *dur,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "aero-android swipe: %v\n", err)
		return 1
	}
	return printJSON(map[string]any{"ok": true, "message": res.Message})
}

func runInput(ctx context.Context, args []string) int {
	fs := flag.NewFlagSet("aero-android input", flag.ContinueOnError)
	serial := fs.String("serial", "", "Android serial")
	ref := fs.String("ref", "", "Optional #E1 ref")
	snap := fs.String("snapshot", "", "Optional snapshotId guard")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	text := strings.Join(fs.Args(), " ")
	if strings.TrimSpace(text) == "" {
		fmt.Fprintln(os.Stderr, "usage: aero-android input [--serial <id>] [--ref #E1] [--snapshot <snap>] <text>")
		return 2
	}
	if err := newDefaultManager().InputRef(ctx, *serial, *ref, *snap, text); err != nil {
		fmt.Fprintf(os.Stderr, "aero-android input: %v\n", err)
		return 1
	}
	return printJSON(map[string]any{"ok": true})
}

func runKey(ctx context.Context, args []string) int {
	fs := flag.NewFlagSet("aero-android key", flag.ContinueOnError)
	serial := fs.String("serial", "", "Android serial")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 1 {
		fmt.Fprintln(os.Stderr, "usage: aero-android key [--serial <id>] <home|back|recents|enter|delete|power|lock|wake|volume_up|volume_down|mute>")
		return 2
	}
	if err := newDefaultManager().PressNamedKey(ctx, *serial, fs.Arg(0)); err != nil {
		fmt.Fprintf(os.Stderr, "aero-android key: %v\n", err)
		return 1
	}
	return printJSON(map[string]any{"ok": true, "key": fs.Arg(0)})
}

func runApp(ctx context.Context, args []string) int {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "usage: aero-android app <ls|install|launch|stop|uninstall|clear> ...")
		return 2
	}
	sub := strings.ToLower(args[0])
	fs := flag.NewFlagSet("aero-android app "+sub, flag.ContinueOnError)
	serial := fs.String("serial", "", "Android serial")
	includeSys := fs.Bool("system", false, "Include system apps")
	if err := fs.Parse(args[1:]); err != nil {
		return 2
	}
	mgr := newDefaultManager()
	switch sub {
	case "ls", "list":
		apps, err := mgr.ListApps(ctx, *serial, *includeSys)
		if err != nil {
			fmt.Fprintf(os.Stderr, "aero-android app ls: %v\n", err)
			return 1
		}
		return printJSON(map[string]any{"apps": apps, "count": len(apps)})
	case "install":
		if fs.NArg() != 1 {
			fmt.Fprintln(os.Stderr, "usage: aero-android app install [--serial <id>] <file.apk>")
			return 2
		}
		if err := mgr.InstallApp(ctx, *serial, fs.Arg(0)); err != nil {
			fmt.Fprintf(os.Stderr, "aero-android app install: %v\n", err)
			return 1
		}
		return printJSON(map[string]any{"ok": true})
	case "launch", "start":
		if fs.NArg() != 1 {
			fmt.Fprintln(os.Stderr, "usage: aero-android app launch [--serial <id>] <packageName>")
			return 2
		}
		if err := mgr.LaunchApp(ctx, *serial, fs.Arg(0)); err != nil {
			fmt.Fprintf(os.Stderr, "aero-android app launch: %v\n", err)
			return 1
		}
		return printJSON(map[string]any{"ok": true})
	case "stop", "terminate":
		if fs.NArg() != 1 {
			fmt.Fprintln(os.Stderr, "usage: aero-android app stop [--serial <id>] <packageName>")
			return 2
		}
		if err := mgr.StopApp(ctx, *serial, fs.Arg(0)); err != nil {
			fmt.Fprintf(os.Stderr, "aero-android app stop: %v\n", err)
			return 1
		}
		return printJSON(map[string]any{"ok": true})
	case "uninstall", "rm":
		if fs.NArg() != 1 {
			fmt.Fprintln(os.Stderr, "usage: aero-android app uninstall [--serial <id>] <packageName>")
			return 2
		}
		if err := mgr.UninstallApp(ctx, *serial, fs.Arg(0)); err != nil {
			fmt.Fprintf(os.Stderr, "aero-android app uninstall: %v\n", err)
			return 1
		}
		return printJSON(map[string]any{"ok": true})
	case "clear":
		if fs.NArg() != 1 {
			fmt.Fprintln(os.Stderr, "usage: aero-android app clear [--serial <id>] <packageName>")
			return 2
		}
		if err := mgr.ClearAppData(ctx, *serial, fs.Arg(0)); err != nil {
			fmt.Fprintf(os.Stderr, "aero-android app clear: %v\n", err)
			return 1
		}
		return printJSON(map[string]any{"ok": true})
	default:
		fmt.Fprintf(os.Stderr, "aero-android app: unknown subcommand %q\n", sub)
		return 2
	}
}

func runLogs(ctx context.Context, args []string) int {
	fs := flag.NewFlagSet("aero-android logs", flag.ContinueOnError)
	serial := fs.String("serial", "", "Android serial")
	lines := fs.Int("lines", 150, "Maximum logcat lines")
	filter := fs.String("filter", "", "Optional substring filter")
	jsonOut := fs.Bool("json", false, "Emit JSON")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	out, err := newDefaultManager().DumpLogs(ctx, *serial, *lines, *filter)
	if err != nil {
		fmt.Fprintf(os.Stderr, "aero-android logs: %v\n", err)
		return 1
	}
	if *jsonOut {
		return printJSON(map[string]any{"lines": out, "count": len(out)})
	}
	for _, l := range out {
		fmt.Println(l)
	}
	return 0
}

func runFile(ctx context.Context, args []string) int {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "usage: aero-android file <ls|push|pull> ...")
		return 2
	}
	sub := strings.ToLower(args[0])
	fs := flag.NewFlagSet("aero-android file "+sub, flag.ContinueOnError)
	serial := fs.String("serial", "", "Android serial")
	if err := fs.Parse(args[1:]); err != nil {
		return 2
	}
	mgr := newDefaultManager()
	switch sub {
	case "ls", "list":
		dir := android.DefaultRemoteDownloadDir
		if fs.NArg() >= 1 {
			dir = fs.Arg(0)
		}
		entries, err := mgr.ListFiles(ctx, *serial, dir)
		if err != nil {
			fmt.Fprintf(os.Stderr, "aero-android file ls: %v\n", err)
			return 1
		}
		return printJSON(map[string]any{"entries": entries, "count": len(entries)})
	case "push":
		if fs.NArg() < 1 {
			fmt.Fprintln(os.Stderr, "usage: aero-android file push [--serial <id>] <localPath> [remoteDir]")
			return 2
		}
		dir := android.DefaultRemoteDownloadDir
		if fs.NArg() >= 2 {
			dir = fs.Arg(1)
		}
		res, err := mgr.PushFile(ctx, *serial, fs.Arg(0), dir)
		if err != nil {
			fmt.Fprintf(os.Stderr, "aero-android file push: %v\n", err)
			return 1
		}
		return printJSON(res)
	case "pull":
		if fs.NArg() != 2 {
			fmt.Fprintln(os.Stderr, "usage: aero-android file pull [--serial <id>] <remotePath> <localOutPath>")
			return 2
		}
		raw, err := mgr.PullFile(ctx, *serial, fs.Arg(0))
		if err != nil {
			fmt.Fprintf(os.Stderr, "aero-android file pull: %v\n", err)
			return 1
		}
		if err := os.WriteFile(fs.Arg(1), raw, 0o644); err != nil {
			fmt.Fprintf(os.Stderr, "aero-android file pull: %v\n", err)
			return 1
		}
		fmt.Printf("pulled %d bytes -> %s\n", len(raw), fs.Arg(1))
		return 0
	default:
		fmt.Fprintf(os.Stderr, "aero-android file: unknown subcommand %q\n", sub)
		return 2
	}
}

func runWebView(ctx context.Context, args []string) int {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "usage: aero-android webview <ls|eval> ...")
		return 2
	}
	sub := strings.ToLower(args[0])
	fs := flag.NewFlagSet("aero-android webview "+sub, flag.ContinueOnError)
	serial := fs.String("serial", "", "Android serial")
	socket := fs.String("socket", "", "WebView DevTools socket name")
	target := fs.String("target", "", "CDP target page ID")
	if err := fs.Parse(args[1:]); err != nil {
		return 2
	}
	mgr := newDefaultManager()
	switch sub {
	case "ls", "list":
		list, err := mgr.ListWebViews(ctx, *serial)
		if err != nil {
			fmt.Fprintf(os.Stderr, "aero-android webview ls: %v\n", err)
			return 1
		}
		return printJSON(map[string]any{"webviews": list, "count": len(list)})
	case "eval":
		expr := strings.Join(fs.Args(), " ")
		if strings.TrimSpace(expr) == "" {
			fmt.Fprintln(os.Stderr, "usage: aero-android webview eval [--serial <id>] [--socket <sock>] [--target <id>] <jsExpression>")
			return 2
		}
		res, err := mgr.EvalWebView(ctx, *serial, *socket, *target, expr)
		if err != nil {
			fmt.Fprintf(os.Stderr, "aero-android webview eval: %v\n", err)
			return 1
		}
		return printJSON(res)
	default:
		fmt.Fprintf(os.Stderr, "aero-android webview: unknown subcommand %q\n", sub)
		return 2
	}
}

func runU2(ctx context.Context, cmd string, args []string) int {
	sub := "toasts"
	if cmd == "u2" && len(args) > 0 {
		sub = strings.ToLower(args[0])
		args = args[1:]
	}
	fs := flag.NewFlagSet("aero-android u2 "+sub, flag.ContinueOnError)
	serial := fs.String("serial", "", "Android serial")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	mgr := newDefaultManager()
	switch sub {
	case "toasts", "toast":
		list, err := mgr.GetToasts(ctx, *serial)
		if err != nil {
			fmt.Fprintf(os.Stderr, "aero-android u2 toasts: %v\n", err)
			return 1
		}
		return printJSON(map[string]any{"toasts": list, "count": len(list)})
	case "dump":
		tree, err := mgr.DumpUI(ctx, *serial)
		if err != nil {
			fmt.Fprintf(os.Stderr, "aero-android u2 dump: %v\n", err)
			return 1
		}
		return printJSON(tree)
	default:
		fmt.Fprintln(os.Stderr, "usage: aero-android u2 <toasts|dump> [--serial <id>]")
		return 2
	}
}

func printJSON(v any) int {
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		fmt.Fprintf(os.Stderr, "encode json: %v\n", err)
		return 1
	}
	return 0
}

func openBrowser(urlStr string) {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", urlStr)
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", urlStr)
	default:
		cmd = exec.Command("xdg-open", urlStr)
	}
	_ = cmd.Start()
}

func printUsage() {
	fmt.Printf(`aero-android %s — Pure-Go 6-in-1 Android Engine (ADB Smart Socket + 60fps Scrcpy + Zero-Install aero-u2 + IME + WebView CDP + MCP)

Usage:
  aero-android up [--listen 127.0.0.1:8787] [--no-open]   Start 60fps WebCodecs + 48kHz Audio Multi-Tab Remote & HTTP MCP
  aero-android mcp [--direct]                              Run stdio MCP Server (auto-shares running 'up' stream pool)
  aero-android mcp install --client <cursor|claude-code|codex|antigravity|trae|trae-cn|windsurf|vscode|cline|roo-code|kiro|gemini-cli|qwen-code|opencode|cherry-studio|print> [--npx]
  aero-android skill install --target <codex|claude-code|antigravity|cursor|trae|windsurf|gemini-cli|qwen-code|opencode|agents|dir>

Device & Automation CLI:
  aero-android doctor [--json]                             Diagnose ADB 5037, scrcpy-server, IME, USB auth & ROM quirks
  aero-android devices [--json]                            List connected Android USB & Wi-Fi devices
  aero-android status [--serial <id>]                      Inspect active UI tree engine, IME & device telemetry
  aero-android wireless [--serial <id>] [--port 5555]      Switch USB Android device to Wi-Fi TCP/IP ADB
  aero-android screenshot [--out screen.png]               Capture PNG screenshot via pure-Go ADB
  aero-android ui-tree [--json]                            Dump compact #E1 UI tree with snapshotId popup guard
  aero-android tap [--snapshot <snap>] <#E1 | x y>         Tap #E1 ref (with popup guard) or coordinates
  aero-android swipe <x1> <y1> <x2> <y2>                   Perform touch swipe
  aero-android input [--ref #E1] <text>                    Inject UTF-8 / CJK / Emoji text via embedded IME
  aero-android key <home|back|recents|enter|power|...>     Press Android key
  aero-android app <ls|install|launch|stop|uninstall|clear> Manage .apk packages (smart launcher & pm clear)
  aero-android logs [--lines 150] [--filter <text>]        Dump filtered logcat lines
  aero-android file <ls|push|pull>                         Browse & transfer files over pure-Go ADB SYNC
  aero-android webview <ls|eval>                           Inspect & evaluate JS inside Android WebView / Chrome (CDP)
  aero-android u2 <toasts|dump>                            Query resident aero-u2 Toasts & fast UI hierarchy
`, version)
}
