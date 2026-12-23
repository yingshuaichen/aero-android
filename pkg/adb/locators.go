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

			strategy := protocol.LocatorXPath
			selector := n.Locators.XPath
			switch {
			case strings.TrimSpace(n.ResourceID) != "":
				strategy = protocol.LocatorID
				selector = n.ResourceID
			case strings.TrimSpace(n.ContentDesc) != "":
				strategy = protocol.LocatorAccessibilityID
				selector = n.ContentDesc
			case strings.TrimSpace(n.Text) != "":
				strategy = protocol.LocatorText
				selector = n.Text
			}

			elements = append(elements, protocol.CompactUIElement{
				Ref:                 ref,
				NodeID:              n.ID,
				Text:                strings.TrimSpace(n.Text),
				ContentDesc:         strings.TrimSpace(n.ContentDesc),
				ResourceID:          strings.TrimSpace(n.ResourceID),
				ClassName:           n.ClassName,
				Clickable:           n.Clickable || editable || interactive,
				Editable:            editable,
				Scrollable:          n.Scrollable,
				Bounds:              n.Bounds,
				CenterX:             cx,
				CenterY:             cy,
				RecommendedStrategy: strategy,
				RecommendedSelector: selector,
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
