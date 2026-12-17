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

func parseASCIIInt(s string, i int) (int, int, bool) {
	n := len(s)
	if i >= n {
		return 0, i, false
	}
	neg := false
	if s[i] == '-' {
		neg = true
		i++
		if i >= n {
			return 0, i, false
		}
	}
	start := i
	var val int
	for i < n {
		c := s[i]
		if c < '0' || c > '9' {
			break
		}
		val = val*10 + int(c-'0')
		i++
	}
	if i == start {
		return 0, i, false
	}
	if neg {
		val = -val
	}
	return val, i, true
}

// ParseBounds parses an Android uiautomator bounds string like "[0,120][1080,240]".
func ParseBounds(raw string) (Rect, bool) {
	s := strings.TrimSpace(raw)
	if len(s) < 10 || s[0] != '[' {
		return Rect{}, false
	}
	x1, i, ok := parseASCIIInt(s, 1)
	if !ok || i >= len(s) || s[i] != ',' {
		return Rect{}, false
	}
	y1, i, ok := parseASCIIInt(s, i+1)
	if !ok || i+1 >= len(s) || s[i] != ']' || s[i+1] != '[' {
		return Rect{}, false
	}
	x2, i, ok := parseASCIIInt(s, i+2)
	if !ok || i >= len(s) || s[i] != ',' {
		return Rect{}, false
	}
	y2, i, ok := parseASCIIInt(s, i+1)
	if !ok || i != len(s)-1 || s[i] != ']' {
		return Rect{}, false
	}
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

type hierarchyFrame struct {
	hasCollector  bool
	collectorDone bool
	elemIdx       int
	pendingIdx    int
	parts         [3]string
	nParts        int
}

type pendingState uint8

const (
	pendingUndecided pendingState = iota
	pendingAccepted
	pendingRejected
)

type pendingElement struct {
	el    Element
	state pendingState
}

func formatCollectedParts(parts [3]string, n int) string {
	switch n {
	case 0:
		return ""
	case 1:
		return truncateStr(parts[0], 140)
	case 2:
		return truncateStr(parts[0]+" · "+parts[1], 140)
	default:
		return truncateStr(parts[0]+" · "+parts[1]+" · "+parts[2], 140)
	}
}

// ParseHierarchy extracts elements, root package, and rotation from uiautomator XML output.
//
// Decoding streams XML tokens in a single pass and stops early once the element cap is exceeded
// (truncated == true), rootPackage has been discovered, and all emitted elements have finished
// descendant label collection. Because decoding stops after the truncation point, malformed XML
// beyond the truncated tail is not decoded.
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

	maxEl := opts.MaxElements
	if maxEl <= 0 {
		maxEl = 150
	}
	if maxEl > 400 {
		maxEl = 400
	}
	filterLower := strings.ToLower(strings.TrimSpace(opts.Filter))

	dec := xml.NewDecoder(strings.NewReader(xmlSlice))
	dec.Strict = false
	dec.AutoClose = xml.HTMLAutoClose

	stack := make([]hierarchyFrame, 0, 16)
	activeCollectors := make([]int, 0, 8)
	pendingEmittedCollectors := 0
	var pendingQueue []pendingElement
	pendingHead := 0
	inHierarchy := false
	ignoreDepth := 0

	appendElement := func(el Element) {
		if elements == nil {
			capHint := maxEl
			if capHint > 64 {
				capHint = 64
			}
			elements = make([]Element, 0, capHint)
		}
		el.Ref = "a" + strconv.Itoa(len(elements)+1)
		elements = append(elements, el)
	}

	flushPending := func() {
		for pendingHead < len(pendingQueue) {
			item := &pendingQueue[pendingHead]
			if item.state == pendingUndecided {
				return
			}
			pendingHead++
			if item.state == pendingAccepted {
				if len(elements) >= maxEl {
					truncated = true
					pendingQueue = pendingQueue[:0]
					pendingHead = 0
					for _, fi := range activeCollectors {
						stack[fi].collectorDone = true
					}
					activeCollectors = activeCollectors[:0]
					return
				}
				appendElement(item.el)
			}
		}
		if pendingHead == len(pendingQueue) && len(pendingQueue) > 0 {
			pendingQueue = pendingQueue[:0]
			pendingHead = 0
		}
	}

	finalizeCollector := func(fi int) {
		f := &stack[fi]
		if !f.hasCollector || f.collectorDone {
			return
		}
		f.collectorDone = true
		inferred := formatCollectedParts(f.parts, f.nParts)
		if f.elemIdx >= 0 {
			pendingEmittedCollectors--
			if inferred != "" {
				elements[f.elemIdx].ContentDesc = inferred
			}
			return
		}
		if f.pendingIdx >= pendingHead && f.pendingIdx < len(pendingQueue) {
			item := &pendingQueue[f.pendingIdx]
			if inferred != "" {
				item.el.ContentDesc = inferred
			}
			hay := strings.ToLower(" " + inferred + "  " + item.el.ResourceID + " " + item.el.Class)
			if strings.Contains(hay, filterLower) {
				item.state = pendingAccepted
			} else {
				item.state = pendingRejected
			}
			flushPending()
		}
	}

	canEarlyExit := func() bool {
		return truncated && rootPackage != "" && pendingEmittedCollectors == 0
	}

	for {
		tok, tokErr := dec.Token()
		if tokErr != nil {
			if tokErr == io.EOF {
				break
			}
			return nil, "", 0, false, fmt.Errorf("parse uiautomator xml: %w", tokErr)
		}

		switch t := tok.(type) {
		case xml.StartElement:
			if !inHierarchy {
				if t.Name.Local == "hierarchy" {
					inHierarchy = true
					for _, a := range t.Attr {
						if a.Name.Local == "rotation" {
							rotation, _ = strconv.Atoi(strings.TrimSpace(a.Value))
							break
						}
					}
					stack = append(stack, hierarchyFrame{})
				} else {
					ignoreDepth++
				}
				continue
			}

			if ignoreDepth > 0 || t.Name.Local != "node" {
				ignoreDepth++
				continue
			}

			var (
				textRaw       string
				resIDRaw      string
				cls           string
				pkg           string
				descRaw       string
				boundsRaw     string
				hintRaw       string
				checkable     bool
				checked       bool
				clickable     bool
				enabled       = true
				focusable     bool
				focused       bool
				scrollable    bool
				longClickable bool
				password      bool
				selected      bool
			)
			for _, a := range t.Attr {
				switch a.Name.Local {
				case "text":
					textRaw = a.Value
				case "resource-id":
					resIDRaw = a.Value
				case "class":
					cls = a.Value
				case "package":
					pkg = a.Value
				case "content-desc":
					descRaw = a.Value
				case "checkable":
					checkable = a.Value == "true"
				case "checked":
					checked = a.Value == "true"
				case "clickable":
					clickable = a.Value == "true"
				case "enabled":
					enabled = a.Value != "false"
				case "focusable":
					focusable = a.Value == "true"
				case "focused":
					focused = a.Value == "true"
				case "scrollable":
					scrollable = a.Value == "true"
				case "long-clickable":
					longClickable = a.Value == "true"
				case "password":
					password = a.Value == "true"
				case "selected":
					selected = a.Value == "true"
				case "bounds":
					boundsRaw = a.Value
				case "hint":
					hintRaw = a.Value
				}
			}

			if rootPackage == "" && pkg != "" {
				rootPackage = pkg
			}

			text := strings.TrimSpace(textRaw)
			desc := strings.TrimSpace(descRaw)

			// Feed descendant text/content-desc into any open ancestor label collectors.
			descLabel := text
			if descLabel == "" {
				descLabel = desc
			}
			if descLabel != "" && len(activeCollectors) > 0 {
				w := 0
				for i := 0; i < len(activeCollectors); i++ {
					fi := activeCollectors[i]
					f := &stack[fi]
					if f.collectorDone {
						continue
					}
					f.parts[f.nParts] = descLabel
					f.nParts++
					if f.nParts >= 3 {
						finalizeCollector(fi)
						if len(activeCollectors) == 0 {
							w = 0
							break
						}
						continue
					}
					activeCollectors[w] = fi
					w++
				}
				if len(activeCollectors) > 0 {
					activeCollectors = activeCollectors[:w]
				}
			}

			if canEarlyExit() {
				return elements, rootPackage, rotation, truncated, nil
			}

			frame := hierarchyFrame{
				elemIdx:    -1,
				pendingIdx: -1,
			}

			if !truncated {
				rect, hasBounds := ParseBounds(boundsRaw)
				if hasBounds {
					editable := isEditableClass(cls)
					hint := strings.TrimSpace(hintRaw)
					resID := strings.TrimSpace(resIDRaw)
					interactive := clickable || longClickable || checkable || editable || scrollable
					hasLabel := text != "" || desc != "" || hint != ""
					needsSynthesis := interactive && !hasLabel

					include := false
					if opts.InteractiveOnly {
						include = interactive
					} else {
						include = interactive || hasLabel || focused
					}

					if include {
						buildElement := func() Element {
							return Element{
								Role:          inferRole(cls, clickable, checkable, editable, scrollable),
								Class:         cls,
								Package:       pkg,
								Text:          truncateStr(text, 200),
								ContentDesc:   truncateStr(desc, 200),
								ResourceID:    resID,
								ShortID:       stripPackageID(resID),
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
						}

						if filterLower == "" {
							if len(elements) >= maxEl {
								truncated = true
							} else {
								idx := len(elements)
								appendElement(buildElement())
								if needsSynthesis {
									frame.hasCollector = true
									frame.elemIdx = idx
									pendingEmittedCollectors++
								}
							}
						} else if needsSynthesis {
							frame.hasCollector = true
							frame.pendingIdx = len(pendingQueue)
							pendingQueue = append(pendingQueue, pendingElement{
								el:    buildElement(),
								state: pendingUndecided,
							})
						} else {
							hay := strings.ToLower(text + " " + desc + " " + hint + " " + resID + " " + cls)
							if strings.Contains(hay, filterLower) {
								if pendingHead == len(pendingQueue) {
									if len(elements) >= maxEl {
										truncated = true
									} else {
										appendElement(buildElement())
									}
								} else {
									pendingQueue = append(pendingQueue, pendingElement{
										el:    buildElement(),
										state: pendingAccepted,
									})
								}
							}
						}
					}
				}
			}

			fi := len(stack)
			stack = append(stack, frame)
			if frame.hasCollector {
				activeCollectors = append(activeCollectors, fi)
			}

			if canEarlyExit() {
				return elements, rootPackage, rotation, truncated, nil
			}

		case xml.EndElement:
			if ignoreDepth > 0 {
				ignoreDepth--
				continue
			}
			if len(stack) == 0 {
				continue
			}
			top := len(stack) - 1
			if stack[top].hasCollector && !stack[top].collectorDone {
				finalizeCollector(top)
				if n := len(activeCollectors); n > 0 && activeCollectors[n-1] == top {
					activeCollectors = activeCollectors[:n-1]
				}
			}
			stack = stack[:top]
			if len(stack) == 0 {
				inHierarchy = false
				break
			}
			if canEarlyExit() {
				return elements, rootPackage, rotation, truncated, nil
			}
		}
	}

	// Finalize any unclosed collectors (e.g. if Strict=false reached EOF with open tags).
	for i := len(activeCollectors) - 1; i >= 0; i-- {
		if i < len(activeCollectors) {
			finalizeCollector(activeCollectors[i])
		}
	}

	return elements, rootPackage, rotation, truncated, nil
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
