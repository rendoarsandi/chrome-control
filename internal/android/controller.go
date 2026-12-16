package android

import (
	"context"
	"fmt"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rendoarsandi/chrome-control/internal/adb"
	"github.com/rendoarsandi/chrome-control/internal/config"
	"github.com/rendoarsandi/chrome-control/internal/errs"
)

var (
	packagePattern  = regexp.MustCompile(`^[a-zA-Z0-9._]{2,200}$`)
	activityPattern = regexp.MustCompile(`^[a-zA-Z0-9._/$]{1,250}$`)
	keycodePattern  = regexp.MustCompile(`^(?:KEYCODE_[A-Z0-9_]+|\d{1,4})$`)
	dumpTmpPath     = "/data/local/tmp/chrome_control_ui.xml"
)

// Options configures Controller (primarily for testing).
type Options struct {
	ADBRunner      adb.Runner
	ADBBytesRunner adb.BytesRunner
}

// Controller manages native Android app automation over ADB without requiring Chrome CDP.
type Controller struct {
	mu             sync.Mutex
	cfg            config.Config
	operatorSerial string
	run            adb.Runner
	runBytes       adb.BytesRunner
	serial         string
	screenW        int
	screenH        int
	snapSeq        int
	lastSnapID     string
	lastSnapshot   map[string]any
	refs           map[string]Element
	lastElements   []Element
}

// NewController creates a new Android app controller.
func NewController(cfg config.Config, opts Options) *Controller {
	run := opts.ADBRunner
	runBytes := opts.ADBBytesRunner
	if run == nil {
		run = adb.DefaultRunner
	}
	if runBytes == nil {
		if opts.ADBRunner != nil {
			r := opts.ADBRunner
			runBytes = func(ctx context.Context, name string, args []string) ([]byte, string, error) {
				out, stderr, err := r(ctx, name, args)
				return []byte(out), stderr, err
			}
		} else {
			runBytes = adb.DefaultBytesRunner
		}
	}
	return &Controller{
		cfg:            cfg,
		operatorSerial: strings.TrimSpace(cfg.Serial),
		run:            run,
		runBytes:       runBytes,
		refs:           make(map[string]Element),
	}
}

// SetSerial updates the configured device serial (e.g. from browser_status or app_status).
func (c *Controller) SetSerial(serial string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.cfg.Serial = strings.TrimSpace(serial)
	c.serial = ""
	c.screenW = 0
	c.screenH = 0
	c.clearRefsLocked()
}

// ResolvedSerial returns the active ADB serial if resolved.
func (c *Controller) ResolvedSerial() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.serial
}

func (c *Controller) clearRefsLocked() {
	c.refs = make(map[string]Element)
	c.lastElements = nil
}

// ClearRefs invalidates previously issued UI element refs after an input action.
func (c *Controller) ClearRefs() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.clearRefsLocked()
}

func (c *Controller) ensureSerial(ctx context.Context, reconnect bool) (string, error) {
	return c.resolveSerial(ctx, "", reconnect)
}

func (c *Controller) resolveSerial(ctx context.Context, requestedSerial string, reconnect bool) (string, error) {
	req := strings.TrimSpace(requestedSerial)
	c.mu.Lock()
	cached := c.serial
	configured := c.cfg.Serial
	operatorSerial := c.operatorSerial
	allowedHosts := append([]string(nil), c.cfg.AllowedADBHosts...)
	autoADB := c.cfg.AutoADB
	run := c.run
	c.mu.Unlock()

	if req == "" && cached != "" && !reconnect {
		return cached, nil
	}

	baseline := configured
	if req != "" {
		baseline = operatorSerial
	}
	serial, err := adb.ResolveDeviceWithOptions(ctx, adb.ResolveOptions{
		ConfiguredSerial: baseline,
		RequestedSerial:  req,
		AllowedHosts:     allowedHosts,
		AutoADB:          autoADB,
		Reconnect:        reconnect,
	}, run)
	if err != nil {
		return "", err
	}
	c.mu.Lock()
	changed := c.serial != serial
	c.serial = serial
	if req != "" || (c.cfg.Serial != "" && c.cfg.Serial != serial) {
		c.cfg.Serial = serial
	}
	if changed {
		c.screenW = 0
		c.screenH = 0
		c.clearRefsLocked()
	}
	c.mu.Unlock()
	return serial, nil
}

func (c *Controller) runADB(ctx context.Context, timeout time.Duration, args ...string) (string, string, error) {
	if err := ctx.Err(); err != nil {
		return "", "", err
	}
	tctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return c.run(tctx, "adb", args)
}

func (c *Controller) runADBBytes(ctx context.Context, timeout time.Duration, args ...string) ([]byte, string, error) {
	if err := ctx.Err(); err != nil {
		return nil, "", err
	}
	tctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return c.runBytes(tctx, "adb", args)
}

func (c *Controller) actionTimeout() time.Duration {
	c.mu.Lock()
	ms := c.cfg.ActionTimeout
	c.mu.Unlock()
	if ms < 1000 {
		ms = 8000
	}
	return time.Duration(ms) * time.Millisecond
}

func (c *Controller) ensureScreenSize(ctx context.Context, serial string) (int, int) {
	c.mu.Lock()
	w, h := c.screenW, c.screenH
	c.mu.Unlock()
	if w > 0 && h > 0 {
		return w, h
	}
	out, _, err := c.runADB(ctx, 4*time.Second, "-s", serial, "shell", "wm", "size")
	if err == nil {
		w, h = ParseScreenSize(out)
		if w > 0 && h > 0 {
			c.mu.Lock()
			c.screenW, c.screenH = w, h
			c.mu.Unlock()
			return w, h
		}
	}
	return 1080, 2400
}

func (c *Controller) currentForeground(ctx context.Context, serial string) (pkg, activity string) {
	out, _, err := c.runADB(ctx, 4*time.Second, "-s", serial, "shell", "dumpsys", "window", "displays")
	if err == nil {
		pkg, activity = ParseForeground(out)
	}
	if pkg == "" {
		if out2, _, err2 := c.runADB(ctx, 4*time.Second, "-s", serial, "shell", "dumpsys", "activity", "activities"); err2 == nil {
			pkg, activity = ParseForeground(out2)
		}
	}
	return pkg, activity
}

// StatusOptions configures Controller.Status.
type StatusOptions struct {
	Reconnect     bool
	AndroidSerial string
}

// Status checks ADB connectivity and inspects foreground app, screen size, and power/lock state.
func (c *Controller) Status(ctx context.Context, opts StatusOptions) (map[string]any, error) {
	serial, err := c.resolveSerial(ctx, opts.AndroidSerial, opts.Reconnect)
	if err != nil {
		return nil, err
	}
	var (
		w, h     int
		pkg, act string
		powerOut string
		perr     error
		wg       sync.WaitGroup
	)
	wg.Add(3)
	go func() {
		defer wg.Done()
		w, h = c.ensureScreenSize(ctx, serial)
	}()
	go func() {
		defer wg.Done()
		pkg, act = c.currentForeground(ctx, serial)
	}()
	go func() {
		defer wg.Done()
		powerOut, _, perr = c.runADB(ctx, 4*time.Second, "-s", serial, "shell", "dumpsys", "power")
	}()
	wg.Wait()

	out := map[string]any{
		"connected":      true,
		"android_serial": serial,
		"screen":         map[string]any{"width": w, "height": h},
	}
	if pkg != "" {
		out["package"] = pkg
	}
	if act != "" {
		out["activity"] = act
	}
	if perr == nil {
		awakeKnown, awake, lockedKnown, locked := ParsePowerState(powerOut)
		if awakeKnown {
			out["screen_awake"] = awake
		}
		if lockedKnown {
			out["locked"] = locked
		}
	}
	return out, nil
}

// SnapshotOptions configures Controller.Snapshot.
type SnapshotOptions struct {
	Format          string // "compact" or "json"
	Filter          string
	InteractiveOnly bool
	IncludeBounds   bool
	MaxElements     int
}

func (c *Controller) dumpUIXML(ctx context.Context, serial string) (string, error) {
	timeout := c.actionTimeout()
	if timeout < 8*time.Second {
		timeout = 8 * time.Second
	}
	// Fast path: dump directly to /dev/tty in one ADB round-trip.
	rawBytes, stderr, err := c.runADBBytes(ctx, timeout, "-s", serial, "shell", "uiautomator", "dump", "/dev/tty")
	raw := string(rawBytes)
	if err == nil && strings.Contains(raw, "</hierarchy>") {
		return raw, nil
	}
	// Fallback path: write to /data/local/tmp, stream XML, and remove temp file in one ADB shell call.
	fallbackCmd := fmt.Sprintf(
		"uiautomator dump %s >/dev/null && cat %s; rc=$?; rm -f %s; exit $rc",
		dumpTmpPath, dumpTmpPath, dumpTmpPath,
	)
	fileBytes, fallbackStderr, err2 := c.runADBBytes(ctx, timeout, "-s", serial, "shell", fallbackCmd)
	if err2 != nil {
		detail := strings.TrimSpace(fallbackStderr)
		if detail == "" {
			detail = strings.TrimSpace(stderr)
		}
		if detail == "" {
			detail = err2.Error()
		}
		return "", errs.New(
			"UI_DUMP_FAILED",
			"Failed to dump Android UI hierarchy: "+detail,
			"Ensure the screen is unlocked and not mid-animation. Fall back to app_screenshot and coordinate app_tap on games or FLAG_SECURE screens.",
			nil,
		)
	}
	fileXML := string(fileBytes)
	if !strings.Contains(fileXML, "</hierarchy>") {
		detail := strings.TrimSpace(fallbackStderr)
		if detail == "" {
			detail = "empty uiautomator XML"
		}
		return "", errs.New(
			"UI_DUMP_FAILED",
			"Failed to read Android UI hierarchy: "+detail,
			"Try again after the screen settles, or use app_screenshot and coordinate app_tap.",
			nil,
		)
	}
	return fileXML, nil
}

// Snapshot dumps the current Android UI accessibility hierarchy and caches refs (a1, a2, ...).
func (c *Controller) Snapshot(ctx context.Context, opts SnapshotOptions) (map[string]any, error) {
	snap, _, _, err := c.snapshotDetailed(ctx, opts)
	return snap, err
}

func (c *Controller) snapshotDetailed(ctx context.Context, opts SnapshotOptions) (map[string]any, []Element, string, error) {
	serial, err := c.ensureSerial(ctx, false)
	if err != nil {
		return nil, nil, "", err
	}
	probeCtx, cancelProbes := context.WithCancel(ctx)
	defer cancelProbes()

	var (
		rawXML       string
		dumpErr      error
		fgPkg, fgAct string
		w, h         int
		wg           sync.WaitGroup
	)
	wg.Add(3)
	go func() {
		defer wg.Done()
		rawXML, dumpErr = c.dumpUIXML(probeCtx, serial)
		if dumpErr != nil {
			cancelProbes()
		}
	}()
	go func() {
		defer wg.Done()
		fgPkg, fgAct = c.currentForeground(probeCtx, serial)
	}()
	go func() {
		defer wg.Done()
		w, h = c.ensureScreenSize(probeCtx, serial)
	}()
	wg.Wait()

	if dumpErr != nil {
		return nil, nil, "", dumpErr
	}
	elements, rootPkg, rotation, truncated, err := ParseHierarchy(rawXML, ParseOptions{
		Filter:          opts.Filter,
		InteractiveOnly: opts.InteractiveOnly,
		MaxElements:     opts.MaxElements,
	})
	if err != nil {
		return nil, nil, "", errs.New("UI_PARSE_FAILED", err.Error(), "Retry app_snapshot or use app_screenshot for visual inspection.", nil)
	}

	snap, elems, snapID := c.finalizeSnapshot(serial, opts, elements, fgPkg, fgAct, rootPkg, rotation, truncated, w, h)
	return snap, elems, snapID, nil
}

func (c *Controller) finalizeSnapshot(serial string, opts SnapshotOptions, elements []Element, fgPkg, fgAct, rootPkg string, rotation int, truncated bool, w, h int) (map[string]any, []Element, string) {
	if fgPkg == "" {
		fgPkg = rootPkg
	}

	c.mu.Lock()
	c.snapSeq++
	snapID := fmt.Sprintf("asnap_%d", c.snapSeq)
	prevSnap := c.lastSnapshot
	refMap := make(map[string]Element, len(elements))
	for _, el := range elements {
		refMap[el.Ref] = el
	}
	c.refs = refMap
	c.lastElements = append([]Element(nil), elements...)
	c.lastSnapID = snapID
	defaultFormat := c.cfg.SnapshotFormat
	c.mu.Unlock()

	format := strings.TrimSpace(opts.Format)
	if format == "" {
		format = defaultFormat
	}
	if format != "json" {
		format = "compact"
	}

	internalSnap := map[string]any{
		"snapshot_id": snapID,
		"package":     fgPkg,
		"activity":    fgAct,
		"_elements":   elements,
	}
	changes := DiffSnapshots(prevSnap, internalSnap)

	c.mu.Lock()
	c.lastSnapshot = internalSnap
	c.mu.Unlock()

	snap := map[string]any{
		"snapshot_id":    snapID,
		"android_serial": serial,
		"package":        fgPkg,
		"activity":       fgAct,
		"rotation":       rotation,
		"screen":         map[string]any{"width": w, "height": h},
		"element_count":  len(elements),
		"format":         format,
	}
	if truncated {
		snap["truncated"] = true
	}
	if changes != nil {
		snap["changes"] = changes
	}
	if format == "compact" {
		snap["elements_text"] = FormatCompactElements(elements, opts.IncludeBounds)
	} else {
		snap["elements"] = elements
	}
	return snap, elements, snapID
}

// ScreenshotOptions configures Controller.Screenshot.
type ScreenshotOptions struct {
	MaxDim   int
	Annotate bool
}

// ScreenshotCapture holds the base64 JPEG screenshot (or capture error) produced alongside an observation.
type ScreenshotCapture struct {
	Data string
	Meta map[string]any
	Err  error
}

const observedScreenshotKey = "_observed_screenshot"

func attachObservedScreenshot(payload map[string]any, cap ScreenshotCapture) {
	payload[observedScreenshotKey] = cap
}

// ExtractObservedScreenshot removes and returns any pre-captured screenshot attached to an action payload.
func ExtractObservedScreenshot(payload map[string]any) (ScreenshotCapture, bool) {
	if payload == nil {
		return ScreenshotCapture{}, false
	}
	raw, ok := payload[observedScreenshotKey]
	if !ok {
		return ScreenshotCapture{}, false
	}
	delete(payload, observedScreenshotKey)
	cap, ok := raw.(ScreenshotCapture)
	return cap, ok
}

func (c *Controller) captureScreenPNG(ctx context.Context, serial string) ([]byte, error) {
	timeout := c.actionTimeout()
	if timeout < 10*time.Second {
		timeout = 10 * time.Second
	}
	pngBytes, stderr, err := c.runADBBytes(ctx, timeout, "-s", serial, "exec-out", "screencap", "-p")
	if err != nil {
		detail := strings.TrimSpace(stderr)
		if detail == "" {
			detail = err.Error()
		}
		return nil, errs.New("SCREENSHOT_FAILED", "Failed to capture Android screen: "+detail, "Check adb devices and ensure the device is connected and awake.", nil)
	}
	return pngBytes, nil
}

func (c *Controller) finalizeScreenshot(serial string, pngBytes []byte, opts ScreenshotOptions, elems []Element, snapID string) (string, map[string]any, error) {
	b64, meta, err := ProcessScreenshot(pngBytes, opts.MaxDim, elems, opts.Annotate)
	if err != nil {
		return "", nil, errs.New("SCREENSHOT_FAILED", err.Error(), "Retry app_screenshot; FLAG_SECURE apps may block screenshots.", nil)
	}
	meta["android_serial"] = serial
	if opts.Annotate && snapID != "" {
		meta["snapshot_id"] = snapID
	}
	return b64, meta, nil
}

// SnapshotWithScreenshot dumps the UI hierarchy and captures the Android display concurrently.
// If Snapshot fails, any in-flight screencap is canceled and the snapshot error is returned directly.
// If Snapshot succeeds and screencap fails, the snapshot is returned with shot.Err populated.
func (c *Controller) SnapshotWithScreenshot(ctx context.Context, snapOpts SnapshotOptions, shotOpts ScreenshotOptions) (map[string]any, ScreenshotCapture, error) {
	serial, err := c.ensureSerial(ctx, false)
	if err != nil {
		return nil, ScreenshotCapture{}, err
	}
	capCtx, cancelCap := context.WithCancel(ctx)
	defer cancelCap()

	var (
		snap     map[string]any
		elems    []Element
		snapID   string
		snapErr  error
		pngBytes []byte
		capErr   error
		wg       sync.WaitGroup
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		snap, elems, snapID, snapErr = c.snapshotDetailed(ctx, snapOpts)
		if snapErr != nil {
			cancelCap()
		}
	}()
	go func() {
		defer wg.Done()
		pngBytes, capErr = c.captureScreenPNG(capCtx, serial)
	}()
	wg.Wait()

	if snapErr != nil {
		return nil, ScreenshotCapture{}, snapErr
	}
	if capErr != nil {
		return snap, ScreenshotCapture{Err: capErr}, nil
	}
	b64, meta, procErr := c.finalizeScreenshot(serial, pngBytes, shotOpts, elems, snapID)
	if procErr != nil {
		return snap, ScreenshotCapture{Err: procErr}, nil
	}
	return snap, ScreenshotCapture{Data: b64, Meta: meta}, nil
}

// Screenshot captures the Android display as a base64 JPEG with optional Set-of-Marks ref boxes.
func (c *Controller) Screenshot(ctx context.Context, opts ScreenshotOptions) (string, map[string]any, error) {
	serial, err := c.ensureSerial(ctx, false)
	if err != nil {
		return "", nil, err
	}
	var (
		elems    []Element
		snapID   string
		needSnap bool
	)
	if opts.Annotate {
		c.mu.Lock()
		if len(c.lastElements) > 0 {
			elems = append([]Element(nil), c.lastElements...)
			snapID = c.lastSnapID
		} else {
			needSnap = true
		}
		c.mu.Unlock()
	}

	var (
		pngBytes []byte
		capErr   error
	)
	if needSnap {
		snapCtx, cancelSnap := context.WithCancel(ctx)
		defer cancelSnap()

		var (
			snapElems []Element
			newSnapID string
			snapErr   error
			wg        sync.WaitGroup
		)
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, snapElems, newSnapID, snapErr = c.snapshotDetailed(snapCtx, SnapshotOptions{})
		}()
		go func() {
			defer wg.Done()
			pngBytes, capErr = c.captureScreenPNG(ctx, serial)
			if capErr != nil {
				cancelSnap()
			}
		}()
		wg.Wait()

		if capErr != nil {
			return "", nil, capErr
		}
		if snapErr == nil {
			elems = snapElems
			snapID = newSnapID
		}
	} else {
		pngBytes, capErr = c.captureScreenPNG(ctx, serial)
		if capErr != nil {
			return "", nil, capErr
		}
	}

	return c.finalizeScreenshot(serial, pngBytes, opts, elems, snapID)
}

func (c *Controller) resolveTarget(ctx context.Context, ref, text, resourceID string) (Element, error) {
	if ref != "" {
		c.mu.Lock()
		el, ok := c.refs[ref]
		c.mu.Unlock()
		if !ok {
			return Element{}, errs.New("STALE_REF", fmt.Sprintf("Unknown or stale Android UI ref %q.", ref), "Call app_snapshot first to get fresh a1/a2 refs.", nil)
		}
		return el, nil
	}
	// Convenience targeting by text or resource_id: check cached elements first, then refresh snapshot once.
	find := func(list []Element) (Element, bool) {
		tLower := strings.ToLower(strings.TrimSpace(text))
		idLower := strings.ToLower(strings.TrimSpace(resourceID))
		// Exact match pass
		for _, el := range list {
			if idLower != "" && (strings.EqualFold(el.ResourceID, idLower) || strings.EqualFold(el.ShortID, idLower)) {
				return el, true
			}
			if tLower != "" && (strings.EqualFold(el.Text, tLower) || strings.EqualFold(el.ContentDesc, tLower)) {
				return el, true
			}
		}
		// Substring match pass
		for _, el := range list {
			if idLower != "" && (strings.Contains(strings.ToLower(el.ResourceID), idLower) || strings.Contains(strings.ToLower(el.ShortID), idLower)) {
				return el, true
			}
			if tLower != "" && (strings.Contains(strings.ToLower(el.Text), tLower) || strings.Contains(strings.ToLower(el.ContentDesc), tLower)) {
				return el, true
			}
		}
		return Element{}, false
	}

	c.mu.Lock()
	cached := append([]Element(nil), c.lastElements...)
	c.mu.Unlock()
	if el, ok := find(cached); ok {
		return el, nil
	}
	if _, err := c.Snapshot(ctx, SnapshotOptions{}); err != nil {
		return Element{}, err
	}
	c.mu.Lock()
	fresh := append([]Element(nil), c.lastElements...)
	c.mu.Unlock()
	if el, ok := find(fresh); ok {
		return el, nil
	}
	return Element{}, errs.New("ELEMENT_NOT_FOUND", "No matching Android UI element found.", "Inspect app_snapshot to verify visible text/resource_id, or scroll first.", nil)
}

// WaitOptions configures post-action or standalone waiting on Android UI conditions.
type WaitOptions struct {
	Text               string
	TextAbsent         string
	ResourceID         string
	Package            string
	PackageAbsent      string
	MS                 int
	TimeoutMS          int
	IncludeScreenshot  bool
	AnnotateScreenshot bool
}

// Wait waits for a UI condition or bounded delay.
func (c *Controller) Wait(ctx context.Context, opts WaitOptions) (map[string]any, error) {
	hasCond := opts.Text != "" || opts.TextAbsent != "" || opts.ResourceID != "" || opts.Package != "" || opts.PackageAbsent != ""
	if !hasCond {
		ms := opts.MS
		if ms <= 0 {
			ms = 500
		}
		if ms > 5000 {
			ms = 5000
		}
		timer := time.NewTimer(time.Duration(ms) * time.Millisecond)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-timer.C:
		}
		return map[string]any{"waited_ms": ms, "matched": true}, nil
	}

	timeoutMS := opts.TimeoutMS
	if timeoutMS <= 0 {
		timeoutMS = 8000
	}
	if timeoutMS > 25000 {
		timeoutMS = 25000
	}
	deadline := time.Now().Add(time.Duration(timeoutMS) * time.Millisecond)
	started := time.Now()
	var lastSnap map[string]any
	var lastProbe *uiProbe

	packageOnly := opts.Text == "" && opts.TextAbsent == "" && opts.ResourceID == ""
	needPkg := opts.Package != "" || opts.PackageAbsent != ""
	var serial string

	for {
		if packageOnly {
			if serial == "" {
				if s, err := c.ensureSerial(ctx, false); err == nil {
					serial = s
				}
			}
			if serial != "" {
				fgPkg, _ := c.currentForeground(ctx, serial)
				if fgPkg == "" {
					snap, err := c.Snapshot(ctx, SnapshotOptions{})
					if err == nil {
						lastSnap = snap
						if c.matchesWait(opts, snap) {
							return map[string]any{
								"matched":    true,
								"elapsed_ms": time.Since(started).Milliseconds(),
								"snapshot":   snap,
							}, nil
						}
					}
				} else if matchesPackageWait(opts, fgPkg) {
					if opts.IncludeScreenshot {
						snap, cap, err := c.SnapshotWithScreenshot(ctx, SnapshotOptions{}, ScreenshotOptions{Annotate: opts.AnnotateScreenshot})
						if err == nil {
							res := map[string]any{
								"matched":    true,
								"elapsed_ms": time.Since(started).Milliseconds(),
								"snapshot":   snap,
							}
							attachObservedScreenshot(res, cap)
							return res, nil
						}
					} else {
						snap, err := c.Snapshot(ctx, SnapshotOptions{})
						if err == nil {
							return map[string]any{
								"matched":    true,
								"elapsed_ms": time.Since(started).Milliseconds(),
								"snapshot":   snap,
							}, nil
						}
					}
				}
			}
		} else {
			if serial == "" {
				if s, err := c.ensureSerial(ctx, false); err == nil {
					serial = s
				}
			}
			if serial != "" {
				probe, err := c.probeUIForWait(ctx, serial, needPkg)
				if err == nil {
					probeCopy := probe
					lastProbe = &probeCopy
					pkg := probe.fgPkg
					if pkg == "" {
						pkg = probe.rootPkg
					}
					if matchesWaitState(opts, pkg, probe.elements) {
						snap, cap, hasShot := c.finalizeWaitProbe(ctx, serial, probe, opts.IncludeScreenshot, opts.AnnotateScreenshot)
						res := map[string]any{
							"matched":    true,
							"elapsed_ms": time.Since(started).Milliseconds(),
							"snapshot":   snap,
						}
						if hasShot {
							attachObservedScreenshot(res, cap)
						}
						return res, nil
					}
				}
			}
		}
		if time.Now().After(deadline) {
			if lastSnap == nil && ctx.Err() == nil {
				if lastProbe != nil && serial != "" {
					lastSnap, _, _ = c.finalizeWaitProbe(ctx, serial, *lastProbe, false, false)
				} else if snap, err := c.Snapshot(ctx, SnapshotOptions{}); err == nil {
					lastSnap = snap
				}
			}
			return nil, errs.New("WAIT_TIMEOUT", fmt.Sprintf("Android wait condition not met within %d ms.", timeoutMS), "Inspect app_snapshot or app_screenshot to see the current screen state.", map[string]any{"last_snapshot": lastSnap})
		}
		timer := time.NewTimer(350 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
}

type uiProbe struct {
	elements  []Element
	rootPkg   string
	fgPkg     string
	fgAct     string
	hasFG     bool
	rotation  int
	truncated bool
}

func (c *Controller) probeUIForWait(ctx context.Context, serial string, needFG bool) (uiProbe, error) {
	var (
		rawXML       string
		dumpErr      error
		fgPkg, fgAct string
	)
	if needFG {
		probeCtx, cancelProbes := context.WithCancel(ctx)
		defer cancelProbes()

		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			rawXML, dumpErr = c.dumpUIXML(probeCtx, serial)
			if dumpErr != nil {
				cancelProbes()
			}
		}()
		go func() {
			defer wg.Done()
			fgPkg, fgAct = c.currentForeground(probeCtx, serial)
		}()
		wg.Wait()
	} else {
		rawXML, dumpErr = c.dumpUIXML(ctx, serial)
	}
	if dumpErr != nil {
		return uiProbe{}, dumpErr
	}
	elements, rootPkg, rotation, truncated, err := ParseHierarchy(rawXML, ParseOptions{})
	if err != nil {
		return uiProbe{}, err
	}
	return uiProbe{
		elements:  elements,
		rootPkg:   rootPkg,
		fgPkg:     fgPkg,
		fgAct:     fgAct,
		hasFG:     needFG,
		rotation:  rotation,
		truncated: truncated,
	}, nil
}

func (c *Controller) finalizeWaitProbe(ctx context.Context, serial string, probe uiProbe, includeScreenshot, annotateScreenshot bool) (map[string]any, ScreenshotCapture, bool) {
	var (
		w, h     int
		fgPkg    = probe.fgPkg
		fgAct    = probe.fgAct
		pngBytes []byte
		capErr   error
		wg       sync.WaitGroup
	)
	wg.Add(1)
	go func() {
		defer wg.Done()
		w, h = c.ensureScreenSize(ctx, serial)
	}()
	if !probe.hasFG {
		wg.Add(1)
		go func() {
			defer wg.Done()
			fgPkg, fgAct = c.currentForeground(ctx, serial)
		}()
	}
	if includeScreenshot {
		wg.Add(1)
		go func() {
			defer wg.Done()
			pngBytes, capErr = c.captureScreenPNG(ctx, serial)
		}()
	}
	wg.Wait()

	snap, elems, snapID := c.finalizeSnapshot(serial, SnapshotOptions{}, probe.elements, fgPkg, fgAct, probe.rootPkg, probe.rotation, probe.truncated, w, h)
	if !includeScreenshot {
		return snap, ScreenshotCapture{}, false
	}
	if capErr != nil {
		return snap, ScreenshotCapture{Err: capErr}, true
	}
	b64, meta, procErr := c.finalizeScreenshot(serial, pngBytes, ScreenshotOptions{Annotate: annotateScreenshot}, elems, snapID)
	if procErr != nil {
		return snap, ScreenshotCapture{Err: procErr}, true
	}
	return snap, ScreenshotCapture{Data: b64, Meta: meta}, true
}

func matchesPackageWait(opts WaitOptions, pkg string) bool {
	if opts.Package != "" && !strings.EqualFold(pkg, opts.Package) {
		return false
	}
	if opts.PackageAbsent != "" && strings.EqualFold(pkg, opts.PackageAbsent) {
		return false
	}
	return true
}

func matchesWaitState(opts WaitOptions, pkg string, elems []Element) bool {
	if !matchesPackageWait(opts, pkg) {
		return false
	}
	if opts.Text != "" {
		needle := strings.ToLower(opts.Text)
		found := false
		for _, el := range elems {
			if strings.Contains(strings.ToLower(el.Text), needle) || strings.Contains(strings.ToLower(el.ContentDesc), needle) {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	if opts.TextAbsent != "" {
		needle := strings.ToLower(opts.TextAbsent)
		for _, el := range elems {
			if strings.Contains(strings.ToLower(el.Text), needle) || strings.Contains(strings.ToLower(el.ContentDesc), needle) {
				return false
			}
		}
	}
	if opts.ResourceID != "" {
		needle := strings.ToLower(opts.ResourceID)
		found := false
		for _, el := range elems {
			if strings.Contains(strings.ToLower(el.ResourceID), needle) || strings.EqualFold(el.ShortID, needle) {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

func (c *Controller) matchesWait(opts WaitOptions, snap map[string]any) bool {
	pkg, _ := snap["package"].(string)
	if !matchesPackageWait(opts, pkg) {
		return false
	}
	c.mu.Lock()
	elems := append([]Element(nil), c.lastElements...)
	c.mu.Unlock()
	return matchesWaitState(opts, pkg, elems)
}

// ObserveOptions configures post-action waiting, snapshot, and screenshot capture.
type ObserveOptions struct {
	WaitFor            *WaitOptions
	IncludeSnapshot    bool
	IncludeScreenshot  bool
	AnnotateScreenshot bool
}

func (c *Controller) observeAfterAction(ctx context.Context, payload map[string]any, obs ObserveOptions) map[string]any {
	if obs.WaitFor != nil {
		wOpts := *obs.WaitFor
		if obs.IncludeScreenshot {
			wOpts.IncludeScreenshot = true
			wOpts.AnnotateScreenshot = obs.AnnotateScreenshot
		}
		wres, werr := c.Wait(ctx, wOpts)
		if werr != nil {
			payload["wait_error"] = errs.Describe(werr)
		} else {
			cap, hasShot := ExtractObservedScreenshot(wres)
			if hasShot {
				attachObservedScreenshot(payload, cap)
			}
			if snap, ok := wres["snapshot"].(map[string]any); ok && obs.IncludeSnapshot {
				payload["snapshot"] = snap
				delete(wres, "snapshot")
				payload["wait"] = wres
				if obs.IncludeScreenshot && !hasShot {
					b64, meta, serr := c.Screenshot(ctx, ScreenshotOptions{Annotate: obs.AnnotateScreenshot})
					attachObservedScreenshot(payload, ScreenshotCapture{Data: b64, Meta: meta, Err: serr})
				}
				return payload
			}
			payload["wait"] = wres
			if hasShot {
				obs.IncludeScreenshot = false
			}
		}
	}
	if obs.IncludeSnapshot && obs.IncludeScreenshot {
		serial, err := c.ensureSerial(ctx, false)
		if err != nil {
			payload["observation_error"] = errs.Describe(err)
			attachObservedScreenshot(payload, ScreenshotCapture{Err: err})
			return payload
		}
		var (
			snap     map[string]any
			elems    []Element
			snapID   string
			snapErr  error
			pngBytes []byte
			capErr   error
			wg       sync.WaitGroup
		)
		wg.Add(2)
		go func() {
			defer wg.Done()
			snap, elems, snapID, snapErr = c.snapshotDetailed(ctx, SnapshotOptions{})
		}()
		go func() {
			defer wg.Done()
			pngBytes, capErr = c.captureScreenPNG(ctx, serial)
		}()
		wg.Wait()

		if snapErr != nil {
			payload["observation_error"] = errs.Describe(snapErr)
			elems = nil
			snapID = ""
		} else {
			payload["snapshot"] = snap
		}
		if capErr != nil {
			attachObservedScreenshot(payload, ScreenshotCapture{Err: capErr})
		} else {
			b64, meta, procErr := c.finalizeScreenshot(serial, pngBytes, ScreenshotOptions{Annotate: obs.AnnotateScreenshot}, elems, snapID)
			attachObservedScreenshot(payload, ScreenshotCapture{Data: b64, Meta: meta, Err: procErr})
		}
		return payload
	}
	if obs.IncludeSnapshot {
		snap, serr := c.Snapshot(ctx, SnapshotOptions{})
		if serr != nil {
			payload["observation_error"] = errs.Describe(serr)
		} else {
			payload["snapshot"] = snap
		}
	} else if obs.IncludeScreenshot {
		b64, meta, serr := c.Screenshot(ctx, ScreenshotOptions{Annotate: obs.AnnotateScreenshot})
		attachObservedScreenshot(payload, ScreenshotCapture{Data: b64, Meta: meta, Err: serr})
	}
	return payload
}

// TapOptions configures Controller.Tap.
type TapOptions struct {
	Ref        string
	Text       string
	ResourceID string
	X          *int
	Y          *int
	LongPress  bool
	DurationMS int
	TapCount   int
	ObserveOptions
}

// Tap taps or long-presses an element (by ref, text, resource_id) or explicit pixel coordinates.
func (c *Controller) Tap(ctx context.Context, opts TapOptions) (map[string]any, error) {
	serial, err := c.ensureSerial(ctx, false)
	if err != nil {
		return nil, err
	}
	var x, y int
	var targetMeta map[string]any
	if opts.Ref != "" || opts.Text != "" || opts.ResourceID != "" {
		el, err := c.resolveTarget(ctx, opts.Ref, opts.Text, opts.ResourceID)
		if err != nil {
			return nil, err
		}
		x, y = el.Bounds.CX, el.Bounds.CY
		targetMeta = map[string]any{"ref": el.Ref, "label": el.DisplayLabel(), "resource_id": el.ResourceID}
	} else if opts.X != nil && opts.Y != nil {
		x, y = *opts.X, *opts.Y
	} else {
		return nil, errs.New("INVALID_ARGUMENTS", "Provide ref, text, resource_id, or both x and y coordinates.", "Inspect app_snapshot for refs or app_screenshot for coordinates.", nil)
	}
	if x < 0 || y < 0 {
		return nil, errs.New("INVALID_ARGUMENTS", "Tap coordinates must be non-negative.", "Use valid screen pixel coordinates.", nil)
	}

	if opts.LongPress {
		dur := clampLongPressDuration(opts.DurationMS)
		if _, stderr, err := c.runADB(ctx, c.actionTimeout()+time.Duration(dur)*time.Millisecond, "-s", serial, "shell", "input", "swipe",
			strconv.Itoa(x), strconv.Itoa(y), strconv.Itoa(x), strconv.Itoa(y), strconv.Itoa(dur)); err != nil {
			return nil, wrapInputErr("long_press", stderr, err)
		}
	} else {
		count := clampTapCount(opts.TapCount)
		if count == 1 {
			if _, stderr, err := c.runADB(ctx, c.actionTimeout(), "-s", serial, "shell", "input", "tap",
				strconv.Itoa(x), strconv.Itoa(y)); err != nil {
				return nil, wrapInputErr("tap", stderr, err)
			}
		} else {
			cmds := buildTapCommands(x, y, false, 0, count)
			for _, chunk := range buildShellChunks(cmds, maxTypeShellBytes) {
				if _, stderr, err := c.runADB(ctx, c.actionTimeout()+chunk.extraTimeout, "-s", serial, "shell", chunk.script); err != nil {
					return nil, wrapInputErr("tap", stderr, err)
				}
			}
		}
	}

	c.ClearRefs()
	out := map[string]any{
		"action":     "tap",
		"executed":   true,
		"x":          x,
		"y":          y,
		"long_press": opts.LongPress,
	}
	if targetMeta != nil {
		out["target"] = targetMeta
	}
	return c.observeAfterAction(ctx, out, opts.ObserveOptions), nil
}

// SwipeOptions configures Controller.Swipe.
type SwipeOptions struct {
	Direction      string // "up", "down", "left", "right"
	Ref            string
	Distance       float64 // 0.1..0.9 of box/screen
	X1, Y1, X2, Y2 *int
	DurationMS     int
	ObserveOptions
}

// Swipe performs a directional scroll/swipe or an explicit coordinate swipe.
func (c *Controller) Swipe(ctx context.Context, opts SwipeOptions) (map[string]any, error) {
	serial, err := c.ensureSerial(ctx, false)
	if err != nil {
		return nil, err
	}
	var x1, y1, x2, y2 int
	if opts.X1 != nil && opts.Y1 != nil && opts.X2 != nil && opts.Y2 != nil {
		x1, y1, x2, y2 = *opts.X1, *opts.Y1, *opts.X2, *opts.Y2
	} else if opts.Direction != "" {
		var box Rect
		if opts.Ref != "" {
			el, err := c.resolveTarget(ctx, opts.Ref, "", "")
			if err != nil {
				return nil, err
			}
			box = el.Bounds
		} else {
			w, h := c.ensureScreenSize(ctx, serial)
			box = Rect{X: 0, Y: 0, Width: w, Height: h, CX: w / 2, CY: h / 2}
		}
		dist := opts.Distance
		if dist <= 0 {
			dist = 0.55
		}
		if dist < 0.1 {
			dist = 0.1
		}
		if dist > 0.9 {
			dist = 0.9
		}
		halfDX := int(float64(box.Width) * dist / 2)
		halfDY := int(float64(box.Height) * dist / 2)
		switch strings.ToLower(strings.TrimSpace(opts.Direction)) {
		case "up":
			// Swipe finger up (scrolls content down)
			x1, x2 = box.CX, box.CX
			y1, y2 = box.CY+halfDY, box.CY-halfDY
		case "down":
			// Swipe finger down (scrolls content up)
			x1, x2 = box.CX, box.CX
			y1, y2 = box.CY-halfDY, box.CY+halfDY
		case "left":
			y1, y2 = box.CY, box.CY
			x1, x2 = box.CX+halfDX, box.CX-halfDX
		case "right":
			y1, y2 = box.CY, box.CY
			x1, x2 = box.CX-halfDX, box.CX+halfDX
		default:
			return nil, errs.New("INVALID_ARGUMENTS", "direction must be up, down, left, or right.", "Pass a valid swipe direction or explicit x1,y1,x2,y2 coordinates.", nil)
		}
	} else {
		return nil, errs.New("INVALID_ARGUMENTS", "Provide direction or explicit x1, y1, x2, y2 coordinates.", "Example: direction: \"up\" to scroll down.", nil)
	}

	dur := opts.DurationMS
	if dur <= 0 {
		dur = 300
	}
	if dur < 50 {
		dur = 50
	}
	if dur > 5000 {
		dur = 5000
	}

	if _, stderr, err := c.runADB(ctx, c.actionTimeout(), "-s", serial, "shell", "input", "swipe",
		strconv.Itoa(x1), strconv.Itoa(y1), strconv.Itoa(x2), strconv.Itoa(y2), strconv.Itoa(dur)); err != nil {
		return nil, wrapInputErr("swipe", stderr, err)
	}

	c.ClearRefs()
	out := map[string]any{
		"action":      "swipe",
		"executed":    true,
		"from":        map[string]any{"x": x1, "y": y1},
		"to":          map[string]any{"x": x2, "y": y2},
		"duration_ms": dur,
	}
	if opts.Direction != "" {
		out["direction"] = opts.Direction
	}
	return c.observeAfterAction(ctx, out, opts.ObserveOptions), nil
}

// TypeOptions configures Controller.Type.
type TypeOptions struct {
	Ref        string
	Text       string
	Clear      bool
	PressEnter bool
	ObserveOptions
}

// Type focuses an optional ref, optionally clears existing input, and types ASCII text via ADB.
func (c *Controller) Type(ctx context.Context, opts TypeOptions) (map[string]any, error) {
	serial, err := c.ensureSerial(ctx, false)
	if err != nil {
		return nil, err
	}
	if err := validateASCII(opts.Text); err != nil {
		return nil, err
	}

	var cmds []shellCmd
	if opts.Ref != "" {
		el, err := c.resolveTarget(ctx, opts.Ref, "", "")
		if err != nil {
			return nil, err
		}
		if el.Bounds.CX < 0 || el.Bounds.CY < 0 {
			return nil, errs.New("INVALID_ARGUMENTS", "Tap coordinates must be non-negative.", "Use valid screen pixel coordinates.", nil)
		}
		cmds = append(cmds,
			shellCmd{script: fmt.Sprintf("input tap %d %d", el.Bounds.CX, el.Bounds.CY), completedStepPos: -1},
			shellCmd{script: sleepShellCmd(150), extraTimeout: 150 * time.Millisecond, completedStepPos: -1},
		)
	}

	cmds = appendTypeShellCommands(cmds, opts.Text, opts.Clear, opts.PressEnter, maxTypeShellBytes)

	for _, chunk := range buildShellChunks(cmds, maxTypeShellBytes) {
		if _, stderr, err := c.runADB(ctx, c.actionTimeout()+chunk.extraTimeout, "-s", serial, "shell", chunk.script); err != nil {
			return nil, wrapInputErr("type", stderr, err)
		}
	}

	c.ClearRefs()
	out := map[string]any{
		"action":      "type",
		"executed":    true,
		"length":      len(opts.Text),
		"press_enter": opts.PressEnter,
	}
	if opts.Ref != "" {
		out["ref"] = opts.Ref
	}
	return c.observeAfterAction(ctx, out, opts.ObserveOptions), nil
}

const maxTypeShellBytes = 4096

type shellCmd struct {
	script           string
	extraTimeout     time.Duration
	completedStepPos int // >= 0 for batch step completion markers, -1 otherwise
}

type shellChunk struct {
	script                 string
	extraTimeout           time.Duration
	completedStepPositions []int
}

func validateASCII(text string) error {
	// Validate ASCII before sending any keystrokes (Android `input text` only accepts printable ASCII).
	for _, r := range text {
		if r == '\n' || r == '\r' || r == '\t' {
			continue
		}
		if r < 32 || r > 126 {
			return errs.New(
				"UNSUPPORTED_CHARACTERS",
				fmt.Sprintf("Android adb input text only supports printable ASCII characters (found %q).", r),
				"Use ASCII characters, or paste Unicode text through an app/clipboard workflow.",
				nil,
			)
		}
	}
	return nil
}

func sleepShellCmd(ms int) string {
	if ms <= 0 {
		return ""
	}
	if ms%1000 == 0 {
		return "sleep " + strconv.Itoa(ms/1000)
	}
	return "sleep " + strconv.FormatFloat(float64(ms)/1000.0, 'f', -1, 64)
}

func clampLongPressDuration(dur int) int {
	if dur <= 0 {
		return 700
	}
	if dur > 5000 {
		return 5000
	}
	return dur
}

func clampTapCount(count int) int {
	if count < 1 {
		return 1
	}
	if count > 3 {
		return 3
	}
	return count
}

func clampSwipeDuration(dur int) int {
	if dur <= 0 {
		return 300
	}
	if dur < 50 {
		return 50
	}
	if dur > 5000 {
		return 5000
	}
	return dur
}

func clampWaitMS(ms int) int {
	if ms <= 0 {
		return 500
	}
	if ms > 5000 {
		return 5000
	}
	return ms
}

func buildTapCommands(x, y int, longPress bool, durationMS, tapCount int) []shellCmd {
	if longPress {
		dur := clampLongPressDuration(durationMS)
		return []shellCmd{{
			script:           fmt.Sprintf("input swipe %d %d %d %d %d", x, y, x, y, dur),
			extraTimeout:     time.Duration(dur) * time.Millisecond,
			completedStepPos: -1,
		}}
	}
	count := clampTapCount(tapCount)
	cmds := make([]shellCmd, 0, count*2-1)
	for i := 0; i < count; i++ {
		cmds = append(cmds, shellCmd{
			script:           fmt.Sprintf("input tap %d %d", x, y),
			completedStepPos: -1,
		})
		if i+1 < count {
			cmds = append(cmds, shellCmd{
				script:           sleepShellCmd(80),
				extraTimeout:     80 * time.Millisecond,
				completedStepPos: -1,
			})
		}
	}
	return cmds
}

func appendTypeShellCommands(cmds []shellCmd, text string, clear, pressEnter bool, maxBytes int) []shellCmd {
	var rawCmds []string
	if clear {
		// Move to end, select all (Ctrl+A via keycombination on API 33+ or fallback DEL); ignore clear errors on older APIs.
		rawCmds = append(rawCmds,
			"(input keycombination 113 29 || true)",
			"(input keyevent KEYCODE_DEL || true)",
		)
	}

	normalized := strings.ReplaceAll(text, "\r\n", "\n")
	lines := strings.Split(normalized, "\n")
	for li, line := range lines {
		segments := strings.Split(line, "\t")
		for si, seg := range segments {
			if seg != "" {
				rawCmds = appendInputTextCommands(rawCmds, seg, maxBytes)
			}
			if si+1 < len(segments) {
				rawCmds = append(rawCmds, "input keyevent KEYCODE_TAB")
			}
		}
		if li+1 < len(lines) {
			rawCmds = append(rawCmds, "input keyevent KEYCODE_ENTER")
		}
	}

	if pressEnter {
		rawCmds = append(rawCmds, "input keyevent KEYCODE_ENTER")
	}

	for _, raw := range rawCmds {
		cmds = append(cmds, shellCmd{script: raw, completedStepPos: -1})
	}
	return cmds
}

func appendInputTextCommands(cmds []string, seg string, maxBytes int) []string {
	const prefix = "input text "
	cmd := prefix + encodeInputText(seg)
	if len(cmd) <= maxBytes {
		return append(cmds, cmd)
	}
	var chunk strings.Builder
	chunkLen := len(prefix) + 2
	for i := 0; i < len(seg); i++ {
		ch := seg[i]
		addLen := 1
		switch ch {
		case ' ':
			addLen = 2 // "%s"
		case '\'':
			addLen = 4 // `'\''`
		}
		if chunk.Len() > 0 && chunkLen+addLen > maxBytes {
			cmds = append(cmds, prefix+encodeInputText(chunk.String()))
			chunk.Reset()
			chunkLen = len(prefix) + 2
		}
		chunk.WriteByte(ch)
		chunkLen += addLen
	}
	if chunk.Len() > 0 {
		cmds = append(cmds, prefix+encodeInputText(chunk.String()))
	}
	return cmds
}

func buildShellChunks(cmds []shellCmd, maxBytes int) []shellChunk {
	if len(cmds) == 0 {
		return nil
	}
	const sep = " && "
	var chunks []shellChunk
	var cur strings.Builder
	var curExtra time.Duration
	var curCompleted []int

	flush := func() {
		if cur.Len() == 0 {
			return
		}
		chunks = append(chunks, shellChunk{
			script:                 cur.String(),
			extraTimeout:           curExtra,
			completedStepPositions: curCompleted,
		})
		cur.Reset()
		curExtra = 0
		curCompleted = nil
	}

	for _, cmd := range cmds {
		if cmd.script == "" {
			continue
		}
		if cur.Len() > 0 && cur.Len()+len(sep)+len(cmd.script) > maxBytes {
			flush()
		}
		if cur.Len() > 0 {
			cur.WriteString(sep)
		}
		cur.WriteString(cmd.script)
		curExtra += cmd.extraTimeout
		if cmd.completedStepPos >= 0 {
			curCompleted = append(curCompleted, cmd.completedStepPos)
		}
	}
	flush()
	return chunks
}

func batchTypeShellScripts(cmds []string, maxBytes int) []string {
	if len(cmds) == 0 {
		return nil
	}
	wrapped := make([]shellCmd, len(cmds))
	for i, c := range cmds {
		wrapped[i] = shellCmd{script: c, completedStepPos: -1}
	}
	chunks := buildShellChunks(wrapped, maxBytes)
	out := make([]string, len(chunks))
	for i, ch := range chunks {
		out[i] = ch.script
	}
	return out
}

// encodeInputText formats printable ASCII for `adb shell input text` safely through /system/bin/sh.
func encodeInputText(s string) string {
	// Android's `input text` interprets `%s` as space. Single-quoting prevents /system/bin/sh expansion.
	withSpaces := strings.ReplaceAll(s, " ", "%s")
	return shellQuote(withSpaces)
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

var namedKeys = map[string]string{
	"back":             "KEYCODE_BACK",
	"home":             "KEYCODE_HOME",
	"recents":          "KEYCODE_APP_SWITCH",
	"app_switch":       "KEYCODE_APP_SWITCH",
	"overview":         "KEYCODE_APP_SWITCH",
	"enter":            "KEYCODE_ENTER",
	"return":           "KEYCODE_ENTER",
	"tab":              "KEYCODE_TAB",
	"space":            "KEYCODE_SPACE",
	"escape":           "KEYCODE_ESCAPE",
	"esc":              "KEYCODE_ESCAPE",
	"delete":           "KEYCODE_DEL",
	"backspace":        "KEYCODE_DEL",
	"forward_delete":   "KEYCODE_FORWARD_DEL",
	"power":            "KEYCODE_POWER",
	"wakeup":           "KEYCODE_WAKEUP",
	"wake":             "KEYCODE_WAKEUP",
	"sleep":            "KEYCODE_SLEEP",
	"volume_up":        "KEYCODE_VOLUME_UP",
	"volume_down":      "KEYCODE_VOLUME_DOWN",
	"volume_mute":      "KEYCODE_VOLUME_MUTE",
	"menu":             "KEYCODE_MENU",
	"search":           "KEYCODE_SEARCH",
	"up":               "KEYCODE_DPAD_UP",
	"down":             "KEYCODE_DPAD_DOWN",
	"left":             "KEYCODE_DPAD_LEFT",
	"right":            "KEYCODE_DPAD_RIGHT",
	"center":           "KEYCODE_DPAD_CENTER",
	"media_play_pause": "KEYCODE_MEDIA_PLAY_PAUSE",
	"media_next":       "KEYCODE_MEDIA_NEXT",
	"media_prev":       "KEYCODE_MEDIA_PREVIOUS",
	"copy":             "KEYCODE_COPY",
	"paste":            "KEYCODE_PASTE",
	"cut":              "KEYCODE_CUT",
	"notifications":    "STATUSBAR_NOTIFICATIONS",
	"quick_settings":   "STATUSBAR_SETTINGS",
}

// KeyOptions configures Controller.Key.
type KeyOptions struct {
	Key       string
	LongPress bool
	ObserveOptions
}

// Key sends an Android hardware/navigation keyevent (or statusbar shortcut).
func (c *Controller) Key(ctx context.Context, opts KeyOptions) (map[string]any, error) {
	serial, err := c.ensureSerial(ctx, false)
	if err != nil {
		return nil, err
	}
	raw := strings.TrimSpace(opts.Key)
	if raw == "" {
		return nil, errs.New("INVALID_ARGUMENTS", "key is required.", "Use a named key such as back, home, recents, enter, wakeup, or a KEYCODE_* name.", nil)
	}
	resolved, ok := namedKeys[strings.ToLower(raw)]
	if !ok {
		upper := strings.ToUpper(raw)
		if keycodePattern.MatchString(upper) {
			resolved = upper
		} else {
			return nil, errs.New("INVALID_ARGUMENTS", fmt.Sprintf("Unsupported Android key %q.", raw), "Use back, home, recents, enter, tab, delete, wakeup, volume_up, notifications, or a KEYCODE_* name.", nil)
		}
	}

	if resolved == "STATUSBAR_NOTIFICATIONS" {
		if _, stderr, err := c.runADB(ctx, c.actionTimeout(), "-s", serial, "shell", "cmd", "statusbar", "expand-notifications"); err != nil {
			return nil, wrapInputErr("notifications", stderr, err)
		}
	} else if resolved == "STATUSBAR_SETTINGS" {
		if _, stderr, err := c.runADB(ctx, c.actionTimeout(), "-s", serial, "shell", "cmd", "statusbar", "expand-settings"); err != nil {
			return nil, wrapInputErr("quick_settings", stderr, err)
		}
	} else {
		args := []string{"-s", serial, "shell", "input", "keyevent"}
		if opts.LongPress {
			args = append(args, "--longpress")
		}
		args = append(args, resolved)
		if _, stderr, err := c.runADB(ctx, c.actionTimeout(), args...); err != nil {
			return nil, wrapInputErr("keyevent", stderr, err)
		}
	}

	c.ClearRefs()
	out := map[string]any{
		"action":   "key",
		"executed": true,
		"key":      raw,
		"keycode":  resolved,
	}
	return c.observeAfterAction(ctx, out, opts.ObserveOptions), nil
}

// ManageOptions configures Controller.Manage.
type ManageOptions struct {
	Operation     string // "launch", "stop", "list", "current", "open_uri"
	Package       string
	Activity      string
	URI           string
	Filter        string
	IncludeSystem bool
	ObserveOptions
}

// Manage launches, stops, lists, or inspects Android apps.
func (c *Controller) Manage(ctx context.Context, opts ManageOptions) (map[string]any, error) {
	serial, err := c.ensureSerial(ctx, false)
	if err != nil {
		return nil, err
	}
	op := strings.ToLower(strings.TrimSpace(opts.Operation))
	switch op {
	case "current":
		var (
			pkg, act string
			w, h     int
			wg       sync.WaitGroup
		)
		wg.Add(2)
		go func() {
			defer wg.Done()
			pkg, act = c.currentForeground(ctx, serial)
		}()
		go func() {
			defer wg.Done()
			w, h = c.ensureScreenSize(ctx, serial)
		}()
		wg.Wait()
		return map[string]any{
			"operation":      "current",
			"android_serial": serial,
			"package":        pkg,
			"activity":       act,
			"screen":         map[string]any{"width": w, "height": h},
		}, nil

	case "list":
		args := []string{"-s", serial, "shell", "pm", "list", "packages"}
		if !opts.IncludeSystem {
			args = append(args, "-3")
		}
		stdout, stderr, err := c.runADB(ctx, c.actionTimeout(), args...)
		if err != nil {
			return nil, wrapInputErr("list_packages", stderr, err)
		}
		pkgs := ParsePackages(stdout, opts.Filter)
		sort.Strings(pkgs)
		truncated := false
		if len(pkgs) > 200 {
			pkgs = pkgs[:200]
			truncated = true
		}
		out := map[string]any{
			"operation": "list",
			"packages":  pkgs,
			"count":     len(pkgs),
		}
		if truncated {
			out["truncated"] = true
		}
		return out, nil

	case "launch":
		pkg := strings.TrimSpace(opts.Package)
		if !packagePattern.MatchString(pkg) {
			return nil, errs.New("INVALID_ARGUMENTS", "Valid Android package name is required for launch.", "Call app_manage with operation: \"list\" to find package names.", nil)
		}
		act := strings.TrimSpace(opts.Activity)
		if act != "" {
			if !activityPattern.MatchString(act) {
				return nil, errs.New("INVALID_ARGUMENTS", "Invalid Android activity name.", "Use a component class name such as .MainActivity or com.example.MainActivity.", nil)
			}
			comp := pkg + "/" + act
			if _, stderr, err := c.runADB(ctx, c.actionTimeout(), "-s", serial, "shell", "am", "start", "-n", comp); err != nil {
				return nil, wrapInputErr("launch", stderr, err)
			}
		} else {
			// Try monkey launcher intent first (works for virtually all user apps without knowing activity name).
			outStr, stderr, err := c.runADB(ctx, c.actionTimeout(), "-s", serial, "shell", "monkey", "-p", pkg, "-c", "android.intent.category.LAUNCHER", "1")
			if err != nil || strings.Contains(strings.ToLower(outStr), "no activities found") {
				// Fallback to am start MAIN/LAUNCHER with package restriction.
				if _, stderr2, err2 := c.runADB(ctx, c.actionTimeout(), "-s", serial, "shell", "am", "start",
					"-a", "android.intent.action.MAIN", "-c", "android.intent.category.LAUNCHER", "-p", pkg); err2 != nil {
					if stderr2 != "" {
						stderr = stderr2
					}
					if err == nil {
						err = err2
					}
					return nil, wrapInputErr("launch", stderr, err)
				}
			}
		}
		c.ClearRefs()
		res := map[string]any{
			"action":    "launch",
			"operation": "launch",
			"executed":  true,
			"package":   pkg,
		}
		if act != "" {
			res["activity"] = act
		}
		return c.observeAfterAction(ctx, res, opts.ObserveOptions), nil

	case "open_uri":
		rawURI := strings.TrimSpace(opts.URI)
		parsed, uerr := url.Parse(rawURI)
		if uerr != nil || parsed.Scheme == "" || len(rawURI) > 2048 {
			return nil, errs.New("INVALID_ARGUMENTS", "Valid URI with scheme is required for open_uri.", "Example: https://example.com or tel:123456.", nil)
		}
		args := []string{"-s", serial, "shell", "am", "start", "-a", "android.intent.action.VIEW", "-d", shellQuote(rawURI)}
		if pkg := strings.TrimSpace(opts.Package); pkg != "" {
			if !packagePattern.MatchString(pkg) {
				return nil, errs.New("INVALID_ARGUMENTS", "Invalid Android package name.", "Use a valid Android package identifier.", nil)
			}
			args = append(args, "-p", pkg)
		}
		if _, stderr, err := c.runADB(ctx, c.actionTimeout(), args...); err != nil {
			return nil, wrapInputErr("open_uri", stderr, err)
		}
		c.ClearRefs()
		res := map[string]any{
			"action":    "open_uri",
			"operation": "open_uri",
			"executed":  true,
			"uri":       rawURI,
		}
		return c.observeAfterAction(ctx, res, opts.ObserveOptions), nil

	case "stop":
		pkg := strings.TrimSpace(opts.Package)
		if !packagePattern.MatchString(pkg) {
			return nil, errs.New("INVALID_ARGUMENTS", "Valid Android package name is required for stop.", "Pass the package name from app_manage list or app_status.", nil)
		}
		if _, stderr, err := c.runADB(ctx, c.actionTimeout(), "-s", serial, "shell", "am", "force-stop", pkg); err != nil {
			return nil, wrapInputErr("stop", stderr, err)
		}
		c.ClearRefs()
		res := map[string]any{
			"action":    "stop",
			"operation": "stop",
			"executed":  true,
			"package":   pkg,
		}
		return c.observeAfterAction(ctx, res, opts.ObserveOptions), nil

	default:
		return nil, errs.New("INVALID_ARGUMENTS", fmt.Sprintf("Unsupported app_manage operation %q.", opts.Operation), "Use launch, stop, list, current, or open_uri.", nil)
	}
}

// BatchStep represents one step inside Controller.Batch.
type BatchStep struct {
	Action     string
	Ref        string
	Text       string
	ResourceID string
	X, Y       *int
	X1, Y1     *int
	X2, Y2     *int
	Direction  string
	Distance   float64
	DurationMS int
	LongPress  bool
	TapCount   int
	Clear      bool
	PressEnter bool
	Key        string
	Package    string
	Activity   string
	URI        string
	Wait       *WaitOptions
}

// BatchOptions configures Controller.Batch.
type BatchOptions struct {
	Actions []BatchStep
	ObserveOptions
}

type compiledBatchStep struct {
	index      int
	action     string
	errAction  string
	cmds       []shellCmd
	meta       map[string]any
	clearsRefs bool
}

func batchStepMarker(index int) string {
	return fmt.Sprintf("__cc_step_%d__", index)
}

func makeBatchStepEntry(index int, action string, meta map[string]any) map[string]any {
	entry := map[string]any{
		"index":    index,
		"action":   action,
		"executed": true,
	}
	for k, v := range meta {
		if k != "action" && k != "executed" && k != "snapshot" {
			entry[k] = v
		}
	}
	return entry
}

func (c *Controller) compileBatchStep(ctx context.Context, step BatchStep, idx int, resolvedCoord *Rect) (*compiledBatchStep, bool, error) {
	action := strings.ToLower(strings.TrimSpace(step.Action))
	switch action {
	case "tap":
		if resolvedCoord == nil && (step.Text != "" || step.ResourceID != "") {
			return nil, true, nil
		}
		var x, y int
		if resolvedCoord != nil {
			x, y = resolvedCoord.CX, resolvedCoord.CY
		} else if step.X != nil && step.Y != nil {
			x, y = *step.X, *step.Y
		} else {
			return nil, false, errs.New("INVALID_ARGUMENTS", "Provide ref, text, resource_id, or both x and y coordinates.", "Inspect app_snapshot for refs or app_screenshot for coordinates.", nil)
		}
		if x < 0 || y < 0 {
			return nil, false, errs.New("INVALID_ARGUMENTS", "Tap coordinates must be non-negative.", "Use valid screen pixel coordinates.", nil)
		}
		errAction := "tap"
		if step.LongPress {
			errAction = "long_press"
		}
		return &compiledBatchStep{
			index:     idx,
			action:    step.Action,
			errAction: errAction,
			cmds:      buildTapCommands(x, y, step.LongPress, step.DurationMS, step.TapCount),
			meta: map[string]any{
				"x":          x,
				"y":          y,
				"long_press": step.LongPress,
			},
			clearsRefs: true,
		}, false, nil

	case "swipe":
		var x1, y1, x2, y2 int
		if step.X1 != nil && step.Y1 != nil && step.X2 != nil && step.Y2 != nil {
			x1, y1, x2, y2 = *step.X1, *step.Y1, *step.X2, *step.Y2
		} else if step.Direction != "" {
			dir := strings.ToLower(strings.TrimSpace(step.Direction))
			if dir != "up" && dir != "down" && dir != "left" && dir != "right" {
				return nil, false, errs.New("INVALID_ARGUMENTS", "direction must be up, down, left, or right.", "Pass a valid swipe direction or explicit x1,y1,x2,y2 coordinates.", nil)
			}
			var box Rect
			if resolvedCoord != nil {
				box = *resolvedCoord
			} else {
				c.mu.Lock()
				w, h := c.screenW, c.screenH
				c.mu.Unlock()
				if w <= 0 || h <= 0 {
					serial, err := c.ensureSerial(ctx, false)
					if err != nil {
						return nil, false, err
					}
					w, h = c.ensureScreenSize(ctx, serial)
				}
				box = Rect{X: 0, Y: 0, Width: w, Height: h, CX: w / 2, CY: h / 2}
			}
			dist := step.Distance
			if dist <= 0 {
				dist = 0.55
			}
			if dist < 0.1 {
				dist = 0.1
			}
			if dist > 0.9 {
				dist = 0.9
			}
			halfDX := int(float64(box.Width) * dist / 2)
			halfDY := int(float64(box.Height) * dist / 2)
			switch dir {
			case "up":
				x1, x2, y1, y2 = box.CX, box.CX, box.CY+halfDY, box.CY-halfDY
			case "down":
				x1, x2, y1, y2 = box.CX, box.CX, box.CY-halfDY, box.CY+halfDY
			case "left":
				y1, y2, x1, x2 = box.CY, box.CY, box.CX+halfDX, box.CX-halfDX
			case "right":
				y1, y2, x1, x2 = box.CY, box.CY, box.CX-halfDX, box.CX+halfDX
			}
		} else {
			return nil, false, errs.New("INVALID_ARGUMENTS", "Provide direction or explicit x1, y1, x2, y2 coordinates.", "Example: direction: \"up\" to scroll down.", nil)
		}
		dur := clampSwipeDuration(step.DurationMS)
		meta := map[string]any{
			"from":        map[string]any{"x": x1, "y": y1},
			"to":          map[string]any{"x": x2, "y": y2},
			"duration_ms": dur,
		}
		if step.Direction != "" {
			meta["direction"] = step.Direction
		}
		return &compiledBatchStep{
			index:     idx,
			action:    step.Action,
			errAction: "swipe",
			cmds: []shellCmd{{
				script:           fmt.Sprintf("input swipe %d %d %d %d %d", x1, y1, x2, y2, dur),
				extraTimeout:     time.Duration(dur) * time.Millisecond,
				completedStepPos: -1,
			}},
			meta:       meta,
			clearsRefs: true,
		}, false, nil

	case "type":
		if err := validateASCII(step.Text); err != nil {
			return nil, false, err
		}
		var cmds []shellCmd
		if resolvedCoord != nil {
			if resolvedCoord.CX < 0 || resolvedCoord.CY < 0 {
				return nil, false, errs.New("INVALID_ARGUMENTS", "Tap coordinates must be non-negative.", "Use valid screen pixel coordinates.", nil)
			}
			cmds = append(cmds,
				shellCmd{script: fmt.Sprintf("input tap %d %d", resolvedCoord.CX, resolvedCoord.CY), completedStepPos: -1},
				shellCmd{script: sleepShellCmd(150), extraTimeout: 150 * time.Millisecond, completedStepPos: -1},
			)
		}
		cmds = appendTypeShellCommands(cmds, step.Text, step.Clear, step.PressEnter, maxTypeShellBytes)
		return &compiledBatchStep{
			index:     idx,
			action:    step.Action,
			errAction: "type",
			cmds:      cmds,
			meta: map[string]any{
				"length":      len(step.Text),
				"press_enter": step.PressEnter,
			},
			clearsRefs: true,
		}, false, nil

	case "key":
		raw := strings.TrimSpace(step.Key)
		if raw == "" {
			return nil, false, errs.New("INVALID_ARGUMENTS", "key is required.", "Use a named key such as back, home, recents, enter, wakeup, or a KEYCODE_* name.", nil)
		}
		resolved, ok := namedKeys[strings.ToLower(raw)]
		if !ok {
			upper := strings.ToUpper(raw)
			if keycodePattern.MatchString(upper) {
				resolved = upper
			} else {
				return nil, false, errs.New("INVALID_ARGUMENTS", fmt.Sprintf("Unsupported Android key %q.", raw), "Use back, home, recents, enter, tab, delete, wakeup, volume_up, notifications, or a KEYCODE_* name.", nil)
			}
		}
		var cmd, errAction string
		switch resolved {
		case "STATUSBAR_NOTIFICATIONS":
			cmd = "cmd statusbar expand-notifications"
			errAction = "notifications"
		case "STATUSBAR_SETTINGS":
			cmd = "cmd statusbar expand-settings"
			errAction = "quick_settings"
		default:
			if step.LongPress {
				cmd = "input keyevent --longpress " + resolved
			} else {
				cmd = "input keyevent " + resolved
			}
			errAction = "keyevent"
		}
		return &compiledBatchStep{
			index:     idx,
			action:    step.Action,
			errAction: errAction,
			cmds:      []shellCmd{{script: cmd, completedStepPos: -1}},
			meta: map[string]any{
				"key":     raw,
				"keycode": resolved,
			},
			clearsRefs: true,
		}, false, nil

	case "launch":
		pkg := strings.TrimSpace(step.Package)
		if !packagePattern.MatchString(pkg) {
			return nil, false, errs.New("INVALID_ARGUMENTS", "Valid Android package name is required for launch.", "Call app_manage with operation: \"list\" to find package names.", nil)
		}
		act := strings.TrimSpace(step.Activity)
		if act == "" {
			// Default-launcher launch uses monkey with stdout inspection and am start fallback.
			return nil, true, nil
		}
		if !activityPattern.MatchString(act) {
			return nil, false, errs.New("INVALID_ARGUMENTS", "Invalid Android activity name.", "Use a component class name such as .MainActivity or com.example.MainActivity.", nil)
		}
		comp := pkg + "/" + act
		return &compiledBatchStep{
			index:     idx,
			action:    step.Action,
			errAction: "launch",
			cmds:      []shellCmd{{script: "am start -n " + shellQuote(comp), completedStepPos: -1}},
			meta: map[string]any{
				"operation": "launch",
				"package":   pkg,
				"activity":  act,
			},
			clearsRefs: true,
		}, false, nil

	case "open_uri":
		rawURI := strings.TrimSpace(step.URI)
		parsed, uerr := url.Parse(rawURI)
		if uerr != nil || parsed.Scheme == "" || len(rawURI) > 2048 {
			return nil, false, errs.New("INVALID_ARGUMENTS", "Valid URI with scheme is required for open_uri.", "Example: https://example.com or tel:123456.", nil)
		}
		cmd := "am start -a android.intent.action.VIEW -d " + shellQuote(rawURI)
		if pkg := strings.TrimSpace(step.Package); pkg != "" {
			if !packagePattern.MatchString(pkg) {
				return nil, false, errs.New("INVALID_ARGUMENTS", "Invalid Android package name.", "Use a valid Android package identifier.", nil)
			}
			cmd += " -p " + pkg
		}
		return &compiledBatchStep{
			index:     idx,
			action:    step.Action,
			errAction: "open_uri",
			cmds:      []shellCmd{{script: cmd, completedStepPos: -1}},
			meta: map[string]any{
				"operation": "open_uri",
				"uri":       rawURI,
			},
			clearsRefs: true,
		}, false, nil

	case "stop":
		pkg := strings.TrimSpace(step.Package)
		if !packagePattern.MatchString(pkg) {
			return nil, false, errs.New("INVALID_ARGUMENTS", "Valid Android package name is required for stop.", "Pass the package name from app_manage list or app_status.", nil)
		}
		return &compiledBatchStep{
			index:     idx,
			action:    step.Action,
			errAction: "stop",
			cmds:      []shellCmd{{script: "am force-stop " + pkg, completedStepPos: -1}},
			meta: map[string]any{
				"operation": "stop",
				"package":   pkg,
			},
			clearsRefs: true,
		}, false, nil

	case "wait":
		wOpts := WaitOptions{MS: 500}
		if step.Wait != nil {
			wOpts = *step.Wait
		}
		hasCond := wOpts.Text != "" || wOpts.TextAbsent != "" || wOpts.ResourceID != "" || wOpts.Package != "" || wOpts.PackageAbsent != ""
		if hasCond {
			return nil, true, nil
		}
		ms := clampWaitMS(wOpts.MS)
		return &compiledBatchStep{
			index:     idx,
			action:    step.Action,
			errAction: "wait",
			cmds: []shellCmd{{
				script:           sleepShellCmd(ms),
				extraTimeout:     time.Duration(ms) * time.Millisecond,
				completedStepPos: -1,
			}},
			meta: map[string]any{
				"waited_ms": ms,
				"matched":   true,
			},
			clearsRefs: false,
		}, false, nil

	default:
		return nil, false, errs.New("INVALID_ARGUMENTS", fmt.Sprintf("Unsupported app_batch action %q at index %d.", step.Action, idx), "Use tap, swipe, type, key, launch, open_uri, stop, or wait.", nil)
	}
}

func (c *Controller) flushCompiledBatchSteps(ctx context.Context, queued []*compiledBatchStep, results *[]map[string]any) map[string]any {
	if len(queued) == 0 {
		return nil
	}

	// Check if any step has commands to execute.
	hasAnyCmd := false
	for _, s := range queued {
		if len(s.cmds) > 0 {
			hasAnyCmd = true
			break
		}
	}
	if !hasAnyCmd {
		clearsRefs := false
		for _, s := range queued {
			*results = append(*results, makeBatchStepEntry(s.index, s.action, s.meta))
			if s.clearsRefs {
				clearsRefs = true
			}
		}
		if clearsRefs {
			c.ClearRefs()
		}
		return nil
	}

	serial, err := c.ensureSerial(ctx, false)
	if err != nil {
		first := queued[0]
		return map[string]any{
			"index":  first.index,
			"action": first.action,
			"error":  errs.Describe(err),
		}
	}

	var allCmds []shellCmd
	for pos, s := range queued {
		allCmds = append(allCmds, s.cmds...)
		// Emit completion markers between steps so mid-chunk failures attribute exact step indices.
		if pos+1 < len(queued) {
			allCmds = append(allCmds, shellCmd{
				script:           "echo " + batchStepMarker(s.index),
				completedStepPos: pos,
			})
		}
	}

	chunks := buildShellChunks(allCmds, maxTypeShellBytes)
	nextStepPos := 0
	clearsRefs := false

	recordUpTo := func(inclusivePos int) {
		for nextStepPos <= inclusivePos && nextStepPos < len(queued) {
			s := queued[nextStepPos]
			*results = append(*results, makeBatchStepEntry(s.index, s.action, s.meta))
			if s.clearsRefs {
				clearsRefs = true
			}
			nextStepPos++
		}
	}

	var stopped map[string]any
	for ci, chunk := range chunks {
		stdout, stderr, runErr := c.runADB(ctx, c.actionTimeout()+chunk.extraTimeout, "-s", serial, "shell", chunk.script)
		if runErr != nil {
			for _, pos := range chunk.completedStepPositions {
				if pos >= nextStepPos && strings.Contains(stdout, batchStepMarker(queued[pos].index)) {
					recordUpTo(pos)
				} else if pos >= nextStepPos {
					break
				}
			}
			if nextStepPos < len(queued) {
				failing := queued[nextStepPos]
				if ci > 0 && failing.clearsRefs {
					clearsRefs = true
				}
				stopped = map[string]any{
					"index":  failing.index,
					"action": failing.action,
					"error":  errs.Describe(wrapInputErr(failing.errAction, stderr, runErr)),
				}
			}
			break
		}
		if len(chunk.completedStepPositions) > 0 {
			recordUpTo(chunk.completedStepPositions[len(chunk.completedStepPositions)-1])
		}
		if ci == len(chunks)-1 {
			recordUpTo(len(queued) - 1)
		}
	}

	if clearsRefs {
		c.ClearRefs()
	}
	return stopped
}

// Batch runs up to 10 sequential Android actions and takes a single UI snapshot at the end.
func (c *Controller) Batch(ctx context.Context, opts BatchOptions) (map[string]any, error) {
	if len(opts.Actions) == 0 || len(opts.Actions) > 10 {
		return nil, errs.New("INVALID_ARGUMENTS", "actions must contain between 1 and 10 steps.", "Pass a non-empty array of up to 10 app actions.", nil)
	}
	// Resolve any pre-snapshot refs up front so step 1 doesn't invalidate step 2's ref from the same snapshot!
	resolvedCoords := make([]*Rect, len(opts.Actions))
	for i, step := range opts.Actions {
		if step.Ref != "" {
			el, err := c.resolveTarget(ctx, step.Ref, "", "")
			if err != nil {
				return nil, err
			}
			b := el.Bounds
			resolvedCoords[i] = &b
		}
	}

	results := make([]map[string]any, 0, len(opts.Actions))
	var queued []*compiledBatchStep
	var stopped map[string]any

	for i, step := range opts.Actions {
		compiled, isBarrier, err := c.compileBatchStep(ctx, step, i, resolvedCoords[i])
		if err != nil {
			if len(queued) > 0 {
				if flushStopped := c.flushCompiledBatchSteps(ctx, queued, &results); flushStopped != nil {
					stopped = flushStopped
					break
				}
				queued = queued[:0]
			}
			stopped = map[string]any{
				"index":  i,
				"action": step.Action,
				"error":  errs.Describe(err),
			}
			break
		}
		if !isBarrier {
			queued = append(queued, compiled)
			continue
		}

		// Flush any previously queued deterministic steps before running a live-inspection barrier.
		if len(queued) > 0 {
			if flushStopped := c.flushCompiledBatchSteps(ctx, queued, &results); flushStopped != nil {
				stopped = flushStopped
				break
			}
			queued = queued[:0]
		}

		var stepRes map[string]any
		switch strings.ToLower(strings.TrimSpace(step.Action)) {
		case "tap":
			stepRes, err = c.Tap(ctx, TapOptions{
				Text:       step.Text,
				ResourceID: step.ResourceID,
				X:          step.X,
				Y:          step.Y,
				LongPress:  step.LongPress,
				DurationMS: step.DurationMS,
				TapCount:   step.TapCount,
			})
		case "launch":
			stepRes, err = c.Manage(ctx, ManageOptions{
				Operation: "launch",
				Package:   step.Package,
				Activity:  step.Activity,
			})
		case "wait":
			wOpts := WaitOptions{MS: 500}
			if step.Wait != nil {
				wOpts = *step.Wait
			}
			stepRes, err = c.Wait(ctx, wOpts)
			if stepRes != nil {
				delete(stepRes, "snapshot")
			}
		}

		if err != nil {
			stopped = map[string]any{
				"index":  i,
				"action": step.Action,
				"error":  errs.Describe(err),
			}
			break
		}
		results = append(results, makeBatchStepEntry(i, step.Action, stepRes))
	}

	if stopped == nil && len(queued) > 0 {
		stopped = c.flushCompiledBatchSteps(ctx, queued, &results)
	}

	out := map[string]any{
		"action":    "batch",
		"completed": stopped == nil,
		"executed":  len(results) > 0,
		"results":   results,
	}
	if stopped != nil {
		out["stopped"] = stopped
	}
	return c.observeAfterAction(ctx, out, opts.ObserveOptions), nil
}

func wrapInputErr(action, stderr string, err error) error {
	detail := strings.TrimSpace(stderr)
	if detail == "" && err != nil {
		detail = err.Error()
	}
	return errs.New(
		"ADB_ACTION_FAILED",
		fmt.Sprintf("Android %s failed: %s", action, detail),
		"Check app_status / adb devices and ensure the device is connected and unlocked.",
		nil,
	)
}
