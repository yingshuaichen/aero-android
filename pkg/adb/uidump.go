package adb

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/yingshuaichen/aero-android/pkg/protocol"
)

const (
	yadbRemotePath                = "/data/local/tmp/yadb"
	yadbCheckTimeout              = 1200 * time.Millisecond
	yadbDumpTimeout               = 2500 * time.Millisecond
	yadbCheckCmd                  = "test -f /data/local/tmp/yadb && echo YADB_OK"
	yadbDumpCmd                   = "app_process -Djava.class.path=/data/local/tmp/yadb /data/local/tmp com.ysbing.yadb.Main -layout && cat /sdcard/yadb_layout_dump.xml 2>/dev/null; rm -f /sdcard/yadb_layout_dump.xml"
	uiAutomatorDumpTimeout        = 8 * time.Second
	dumpsysTopTimeout             = 5 * time.Second
	uiAutomatorDumpCmd            = "uiautomator dump --compressed /data/local/tmp/aerotest-uidump.xml && cat /data/local/tmp/aerotest-uidump.xml; rm -f /data/local/tmp/aerotest-uidump.xml"
	uiAutomatorCompressedRetryCmd = "uiautomator dump --compressed /sdcard/window_dump.xml && cat /sdcard/window_dump.xml; rm -f /sdcard/window_dump.xml"
	uiAutomatorLegacyRetryCmd     = "uiautomator dump /sdcard/window_dump.xml && cat /sdcard/window_dump.xml; rm -f /sdcard/window_dump.xml"
)

var (
	xmlBoundsPattern      = regexp.MustCompile(`\[(-?\d+),(-?\d+)\]\[(-?\d+),(-?\d+)\]`)
	dumpsysActivityHeader = regexp.MustCompile(`^ACTIVITY\s+([^\s]+)`)
	dumpsysViewLine       = regexp.MustCompile(`^([^\s{]+)\{[0-9a-fA-F]+\s+([^\s]+)\s+([^\s]+)\s+(-?\d+),(-?\d+)-(-?\d+),(-?\d+)(?:\s+#[0-9a-fA-F]+(?:\s+([^\s}]+))?)?.*\}$`)
	dumpsysDecorLine      = regexp.MustCompile(`^([A-Za-z0-9_.$]+)@[0-9a-fA-F]+(?:\[(.*)\])?$`)
	validXMLTagPattern    = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_.-]*$`)
)

// DumpUIHierarchy inspects the active screen UI hierarchy on `serial`.
// Delegates to DumpUIHierarchyDualEngine:
// Engine 0 (fast primary): zero-install resident `aero-u2.dex` (`waitIdle=0`, ~80-200ms).
// Engine 1 (fallback): `yadb` via `app_process` (2.5s timeout).
// Engine 2 (fallback): `uiautomator dump --compressed` (8s timeout).
// Engine 3 (last resort): `dumpsys activity top` (5s timeout).
func (c *Client) DumpUIHierarchy(ctx context.Context, serial string, fallbackWidth, fallbackHeight int) (protocol.UIHierarchyResult, error) {
	res, _, err := c.DumpUIHierarchyDualEngine(ctx, serial, fallbackWidth, fallbackHeight)
	return res, err
}

// DumpUIHierarchyDualEngine performs multi-engine UI hierarchy extraction:
// tries zero-install resident `aero-u2.dex` first, falling back seamlessly through
// `yadb` -> `uiautomator dump` (`"uiautomator_fallback"`) -> `dumpsys activity top`.
func (c *Client) DumpUIHierarchyDualEngine(ctx context.Context, serial string, fallbackWidth, fallbackHeight int) (protocol.UIHierarchyResult, string, error) {
	serial = strings.TrimSpace(serial)
	if serial == "" {
		return protocol.UIHierarchyResult{}, "", errors.New("adb ui dump: device serial must not be empty")
	}

	// Engine 0: Zero-install resident `aero-u2.dex` over localabstract:aero_u2 (waitIdle=0, ~80-200ms).
	if !isU2EnvDisabled() && !globalU2Breaker.isOpen(serial) {
		if res, u2Err := c.DumpUIHierarchyViaU2(ctx, serial, fallbackWidth, fallbackHeight, 0); u2Err == nil {
			return res, protocol.UIDumpSourceAeroU2, nil
		}
	}

	// Engine 1: fast yadb app_process dump (2.5s short timeout to prevent dynamic carousel/timer hangs).
	if c.ensureYADBAvailable(ctx, serial) {
		yadbOut, yadbErr := c.ShellCommandWithTimeout(ctx, serial, yadbDumpCmd, yadbDumpTimeout)
		if yadbErr == nil {
			if res, parseErr := ParseUIAutomatorXML(serial, yadbOut, fallbackWidth, fallbackHeight); parseErr == nil {
				res.DumpSource = protocol.UIDumpSourceYADB
				return res, protocol.UIDumpSourceYADB, nil
			}
		} else if ctx.Err() != nil {
			return protocol.UIHierarchyResult{}, "", wrapCtxErr(ctx, yadbErr)
		}
	}

	var uiAutoErr error
	xmlOut, err := c.ShellCommandWithTimeout(ctx, serial, uiAutomatorDumpCmd, uiAutomatorDumpTimeout)
	if err == nil {
		res, parseErr := ParseUIAutomatorXML(serial, xmlOut, fallbackWidth, fallbackHeight)
		if parseErr == nil {
			return res, protocol.DegradedModeUIAutomatorFallback, nil
		}
		uiAutoErr = parseErr
	} else {
		uiAutoErr = err
		if ctx.Err() != nil {
			return protocol.UIHierarchyResult{}, "", wrapCtxErr(ctx, err)
		}
	}

	// Retry once via /sdcard/window_dump.xml (--compressed by default, or uncompressed if legacy Android 4.4 uiautomator rejected --compressed).
	retryCmd := uiAutomatorCompressedRetryCmd
	lowerFirstOut := strings.ToLower(xmlOut)
	if strings.Contains(lowerFirstOut, "usage:") || strings.Contains(lowerFirstOut, "unknown option") || strings.Contains(lowerFirstOut, "invalid") {
		retryCmd = uiAutomatorLegacyRetryCmd
	}
	retryOut, retryErr := c.ShellCommandWithTimeout(ctx, serial, retryCmd, uiAutomatorDumpTimeout)
	if retryErr == nil {
		if res, parseErr := ParseUIAutomatorXML(serial, retryOut, fallbackWidth, fallbackHeight); parseErr == nil {
			return res, protocol.DegradedModeUIAutomatorFallback, nil
		}
	} else if ctx.Err() != nil {
		return protocol.UIHierarchyResult{}, "", wrapCtxErr(ctx, retryErr)
	}

	dumpsysOut, dsErr := c.ShellCommandWithTimeout(ctx, serial, "dumpsys activity top", dumpsysTopTimeout)
	if dsErr != nil {
		return protocol.UIHierarchyResult{}, "", fmt.Errorf("adb ui dump failed on %s (uiautomator: %v; dumpsys fallback: %w)", serial, uiAutoErr, dsErr)
	}

	res, parseErr := ParseDumpsysActivityTop(serial, dumpsysOut, fallbackWidth, fallbackHeight)
	if parseErr != nil {
		return protocol.UIHierarchyResult{}, "", fmt.Errorf("adb ui dump failed on %s (uiautomator: %v; dumpsys parse: %w)", serial, uiAutoErr, parseErr)
	}
	return res, "dumpsys_fallback", nil
}

func (c *Client) ensureYADBAvailable(ctx context.Context, serial string) bool {
	if out, err := c.ShellCommandWithTimeout(ctx, serial, yadbCheckCmd, yadbCheckTimeout); err == nil && strings.Contains(out, "YADB_OK") {
		return true
	}
	var jarPath string
	for _, key := range []string{"AERO_ANDROID_YADB_JAR", "AEROTEST_YADB_JAR"} {
		if v := strings.TrimSpace(os.Getenv(key)); v != "" {
			jarPath = v
			break
		}
	}
	if jarPath == "" {
		return false
	}
	info, err := os.Stat(jarPath)
	if err != nil || info.IsDir() || info.Size() == 0 {
		return false
	}
	pushCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	return c.PushFile(pushCtx, serial, jarPath, yadbRemotePath, 0o644) == nil
}

type xmlHierarchy struct {
	XMLName  xml.Name  `xml:"hierarchy"`
	Rotation string    `xml:"rotation,attr"`
	Nodes    []xmlNode `xml:"node"`
}

type xmlNode struct {
	Index       string    `xml:"index,attr"`
	Text        string    `xml:"text,attr"`
	ResourceID  string    `xml:"resource-id,attr"`
	ClassName   string    `xml:"class,attr"`
	PackageName string    `xml:"package,attr"`
	ContentDesc string    `xml:"content-desc,attr"`
	Checkable   string    `xml:"checkable,attr"`
	Checked     string    `xml:"checked,attr"`
	Clickable   string    `xml:"clickable,attr"`
	Enabled     string    `xml:"enabled,attr"`
	Focusable   string    `xml:"focusable,attr"`
	Scrollable  string    `xml:"scrollable,attr"`
	Selected    string    `xml:"selected,attr"`
	Bounds      string    `xml:"bounds,attr"`
	Children    []xmlNode `xml:"node"`
}

// ParseUIAutomatorXML parses `uiautomator dump` output into a locator-enriched UIHierarchyResult.
func ParseUIAutomatorXML(serial, rawOutput string, fallbackWidth, fallbackHeight int) (protocol.UIHierarchyResult, error) {
	startIdx := strings.Index(rawOutput, "<hierarchy")
	endIdx := strings.LastIndex(rawOutput, "</hierarchy>")
	if startIdx < 0 || endIdx < startIdx {
		return protocol.UIHierarchyResult{}, fmt.Errorf("uiautomator output missing <hierarchy> XML (%s)", summarizeSnippet(rawOutput))
	}
	xmlSlice := rawOutput[startIdx : endIdx+len("</hierarchy>")]

	var h xmlHierarchy
	if err := xml.Unmarshal([]byte(xmlSlice), &h); err != nil {
		return protocol.UIHierarchyResult{}, fmt.Errorf("parse uiautomator XML: %w", err)
	}
	if len(h.Nodes) == 0 {
		return protocol.UIHierarchyResult{}, errors.New("uiautomator XML contains zero root nodes")
	}

	var root protocol.UINode
	if len(h.Nodes) == 1 {
		root = convertXMLNode(h.Nodes[0], "0", 0)
	} else {
		children := make([]protocol.UINode, len(h.Nodes))
		var union protocol.UIBounds
		for i, xn := range h.Nodes {
			child := convertXMLNode(xn, fmt.Sprintf("0.%d", i), i)
			children[i] = child
			union = unionBounds(union, child.Bounds, i == 0)
		}
		root = protocol.UINode{
			ID:        "0",
			Index:     0,
			ClassName: "hierarchy",
			Enabled:   true,
			Bounds:    union,
			Children:  children,
		}
	}

	PopulateNodeLocators(&root)

	rot, _ := strconv.Atoi(strings.TrimSpace(h.Rotation))
	w, hPx := resolveHierarchyDimensions(root, rot, fallbackWidth, fallbackHeight)

	return protocol.UIHierarchyResult{
		Serial:     serial,
		Width:      w,
		Height:     hPx,
		DumpSource: protocol.UIDumpSourceUIAutomator,
		CapturedAt: time.Now().UnixMilli(),
		Root:       root,
	}, nil
}

func convertXMLNode(xn xmlNode, id string, fallbackIdx int) protocol.UINode {
	idx, err := strconv.Atoi(strings.TrimSpace(xn.Index))
	if err != nil {
		idx = fallbackIdx
	}
	node := protocol.UINode{
		ID:          id,
		Index:       idx,
		ClassName:   strings.TrimSpace(xn.ClassName),
		PackageName: strings.TrimSpace(xn.PackageName),
		ResourceID:  strings.TrimSpace(xn.ResourceID),
		Text:        xn.Text,
		ContentDesc: xn.ContentDesc,
		Checkable:   strings.EqualFold(xn.Checkable, "true"),
		Checked:     strings.EqualFold(xn.Checked, "true"),
		Clickable:   strings.EqualFold(xn.Clickable, "true"),
		Enabled:     strings.EqualFold(xn.Enabled, "true"),
		Focusable:   strings.EqualFold(xn.Focusable, "true"),
		Scrollable:  strings.EqualFold(xn.Scrollable, "true"),
		Selected:    strings.EqualFold(xn.Selected, "true"),
		Bounds:      parseXMLBounds(xn.Bounds),
	}
	if len(xn.Children) > 0 {
		node.Children = make([]protocol.UINode, len(xn.Children))
		for i, child := range xn.Children {
			node.Children[i] = convertXMLNode(child, fmt.Sprintf("%s.%d", id, i), i)
		}
	}
	return node
}

func parseXMLBounds(raw string) protocol.UIBounds {
	m := xmlBoundsPattern.FindStringSubmatch(raw)
	if len(m) != 5 {
		return protocol.UIBounds{}
	}
	l, _ := strconv.Atoi(m[1])
	t, _ := strconv.Atoi(m[2])
	r, _ := strconv.Atoi(m[3])
	b, _ := strconv.Atoi(m[4])
	return protocol.UIBounds{Left: l, Top: t, Right: r, Bottom: b}
}

type activityDumpSection struct {
	component string
	pkg       string
	resumed   bool
	viewLines []indentedLine
}

type indentedLine struct {
	indent int
	text   string
}

type draftViewNode struct {
	indent       int
	node         protocol.UINode
	inferredSize bool
	children     []*draftViewNode
}

// ParseDumpsysActivityTop parses `dumpsys activity top` `View Hierarchy:` indented output into a UIHierarchyResult.
func ParseDumpsysActivityTop(serial, rawOutput string, fallbackWidth, fallbackHeight int) (protocol.UIHierarchyResult, error) {
	sections := extractActivityViewSections(rawOutput)
	var chosen *activityDumpSection
	for i := range sections {
		if len(sections[i].viewLines) == 0 {
			continue
		}
		if sections[i].resumed {
			chosen = &sections[i]
		} else if chosen == nil || !chosen.resumed {
			// Prefer the last (topmost foreground) section if none explicitly reports mResumed=true.
			chosen = &sections[i]
		}
	}
	if chosen == nil || len(chosen.viewLines) == 0 {
		return protocol.UIHierarchyResult{}, errors.New("dumpsys activity top contains no View Hierarchy section")
	}

	var roots []*draftViewNode
	var stack []*draftViewNode

	for _, il := range chosen.viewLines {
		parsed, ok := parseSingleDumpsysViewLine(il.text, chosen.pkg, fallbackWidth, fallbackHeight)
		if !ok {
			continue
		}
		parsed.indent = il.indent

		for len(stack) > 0 && stack[len(stack)-1].indent >= il.indent {
			stack = stack[:len(stack)-1]
		}

		if len(stack) == 0 {
			roots = append(roots, parsed)
		} else {
			parent := stack[len(stack)-1]
			parsed.node.Bounds = protocol.UIBounds{
				Left:   parent.node.Bounds.Left + parsed.node.Bounds.Left,
				Top:    parent.node.Bounds.Top + parsed.node.Bounds.Top,
				Right:  parent.node.Bounds.Left + parsed.node.Bounds.Right,
				Bottom: parent.node.Bounds.Top + parsed.node.Bounds.Bottom,
			}
			parent.children = append(parent.children, parsed)
		}
		stack = append(stack, parsed)
	}

	if len(roots) == 0 {
		return protocol.UIHierarchyResult{}, errors.New("failed to parse any View nodes from dumpsys activity top")
	}

	var root protocol.UINode
	if len(roots) == 1 {
		root = materializeDraftNode(roots[0], "0", 0)
	} else {
		children := make([]protocol.UINode, len(roots))
		var union protocol.UIBounds
		for i, rn := range roots {
			c := materializeDraftNode(rn, fmt.Sprintf("0.%d", i), i)
			children[i] = c
			union = unionBounds(union, c.Bounds, i == 0)
		}
		root = protocol.UINode{
			ID:          "0",
			Index:       0,
			ClassName:   "hierarchy",
			PackageName: chosen.pkg,
			Enabled:     true,
			Bounds:      union,
			Children:    children,
		}
	}

	PopulateNodeLocators(&root)
	w, hPx := resolveHierarchyDimensions(root, 0, fallbackWidth, fallbackHeight)

	return protocol.UIHierarchyResult{
		Serial:      serial,
		WindowTitle: chosen.component,
		Width:       w,
		Height:      hPx,
		DumpSource:  protocol.UIDumpSourceDumpsysActivity,
		CapturedAt:  time.Now().UnixMilli(),
		Root:        root,
	}, nil
}

func extractActivityViewSections(rawOutput string) []activityDumpSection {
	var sections []activityDumpSection
	cur := activityDumpSection{}
	inViewHierarchy := false
	vhIndent := 0

	flushCur := func() {
		if cur.component != "" || len(cur.viewLines) > 0 {
			sections = append(sections, cur)
		}
		cur = activityDumpSection{}
		inViewHierarchy = false
	}

	for _, rawLine := range strings.Split(rawOutput, "\n") {
		trimmedRight := strings.TrimRight(rawLine, "\r\n")
		trimmed := strings.TrimSpace(trimmedRight)
		if trimmed == "" {
			continue
		}
		indent := countLeadingSpaces(trimmedRight)

		if m := dumpsysActivityHeader.FindStringSubmatch(trimmed); len(m) == 2 {
			flushCur()
			cur.component = m[1]
			if slashIdx := strings.IndexByte(m[1], '/'); slashIdx > 0 {
				cur.pkg = m[1][:slashIdx]
			}
			continue
		}

		if inViewHierarchy {
			if indent <= vhIndent {
				inViewHierarchy = false
			} else {
				cur.viewLines = append(cur.viewLines, indentedLine{indent: indent, text: trimmed})
				continue
			}
		}

		if strings.Contains(trimmed, "mResumed=true") {
			cur.resumed = true
		}
		if trimmed == "View Hierarchy:" {
			inViewHierarchy = true
			vhIndent = indent
		}
	}
	flushCur()
	return sections
}

func parseSingleDumpsysViewLine(line, pkg string, fallbackWidth, fallbackHeight int) (*draftViewNode, bool) {
	if m := dumpsysViewLine.FindStringSubmatch(line); len(m) == 9 {
		cls := m[1]
		flags1 := m[2]
		flags2 := m[3]
		l, _ := strconv.Atoi(m[4])
		t, _ := strconv.Atoi(m[5])
		r, _ := strconv.Atoi(m[6])
		b, _ := strconv.Atoi(m[7])
		resID := strings.TrimSpace(m[8])
		if strings.HasPrefix(resID, "app:id/") && pkg != "" {
			resID = pkg + ":id/" + strings.TrimPrefix(resID, "app:id/")
		}

		focusable := len(flags1) > 1 && flags1[1] == 'F'
		enabled := len(flags1) > 2 && flags1[2] == 'E'
		hasScrollbars := (len(flags1) > 4 && flags1[4] == 'H') || (len(flags1) > 5 && flags1[5] == 'V')
		clickable := len(flags1) > 6 && flags1[6] == 'C'
		selected := len(flags2) > 2 && flags2[2] == 'S'
		scrollable := hasScrollbars || isKnownScrollContainer(cls)

		return &draftViewNode{
			node: protocol.UINode{
				ClassName:   cls,
				PackageName: pkg,
				ResourceID:  resID,
				Clickable:   clickable,
				Enabled:     enabled,
				Focusable:   focusable,
				Scrollable:  scrollable,
				Selected:    selected,
				Bounds:      protocol.UIBounds{Left: l, Top: t, Right: r, Bottom: b},
			},
		}, true
	}

	if m := dumpsysDecorLine.FindStringSubmatch(line); len(m) >= 2 {
		cls := m[1]
		bounds := protocol.UIBounds{}
		if fallbackWidth > 0 && fallbackHeight > 0 {
			bounds = protocol.UIBounds{Left: 0, Top: 0, Right: fallbackWidth, Bottom: fallbackHeight}
		}
		return &draftViewNode{
			inferredSize: true,
			node: protocol.UINode{
				ClassName:   cls,
				PackageName: pkg,
				Enabled:     true,
				Bounds:      bounds,
			},
		}, true
	}

	return nil, false
}

func materializeDraftNode(d *draftViewNode, id string, idx int) protocol.UINode {
	out := d.node
	out.ID = id
	out.Index = idx
	if len(d.children) > 0 {
		out.Children = make([]protocol.UINode, len(d.children))
		var childUnion protocol.UIBounds
		for i, c := range d.children {
			mc := materializeDraftNode(c, fmt.Sprintf("%s.%d", id, i), i)
			out.Children[i] = mc
			childUnion = unionBounds(childUnion, mc.Bounds, i == 0)
		}
		if d.inferredSize && (childUnion.Right > out.Bounds.Right || childUnion.Bottom > out.Bounds.Bottom) {
			out.Bounds = unionBounds(out.Bounds, childUnion, out.Bounds.Right == 0 && out.Bounds.Bottom == 0)
		}
	}
	return out
}

func isKnownScrollContainer(cls string) bool {
	return strings.Contains(cls, "RecyclerView") ||
		strings.Contains(cls, "ScrollView") ||
		strings.Contains(cls, "ListView") ||
		strings.Contains(cls, "ViewPager")
}

func countLeadingSpaces(s string) int {
	n := 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case ' ':
			n++
		case '\t':
			n += 4
		default:
			return n
		}
	}
	return n
}

// QuoteXPathLiteral safely quotes arbitrary text for XPath 1.0 predicates, using concat(...) whenever single quotes appear.
func QuoteXPathLiteral(s string) string {
	if !strings.ContainsRune(s, '\'') {
		return "'" + s + "'"
	}
	parts := strings.Split(s, "'")
	args := make([]string, 0, len(parts)*2)
	for i, part := range parts {
		if i > 0 {
			args = append(args, `"`+`'`+`"`)
		}
		if part != "" {
			args = append(args, "'"+part+"'")
		}
	}
	if len(args) == 1 {
		return args[0]
	}
	return "concat(" + strings.Join(args, ", ") + ")"
}

// PopulateNodeLocators computes tree-wide uniqueness counts and assigns ID, ByID, ByAccessibilityID,
// ByText, safe XPath, and SemanticFingerprint (`pkg|resourceId|className|textOrDesc`) on every node.
func PopulateNodeLocators(root *protocol.UINode) {
	if root == nil {
		return
	}

	resCounts := make(map[string]int)
	descCounts := make(map[string]int)
	textCounts := make(map[string]int)

	var countWalk func(n *protocol.UINode)
	countWalk = func(n *protocol.UINode) {
		if n.ResourceID != "" {
			resCounts[n.ResourceID]++
		}
		if n.ContentDesc != "" {
			descCounts[n.ContentDesc]++
		}
		if n.Text != "" {
			textCounts[n.Text]++
		}
		for i := range n.Children {
			countWalk(&n.Children[i])
		}
	}
	countWalk(root)

	var populateWalk func(n *protocol.UINode, id string, hierPath string)
	populateWalk = func(n *protocol.UINode, id string, hierPath string) {
		n.ID = id

		var xpath string
		switch {
		case n.ResourceID != "" && resCounts[n.ResourceID] == 1:
			xpath = "//*[@resource-id=" + QuoteXPathLiteral(n.ResourceID) + "]"
		case n.ContentDesc != "" && descCounts[n.ContentDesc] == 1:
			xpath = "//*[@content-desc=" + QuoteXPathLiteral(n.ContentDesc) + "]"
		case n.Text != "" && textCounts[n.Text] == 1:
			tag := "*"
			if validXMLTagPattern.MatchString(n.ClassName) {
				tag = n.ClassName
			}
			xpath = "//" + tag + "[@text=" + QuoteXPathLiteral(n.Text) + "]"
		default:
			xpath = hierPath
		}

		label := n.Text
		if label == "" {
			label = n.ContentDesc
		}

		n.Locators = protocol.UILocators{
			ByID:                n.ResourceID,
			ByAccessibilityID:   n.ContentDesc,
			ByText:              n.Text,
			XPath:               xpath,
			SemanticFingerprint: fmt.Sprintf("%s|%s|%s|%s", n.PackageName, n.ResourceID, n.ClassName, label),
		}

		classCounters := make(map[string]int, len(n.Children))
		for i := range n.Children {
			child := &n.Children[i]
			child.Index = i
			tag := "*"
			if validXMLTagPattern.MatchString(child.ClassName) {
				tag = child.ClassName
			}
			var childPath string
			if tag == "*" {
				childPath = fmt.Sprintf("%s/*[%d]", hierPath, i+1)
			} else {
				classCounters[tag]++
				childPath = fmt.Sprintf("%s/%s[%d]", hierPath, tag, classCounters[tag])
			}
			populateWalk(child, fmt.Sprintf("%s.%d", id, i), childPath)
		}
	}

	rootHierPath := "/hierarchy"
	if root.ClassName != "" && root.ClassName != "hierarchy" {
		tag := "*"
		if validXMLTagPattern.MatchString(root.ClassName) {
			tag = root.ClassName
		}
		rootHierPath = "/hierarchy/" + tag + "[1]"
	}
	populateWalk(root, "0", rootHierPath)
}

func resolveHierarchyDimensions(root protocol.UINode, rotation, fallbackWidth, fallbackHeight int) (int, int) {
	maxR, maxB := maxTreeBounds(root)
	w, h := fallbackWidth, fallbackHeight
	if w > 0 && h > 0 {
		isRotated := rotation == 1 || rotation == 3 || (maxR > w && h > w)
		if isRotated {
			w, h = h, w
		}
	}
	if maxR > w {
		w = maxR
	}
	if maxB > h {
		h = maxB
	}
	return w, h
}

func maxTreeBounds(n protocol.UINode) (int, int) {
	maxR := n.Bounds.Right
	maxB := n.Bounds.Bottom
	for _, c := range n.Children {
		cr, cb := maxTreeBounds(c)
		if cr > maxR {
			maxR = cr
		}
		if cb > maxB {
			maxB = cb
		}
	}
	return maxR, maxB
}

func unionBounds(a, b protocol.UIBounds, first bool) protocol.UIBounds {
	if first {
		return b
	}
	if b.Left < a.Left {
		a.Left = b.Left
	}
	if b.Top < a.Top {
		a.Top = b.Top
	}
	if b.Right > a.Right {
		a.Right = b.Right
	}
	if b.Bottom > a.Bottom {
		a.Bottom = b.Bottom
	}
	return a
}

func summarizeSnippet(s string) string {
	trimmed := strings.TrimSpace(s)
	if len(trimmed) > 120 {
		return trimmed[:120] + "..."
	}
	if trimmed == "" {
		return "empty output"
	}
	return trimmed
}
