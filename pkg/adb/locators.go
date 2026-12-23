package adb

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"

	"github.com/yingshuaichen/aero-android/pkg/protocol"
)

// EnrichCompactSnapshot populates stable compact `#E1..#En` interactive element handles
// and computes a deterministic `SnapshotID` for stale-page popup protection.
func EnrichCompactSnapshot(res *protocol.UIHierarchyResult) {
	if res == nil {
		return
	}
	if res.Root.ID == "" {
		PopulateNodeLocators(&res.Root)
	}

	resCounts := make(map[string]int)
	descCounts := make(map[string]int)
	textCounts := make(map[string]int)
	var countWalk func(n *protocol.UINode)
	countWalk = func(n *protocol.UINode) {
		if n == nil {
			return
		}
		if s := strings.TrimSpace(n.ResourceID); s != "" {
			resCounts[s]++
		}
		if s := strings.TrimSpace(n.ContentDesc); s != "" {
			descCounts[s]++
		}
		if s := strings.TrimSpace(n.Text); s != "" {
			textCounts[s]++
		}
		for i := range n.Children {
			countWalk(&n.Children[i])
		}
	}
	countWalk(&res.Root)

	elements := make([]protocol.CompactUIElement, 0, 64)
	hasher := sha256.New()
	_, _ = fmt.Fprintf(hasher, "%s|%dx%d|%s\n", res.Serial, res.Width, res.Height, res.DumpSource)

	var walk func(n *protocol.UINode)
	walk = func(n *protocol.UINode) {
		if n == nil {
			return
		}
		w := n.Bounds.Right - n.Bounds.Left
		h := n.Bounds.Bottom - n.Bounds.Top
		hasLabel := strings.TrimSpace(n.Text) != "" || strings.TrimSpace(n.ContentDesc) != "" || strings.TrimSpace(n.ResourceID) != ""
		editable := isEditableAndroidClass(n.ClassName)
		interactive := n.Clickable || n.Scrollable || editable || (n.Enabled && hasLabel && len(n.Children) == 0)

		if interactive && w > 0 && h > 0 {
			idx := len(elements) + 1
			ref := fmt.Sprintf("#E%d", idx)
			cx := n.Bounds.Left + w/2
			cy := n.Bounds.Top + h/2

			resID := strings.TrimSpace(n.ResourceID)
			desc := strings.TrimSpace(n.ContentDesc)
			txt := strings.TrimSpace(n.Text)

			strategy := protocol.LocatorXPath
			selector := n.Locators.XPath
			unique := selector != ""
			switch {
			case resID != "" && resCounts[resID] == 1:
				strategy = protocol.LocatorID
				selector = resID
				unique = true
			case desc != "" && descCounts[desc] == 1:
				strategy = protocol.LocatorAccessibilityID
				selector = desc
				unique = true
			case txt != "" && textCounts[txt] == 1:
				strategy = protocol.LocatorText
				selector = txt
				unique = true
			case resID != "":
				strategy = protocol.LocatorID
				selector = resID
				unique = false
			case desc != "":
				strategy = protocol.LocatorAccessibilityID
				selector = desc
				unique = false
			case txt != "":
				strategy = protocol.LocatorText
				selector = txt
				unique = false
			}

			elements = append(elements, protocol.CompactUIElement{
				Ref:                 ref,
				NodeID:              n.ID,
				Text:                txt,
				ContentDesc:         desc,
				ResourceID:          resID,
				ClassName:           n.ClassName,
				Clickable:           n.Clickable || editable,
				Editable:            editable,
				Scrollable:          n.Scrollable,
				Bounds:              n.Bounds,
				CenterX:             cx,
				CenterY:             cy,
				RecommendedStrategy: strategy,
				RecommendedSelector: selector,
				RecommendedUnique:   unique,
			})
			_, _ = fmt.Fprintf(hasher, "%s|%s|%s|%s|%d,%d,%d,%d\n",
				ref, n.ClassName, strings.TrimSpace(n.ResourceID), strings.TrimSpace(n.Text)+"/"+strings.TrimSpace(n.ContentDesc),
				n.Bounds.Left, n.Bounds.Top, n.Bounds.Right, n.Bounds.Bottom)
		}
		for i := range n.Children {
			walk(&n.Children[i])
		}
	}
	walk(&res.Root)

	res.CompactElements = elements
	sum := hasher.Sum(nil)
	res.SnapshotID = "snap_" + hex.EncodeToString(sum[:8])
}

func isEditableAndroidClass(className string) bool {
	lower := strings.ToLower(className)
	return strings.Contains(lower, "edittext") ||
		strings.Contains(lower, "autocompletetextview") ||
		strings.Contains(lower, "searchview")
}
