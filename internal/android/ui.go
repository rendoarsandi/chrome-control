package android

import (
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
)

// Rect represents pixel bounds on the Android screen.
type Rect struct {
	X      int `json:"x"`
	Y      int `json:"y"`
	Width  int `json:"width"`
	Height int `json:"height"`
	CX     int `json:"cx"`
	CY     int `json:"cy"`
}

// Element represents a parsed node from Android's uiautomator XML hierarchy.
type Element struct {
	Ref           string `json:"ref"`
	Role          string `json:"role"`
	Class         string `json:"class"`
	Package       string `json:"package,omitempty"`
	Text          string `json:"text,omitempty"`
	ContentDesc   string `json:"content_desc,omitempty"`
	ResourceID    string `json:"resource_id,omitempty"`
	ShortID       string `json:"short_id,omitempty"`
	Hint          string `json:"hint,omitempty"`
	Clickable     bool   `json:"clickable,omitempty"`
	LongClickable bool   `json:"long_clickable,omitempty"`
	Checkable     bool   `json:"checkable,omitempty"`
	Checked       bool   `json:"checked,omitempty"`
	Scrollable    bool   `json:"scrollable,omitempty"`
	Focusable     bool   `json:"focusable,omitempty"`
	Focused       bool   `json:"focused,omitempty"`
	Selected      bool   `json:"selected,omitempty"`
	Enabled       bool   `json:"enabled"`
	Password      bool   `json:"password,omitempty"`
	Editable      bool   `json:"editable,omitempty"`
	Bounds        Rect   `json:"bounds"`
}

// Interactive reports whether the element accepts direct user input.
func (e Element) Interactive() bool {
	return e.Clickable || e.LongClickable || e.Checkable || e.Editable || e.Scrollable
}

// DisplayLabel returns the best human-readable label for the element.
func (e Element) DisplayLabel() string {
	if e.Text != "" {
		return e.Text
	}
	if e.ContentDesc != "" {
		return e.ContentDesc
	}
	if e.Hint != "" {
		return e.Hint
	}
	return ""
}

type xmlNode struct {
	Index         string    `xml:"index,attr"`
	Text          string    `xml:"text,attr"`
	ResourceID    string    `xml:"resource-id,attr"`
	Class         string    `xml:"class,attr"`
	Package       string    `xml:"package,attr"`
	ContentDesc   string    `xml:"content-desc,attr"`
	Checkable     string    `xml:"checkable,attr"`
	Checked       string    `xml:"checked,attr"`
	Clickable     string    `xml:"clickable,attr"`
	Enabled       string    `xml:"enabled,attr"`
	Focusable     string    `xml:"focusable,attr"`
	Focused       string    `xml:"focused,attr"`
	Scrollable    string    `xml:"scrollable,attr"`
	LongClickable string    `xml:"long-clickable,attr"`
	Password      string    `xml:"password,attr"`
	Selected      string    `xml:"selected,attr"`
	Bounds        string    `xml:"bounds,attr"`
	Hint          string    `xml:"hint,attr"`
	Nodes         []xmlNode `xml:"node"`
}

type xmlHierarchy struct {
	Rotation string    `xml:"rotation,attr"`
	Nodes    []xmlNode `xml:"node"`
}

var boundsPattern = regexp.MustCompile(`^\[(-?\d+),(-?\d+)\]\[(-?\d+),(-?\d+)\]$`)

// ParseBounds parses an Android uiautomator bounds string like "[0,120][1080,240]".
func ParseBounds(raw string) (Rect, bool) {
	m := boundsPattern.FindStringSubmatch(strings.TrimSpace(raw))
	if len(m) != 5 {
		return Rect{}, false
	}
	x1, _ := strconv.Atoi(m[1])
	y1, _ := strconv.Atoi(m[2])
	x2, _ := strconv.Atoi(m[3])
	y2, _ := strconv.Atoi(m[4])
	w := x2 - x1
	h := y2 - y1
	if w <= 0 || h <= 0 {
		return Rect{}, false
	}
	return Rect{
		X:      x1,
		Y:      y1,
		Width:  w,
		Height: h,
		CX:     x1 + w/2,
		CY:     y1 + h/2,
	}, true
}

// ParseOptions controls how uiautomator XML is filtered into snapshot elements.
type ParseOptions struct {
	Filter          string
	InteractiveOnly bool
	MaxElements     int
}

// ParseHierarchy extracts elements, root package, and rotation from uiautomator XML output.
func ParseHierarchy(rawXML string, opts ParseOptions) (elements []Element, rootPackage string, rotation int, truncated bool, err error) {
	start := strings.Index(rawXML, "<hierarchy")
	if start < 0 {
		return nil, "", 0, false, fmt.Errorf("uiautomator output does not contain <hierarchy>")
	}
	end := strings.LastIndex(rawXML, "</hierarchy>")
	if end < start {
		return nil, "", 0, false, fmt.Errorf("uiautomator output is incomplete (missing </hierarchy>)")
	}
	xmlSlice := rawXML[start : end+len("</hierarchy>")]

	dec := xml.NewDecoder(strings.NewReader(xmlSlice))
	dec.Strict = false
	dec.AutoClose = xml.HTMLAutoClose
	var h xmlHierarchy
	if err := dec.Decode(&h); err != nil && err != io.EOF {
		return nil, "", 0, false, fmt.Errorf("parse uiautomator xml: %w", err)
	}
	rotation, _ = strconv.Atoi(strings.TrimSpace(h.Rotation))

	maxEl := opts.MaxElements
	if maxEl <= 0 {
		maxEl = 150
	}
	if maxEl > 400 {
		maxEl = 400
	}
	filterLower := strings.ToLower(strings.TrimSpace(opts.Filter))

	// First pass: collect all meaningful nodes, keeping track of child text for clickable containers
	// that don't carry their own text/content-desc (very common on Android list items & buttons).
	var walk func(n xmlNode)
	walk = func(n xmlNode) {
		if rootPackage == "" && n.Package != "" {
			rootPackage = n.Package
		}
		rect, hasBounds := ParseBounds(n.Bounds)
		if hasBounds {
			clickable := n.Clickable == "true"
			longClickable := n.LongClickable == "true"
			checkable := n.Checkable == "true"
			checked := n.Checked == "true"
			scrollable := n.Scrollable == "true"
			focusable := n.Focusable == "true"
			focused := n.Focused == "true"
			selected := n.Selected == "true"
			enabled := n.Enabled != "false"
			password := n.Password == "true"
			editable := isEditableClass(n.Class)
			text := strings.TrimSpace(n.Text)
			desc := strings.TrimSpace(n.ContentDesc)
			hint := strings.TrimSpace(n.Hint)
			resID := strings.TrimSpace(n.ResourceID)
			shortID := stripPackageID(resID)

			interactive := clickable || longClickable || checkable || editable || scrollable
			hasLabel := text != "" || desc != "" || hint != ""

			// Synthesize label from descendant text for clickable containers with no direct label.
			if interactive && !hasLabel && len(n.Nodes) > 0 {
				if inferred := collectChildText(n.Nodes, 3); inferred != "" {
					desc = inferred
					hasLabel = true
				}
			}

			include := false
			if opts.InteractiveOnly {
				include = interactive
			} else {
				include = interactive || hasLabel || focused
			}

			if include && filterLower != "" {
				hay := strings.ToLower(text + " " + desc + " " + hint + " " + resID + " " + n.Class)
				if !strings.Contains(hay, filterLower) {
					include = false
				}
			}

			if include {
				if len(elements) >= maxEl {
					truncated = true
				} else {
					el := Element{
						Ref:           fmt.Sprintf("a%d", len(elements)+1),
						Role:          inferRole(n.Class, clickable, checkable, editable, scrollable),
						Class:         n.Class,
						Package:       n.Package,
						Text:          truncateStr(text, 200),
						ContentDesc:   truncateStr(desc, 200),
						ResourceID:    resID,
						ShortID:       shortID,
						Hint:          truncateStr(hint, 120),
						Clickable:     clickable,
						LongClickable: longClickable,
						Checkable:     checkable,
						Checked:       checked,
						Scrollable:    scrollable,
						Focusable:     focusable,
						Focused:       focused,
						Selected:      selected,
						Enabled:       enabled,
						Password:      password,
						Editable:      editable,
						Bounds:        rect,
					}
					elements = append(elements, el)
				}
			}
		}
		for _, child := range n.Nodes {
			walk(child)
		}
	}
	for _, root := range h.Nodes {
		walk(root)
	}

	return elements, rootPackage, rotation, truncated, nil
}

func collectChildText(nodes []xmlNode, limit int) string {
	var parts []string
	var collect func([]xmlNode)
	collect = func(list []xmlNode) {
		for _, c := range list {
			if len(parts) >= limit {
				return
			}
			if t := strings.TrimSpace(c.Text); t != "" {
				parts = append(parts, t)
			} else if d := strings.TrimSpace(c.ContentDesc); d != "" {
				parts = append(parts, d)
			}
			if len(c.Nodes) > 0 && len(parts) < limit {
				collect(c.Nodes)
			}
		}
	}
	collect(nodes)
	return truncateStr(strings.Join(parts, " · "), 140)
}

func isEditableClass(cls string) bool {
	lower := strings.ToLower(cls)
	return strings.Contains(lower, "edittext") || strings.Contains(lower, "autocompletetextview") || strings.Contains(lower, "searchautocomplete")
}

func inferRole(cls string, clickable, checkable, editable, scrollable bool) string {
	if editable {
		return "textbox"
	}
	short := cls
	if idx := strings.LastIndex(cls, "."); idx >= 0 {
		short = cls[idx+1:]
	}
	lower := strings.ToLower(short)
	switch {
	case strings.Contains(lower, "switch"):
		return "switch"
	case strings.Contains(lower, "checkbox"):
		return "checkbox"
	case strings.Contains(lower, "radiobutton"):
		return "radio"
	case strings.Contains(lower, "togglebutton"):
		return "toggle"
	case strings.Contains(lower, "imagebutton"):
		return "button"
	case strings.Contains(lower, "button"):
		return "button"
	case strings.Contains(lower, "seekbar") || strings.Contains(lower, "slider"):
		return "slider"
	case strings.Contains(lower, "spinner"):
		return "combobox"
	case strings.Contains(lower, "webview"):
		return "webview"
	case strings.Contains(lower, "recyclerview") || strings.Contains(lower, "listview") || strings.Contains(lower, "scrollview"):
		return "scroll"
	case strings.Contains(lower, "imageview"):
		if clickable {
			return "button"
		}
		return "image"
	case strings.Contains(lower, "textview"):
		if clickable {
			return "button"
		}
		return "text"
	}
	if checkable {
		return "checkbox"
	}
	if scrollable {
		return "scroll"
	}
	if clickable {
		return "button"
	}
	if short != "" {
		return strings.ToLower(short)
	}
	return "node"
}

func stripPackageID(resID string) string {
	if idx := strings.Index(resID, ":id/"); idx >= 0 {
		return resID[idx+4:]
	}
	return resID
}

// FormatCompactElements renders Android UI elements in a compact, token-efficient outline.
func FormatCompactElements(elements []Element, includeBounds bool) string {
	lines := make([]string, 0, len(elements))
	for _, el := range elements {
		var parts []string
		parts = append(parts, "["+el.Ref+"]", el.Role)

		if el.Text != "" {
			parts = append(parts, quoteJSON(truncateStr(el.Text, 120)))
		}
		if el.ContentDesc != "" && el.ContentDesc != el.Text {
			parts = append(parts, "desc="+quoteJSON(truncateStr(el.ContentDesc, 120)))
		}
		if el.Hint != "" && el.Hint != el.Text && el.Hint != el.ContentDesc {
			parts = append(parts, "hint="+quoteJSON(truncateStr(el.Hint, 80)))
		}
		if el.ShortID != "" {
			parts = append(parts, "id="+el.ShortID)
		}

		var flags []string
		if el.Clickable {
			flags = append(flags, "click")
		}
		if el.LongClickable {
			flags = append(flags, "long_click")
		}
		if el.Editable {
			flags = append(flags, "edit")
		}
		if el.Scrollable {
			flags = append(flags, "scroll")
		}
		if el.Checkable {
			if el.Checked {
				flags = append(flags, "checked")
			} else {
				flags = append(flags, "unchecked")
			}
		}
		if el.Selected {
			flags = append(flags, "selected")
		}
		if el.Focused {
			flags = append(flags, "focused")
		}
		if !el.Enabled {
			flags = append(flags, "disabled")
		}
		if el.Password {
			flags = append(flags, "password")
		}
		if len(flags) > 0 {
			parts = append(parts, "("+strings.Join(flags, ",")+")")
		}
		if includeBounds {
			parts = append(parts, fmt.Sprintf("@[%d,%d,%dx%d]", el.Bounds.X, el.Bounds.Y, el.Bounds.Width, el.Bounds.Height))
		}
		lines = append(lines, strings.Join(parts, " "))
	}
	return strings.Join(lines, "\n")
}

// DiffSnapshots returns a concise summary of what changed between two Android UI snapshots.
func DiffSnapshots(prev, curr map[string]any) map[string]any {
	if prev == nil || curr == nil {
		return nil
	}
	diff := map[string]any{}
	prevPkg, _ := prev["package"].(string)
	currPkg, _ := curr["package"].(string)
	if prevPkg != currPkg && currPkg != "" {
		diff["package_changed"] = map[string]any{"from": prevPkg, "to": currPkg}
	}
	prevAct, _ := prev["activity"].(string)
	currAct, _ := curr["activity"].(string)
	if prevAct != currAct && currAct != "" {
		diff["activity_changed"] = map[string]any{"from": prevAct, "to": currAct}
	}

	prevSet := elementKeySet(prev)
	currSet := elementKeySet(curr)
	var added, removed []string
	for k := range currSet {
		if !prevSet[k] && len(added) < 12 {
			added = append(added, k)
		}
	}
	for k := range prevSet {
		if !currSet[k] && len(removed) < 12 {
			removed = append(removed, k)
		}
	}
	if len(added) > 0 {
		diff["added"] = added
	}
	if len(removed) > 0 {
		diff["removed"] = removed
	}
	if len(diff) == 0 {
		return nil
	}
	return diff
}

func elementKeySet(snap map[string]any) map[string]bool {
	out := map[string]bool{}
	raw, _ := snap["_elements"].([]Element)
	for _, el := range raw {
		label := el.DisplayLabel()
		if label == "" {
			label = el.ShortID
		}
		if label == "" {
			continue
		}
		out[el.Role+":"+label] = true
	}
	return out
}

var (
	focusComponentPattern = regexp.MustCompile(`([a-zA-Z0-9._]+)/([a-zA-Z0-9._$]+)`)
	wmSizeOverridePattern = regexp.MustCompile(`Override size:\s*(\d+)x(\d+)`)
	wmSizePhysicalPattern = regexp.MustCompile(`Physical size:\s*(\d+)x(\d+)`)
	wakefulnessPattern    = regexp.MustCompile(`mWakefulness=([A-Za-z]+)`)
	displayStatePattern   = regexp.MustCompile(`Display Power:\s*state=([A-Za-z]+)`)
	keyguardPattern       = regexp.MustCompile(`(?:mDreamingLockscreen|isStatusBarKeyguard|mShowingLockscreen)=(true|false)`)
)

// ParseForeground extracts the current foreground package and activity from dumpsys window / activity output.
func ParseForeground(dumpsysOutput string) (pkg, activity string) {
	// Prefer lines with mCurrentFocus, topResumedActivity, mResumedActivity, mFocusedApp.
	priorityKeys := []string{"mCurrentFocus", "topResumedActivity", "mResumedActivity", "mFocusedApp"}
	lines := strings.Split(dumpsysOutput, "\n")
	for _, key := range priorityKeys {
		for _, line := range lines {
			if !strings.Contains(line, key) {
				continue
			}
			if m := focusComponentPattern.FindStringSubmatch(line); len(m) == 3 {
				p := m[1]
				a := m[2]
				if strings.HasPrefix(a, ".") {
					a = p + a
				}
				return p, a
			}
		}
	}
	return "", ""
}

// ParseScreenSize extracts width and height from `wm size` output (preferring Override size over Physical size).
func ParseScreenSize(wmOut string) (width, height int) {
	if m := wmSizeOverridePattern.FindStringSubmatch(wmOut); len(m) == 3 {
		w, _ := strconv.Atoi(m[1])
		h, _ := strconv.Atoi(m[2])
		if w > 0 && h > 0 {
			return w, h
		}
	}
	if m := wmSizePhysicalPattern.FindStringSubmatch(wmOut); len(m) == 3 {
		w, _ := strconv.Atoi(m[1])
		h, _ := strconv.Atoi(m[2])
		if w > 0 && h > 0 {
			return w, h
		}
	}
	return 0, 0
}

// ParsePowerState extracts screen awake and lockscreen hints from `dumpsys power` / `dumpsys window`.
func ParsePowerState(dumpsysOut string) (awakeKnown, awake, lockedKnown, locked bool) {
	if m := wakefulnessPattern.FindStringSubmatch(dumpsysOut); len(m) == 2 {
		awakeKnown = true
		awake = strings.EqualFold(m[1], "Awake")
	} else if m := displayStatePattern.FindStringSubmatch(dumpsysOut); len(m) == 2 {
		awakeKnown = true
		awake = strings.EqualFold(m[1], "ON")
	}
	if m := keyguardPattern.FindStringSubmatch(dumpsysOut); len(m) == 2 {
		lockedKnown = true
		locked = m[1] == "true"
	}
	return
}

// ParsePackages parses `pm list packages` output into sorted package names.
func ParsePackages(pmOut, filter string) []string {
	filterLower := strings.ToLower(strings.TrimSpace(filter))
	var pkgs []string
	for _, line := range strings.Split(pmOut, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "package:") {
			continue
		}
		p := strings.TrimSpace(strings.TrimPrefix(line, "package:"))
		if p == "" {
			continue
		}
		if filterLower != "" && !strings.Contains(strings.ToLower(p), filterLower) {
			continue
		}
		pkgs = append(pkgs, p)
	}
	return pkgs
}

func quoteJSON(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func truncateStr(s string, max int) string {
	if len(s) <= max {
		return s
	}
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max-1]) + "…"
}
