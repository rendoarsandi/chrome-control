package browser

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rendoarsandi/chrome-control/internal/adb"
	"github.com/rendoarsandi/chrome-control/internal/cdp"
	"github.com/rendoarsandi/chrome-control/internal/config"
	"github.com/rendoarsandi/chrome-control/internal/dom"
	"github.com/rendoarsandi/chrome-control/internal/errs"
	"github.com/rendoarsandi/chrome-control/internal/events"
	"github.com/rendoarsandi/chrome-control/internal/flow"
)

const defaultSnapshotKey = `{"filter":null,"frame_id":null,"include_bbox":false,"roles":null,"scope":null,"viewport_only":false}`

// TargetInfo mirrors CDP Target.TargetInfo.
type TargetInfo struct {
	TargetID string `json:"targetId"`
	Type     string `json:"type"`
	Title    string `json:"title"`
	URL      string `json:"url"`
}

// FrameInfo tracks a frame inside an attached page.
type FrameInfo struct {
	ID       string
	ParentID string
	URL      string
	Name     string
}

// DialogInfo describes an open JavaScript alert/confirm/prompt.
type DialogInfo struct {
	Type         string `json:"type"`
	Message      string `json:"message"`
	DefaultValue string `json:"default_value"`
}

// FileChooserInfo holds an intercepted file chooser event.
type FileChooserInfo struct {
	FrameID       string
	BackendNodeID int
	Multiple      bool
}

// DownloadRecord tracks a download captured on a page.
type DownloadRecord struct {
	DownloadID        string `json:"download_id"`
	GUID              string `json:"-"`
	TabID             string `json:"tab_id"`
	URL               string `json:"url"`
	SuggestedFilename string `json:"suggested_filename"`
	Status            string `json:"status"`
	Path              string `json:"path,omitempty"`
	SavedPath         string `json:"saved_path,omitempty"`
	Error             string `json:"error,omitempty"`
	CreatedAt         int64  `json:"created_at"`
}

// RouteEntry describes an active request interception route on a page.
type RouteEntry struct {
	Pattern     string            `json:"pattern"`
	RouteAction string            `json:"route_action"`
	Status      int               `json:"status,omitempty"`
	ContentType string            `json:"content_type,omitempty"`
	Body        string            `json:"-"`
	BodyBytes   int               `json:"body_bytes,omitempty"`
	Headers     map[string]string `json:"headers,omitempty"`
	ErrorCode   string            `json:"error_code,omitempty"`
	compiled    *regexp.Regexp
}

// PageState holds live state for an attached Chrome page target.
type PageState struct {
	TabID     string
	TargetID  string
	SessionID string

	mu                          sync.Mutex
	mainFrameID                 string
	frames                      map[string]*FrameInfo
	frameOrder                  []string
	frameContexts               map[string]int // frameID -> default (main) world executionContextId
	isolatedContexts            map[string]int // frameID -> isolated world executionContextId
	runtimeEnabled              bool
	domEnabled                  bool
	accessibilityEnabled        bool
	fileChooserInterceptEnabled bool
	crashed                     bool
	url                         string
	title                       string
	dialog                      *DialogInfo
	dialogCh                    chan struct{}
	fileChooser                 *FileChooserInfo
	navListeners                map[uint64]func(frameID string)
	nextNavListenerID           uint64
	downloads                   []*DownloadRecord
	routeMu                     sync.Mutex
	routes                      []RouteEntry
	fetchEnabled                bool
	unsubs                      []func()
	closed                      bool
}

func (p *PageState) currentURL() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if f := p.frames[p.mainFrameID]; f != nil && f.URL != "" {
		return f.URL
	}
	return p.url
}

func (p *PageState) currentTitle() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.title != "" {
		return p.title
	}
	return "(loading)"
}

func (p *PageState) hasDialog() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.dialog != nil
}

func (p *PageState) getDialog() *DialogInfo {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.dialog == nil {
		return nil
	}
	cp := *p.dialog
	return &cp
}

func (p *PageState) orderedFrames() []FrameInfo {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]FrameInfo, 0, len(p.frameOrder))
	seen := make(map[string]bool, len(p.frameOrder))
	if p.mainFrameID != "" {
		if mf := p.frames[p.mainFrameID]; mf != nil {
			out = append(out, *mf)
			seen[mf.ID] = true
		}
	}
	for _, id := range p.frameOrder {
		if seen[id] {
			continue
		}
		if f := p.frames[id]; f != nil {
			out = append(out, *f)
			seen[id] = true
		}
	}
	return out
}

func (p *PageState) frameByIndex(idx int) (FrameInfo, bool) {
	frames := p.orderedFrames()
	if idx < 0 || idx >= len(frames) {
		return FrameInfo{}, false
	}
	return frames[idx], true
}

func (p *PageState) contextIDForFrame(frameID string) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.frameContexts[frameID]
}

func (p *PageState) isolatedContextIDForFrame(frameID string) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.isolatedContexts[frameID]
}

func (p *PageState) getMainFrameID() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.mainFrameID
}

func (p *PageState) isCrashed() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.crashed
}

func targetCrashedError(tabID string) error {
	return errs.New(
		"TARGET_CRASHED",
		"The browser tab crashed or was terminated by the page.",
		"Reload the tab, navigate to another URL, or open a new tab before retrying. If the site uses aggressive anti-DevTools scripts, avoid enabling browser_console_messages on it.",
		map[string]any{"tab_id": tabID},
	)
}

func (p *PageState) addNavListener(fn func(string)) func() {
	p.mu.Lock()
	p.nextNavListenerID++
	id := p.nextNavListenerID
	if p.navListeners == nil {
		p.navListeners = make(map[uint64]func(frameID string))
	}
	p.navListeners[id] = fn
	p.mu.Unlock()
	return func() {
		p.mu.Lock()
		if p.navListeners != nil {
			delete(p.navListeners, id)
			if len(p.navListeners) == 0 {
				p.navListeners = nil
			}
		}
		p.mu.Unlock()
	}
}

func (p *PageState) close() {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	p.closed = true
	unsubs := p.unsubs
	p.unsubs = nil
	p.navListeners = nil
	p.mu.Unlock()
	for _, fn := range unsubs {
		fn()
	}
}

type refEntry struct {
	SessionID string
	FrameID   string
	ContextID int
	Index     int
	TabID     string
}

type snapshotFrameEntry struct {
	SessionID  string
	FrameID    string
	ContextID  int
	SnapshotID string
	Stamp      string
	Labels     []string
}

// Options configures a BrowserController.
type Options struct {
	RepairForward   bool
	SelectedTab     string
	FlowStore       *flow.Store
	ADBRunner       adb.Runner
	OperatorSerial  string
	RequestedSerial string
}

// BrowserController manages a direct CDP connection to Chrome, tabs, snapshots, actions, and auxiliary tools.
type BrowserController struct {
	Config          config.Config
	FlowStore       *flow.Store
	adbRunner       adb.Runner
	repairForward   bool
	operatorSerial  string
	requestedSerial string

	prefix   string
	sequence atomic.Int64

	mu                    sync.Mutex
	client                *cdp.Client
	stopped               bool
	targetDiscoveryActive bool
	selected              string
	pages                 map[string]*PageState      // tabID -> attached PageState
	tabInfo               map[string]TargetInfo      // tabID -> latest TargetInfo
	tabOrder              []string                   // deterministic tab ordering
	targetTabs            map[string]string          // targetID -> tabID
	targetWaiters         map[string][]chan struct{} // targetID -> waiters awaiting usable target discovery
	refs                  map[string]refEntry
	snapshotFrames        []snapshotFrameEntry
	lastSnapshot          map[string]any
	lastSnapshotByTab     map[string]map[string]any
	snapshotFilterKey     string
	snapshotCount         int
	eventStreams          map[string]*events.PageEvents // tabID -> stream
	flowCaptures          map[string]*flow.FlowCapture  // tabID -> capture
	downloadDir           string
	downloadsByGUID       map[string]*DownloadRecord
	globalUnsubs          []func()

	// Outcome tracks partial execution metadata for structured error reporting.
	Outcome map[string]any
}

// NewController creates a new BrowserController.
func NewController(cfg config.Config, opts Options) *BrowserController {
	var b [4]byte
	_, _ = rand.Read(b[:])
	fs := opts.FlowStore
	if fs == nil {
		fs = flow.NewStore(cfg.FlowDir)
	}
	opSerial := strings.TrimSpace(opts.OperatorSerial)
	if opSerial == "" {
		opSerial = strings.TrimSpace(cfg.Serial)
	}
	return &BrowserController{
		Config:            cfg,
		FlowStore:         fs,
		adbRunner:         opts.ADBRunner,
		repairForward:     opts.RepairForward,
		operatorSerial:    opSerial,
		requestedSerial:   strings.TrimSpace(opts.RequestedSerial),
		prefix:            hex.EncodeToString(b[:]),
		selected:          opts.SelectedTab,
		pages:             make(map[string]*PageState),
		tabInfo:           make(map[string]TargetInfo),
		targetTabs:        make(map[string]string),
		targetWaiters:     make(map[string][]chan struct{}),
		refs:              make(map[string]refEntry),
		lastSnapshotByTab: make(map[string]map[string]any),
		snapshotFilterKey: defaultSnapshotKey,
		eventStreams:      make(map[string]*events.PageEvents),
		flowCaptures:      make(map[string]*flow.FlowCapture),
		downloadsByGUID:   make(map[string]*DownloadRecord),
		Outcome:           map[string]any{},
	}
}

// SnapshotCount returns the number of snapshots taken by this controller.
func (c *BrowserController) SnapshotCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.snapshotCount
}

// HasSelectedTab reports whether a tab is currently selected.
func (c *BrowserController) HasSelectedTab() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.selected != ""
}

// SelectedTab returns the currently selected tab_id (or empty string if none).
func (c *BrowserController) SelectedTab() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.selected
}

// ResolvedSerial returns the active ADB serial (which may have been updated after mDNS port-rotation fallback).
func (c *BrowserController) ResolvedSerial() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.Config.Serial
}

// InvalidateLastSnapshot clears cached snapshot reuse without releasing DOM refs.
func (c *BrowserController) InvalidateLastSnapshot() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.lastSnapshot = nil
}

// IsConnected reports whether the underlying CDP client is connected.
func (c *BrowserController) IsConnected() bool {
	c.mu.Lock()
	cl := c.client
	c.mu.Unlock()
	return cl != nil && cl.IsConnected()
}

func (c *BrowserController) isTargetDiscoveryActive() bool {
	c.mu.Lock()
	active := c.targetDiscoveryActive
	cl := c.client
	c.mu.Unlock()
	return active && cl != nil && cl.IsConnected()
}

// TargetDiscoveryActive reports whether push-based CDP target discovery is active on the current connection.
func (c *BrowserController) TargetDiscoveryActive() bool {
	return c.isTargetDiscoveryActive()
}

// HasKnownTabs reports whether the controller currently knows of at least one usable page tab.
func (c *BrowserController) HasKnownTabs() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.tabOrder) > 0
}

func (c *BrowserController) assertActive() error {
	c.mu.Lock()
	stopped := c.stopped
	c.mu.Unlock()
	if stopped {
		return errs.New("CONNECTION_RESET", "This browser connection was reset.", "Call browser_status and select the intended tab again. Old element refs are invalid.", nil)
	}
	return nil
}

// NoteInput records that a mutating operation may have been sent to Chrome.
func (c *BrowserController) NoteInput(action, tabID string) error {
	if err := c.assertActive(); err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.Outcome["action"] == "batch" {
		c.Outcome["current_action"] = action
		c.Outcome["may_have_executed"] = true
	} else {
		m := map[string]any{
			"action":            action,
			"may_have_executed": true,
		}
		if tabID != "" {
			m["tab_id"] = tabID
		}
		c.Outcome = m
	}
	return nil
}

// SetOutcomeExecuted marks the current outcome as executed.
func (c *BrowserController) SetOutcomeExecuted() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.Outcome["executed"] = true
}

// ResetOutcome resets the per-request outcome map.
func (c *BrowserController) ResetOutcome() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.Outcome = map[string]any{}
}

// CopyOutcome returns a shallow copy of the current outcome map.
func (c *BrowserController) CopyOutcome() map[string]any {
	c.mu.Lock()
	defer c.mu.Unlock()
	cp := make(map[string]any, len(c.Outcome))
	for k, v := range c.Outcome {
		cp[k] = v
	}
	return cp
}

// Connect establishes (or reuses) the direct CDP WebSocket connection, running ADB recovery when configured.
func (c *BrowserController) Connect(ctx context.Context) (*cdp.Client, error) {
	if err := c.assertActive(); err != nil {
		return nil, err
	}
	c.mu.Lock()
	if c.client != nil && c.client.IsConnected() {
		cl := c.client
		c.mu.Unlock()
		return cl, nil
	}
	c.mu.Unlock()

	c.clearStateLocked(false)

	dialOnce := func(timeout time.Duration) (*cdp.Client, error) {
		if err := c.assertActive(); err != nil {
			return nil, err
		}
		dctx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		return cdp.Dial(dctx, c.Config.Endpoint)
	}

	resolveOpts := func(reconnect bool) adb.ResolveOptions {
		c.mu.Lock()
		req := c.requestedSerial
		cfgSerial := c.Config.Serial
		opSerial := c.operatorSerial
		allowed := append([]string(nil), c.Config.AllowedADBHosts...)
		autoADB := c.Config.AutoADB
		c.mu.Unlock()
		baseline := cfgSerial
		if req != "" {
			baseline = opSerial
		}
		return adb.ResolveOptions{
			ConfiguredSerial: baseline,
			RequestedSerial:  req,
			AllowedHosts:     allowed,
			AutoADB:          autoADB,
			Reconnect:        reconnect,
		}
	}

	forwarded := false
	if c.repairForward && c.Config.AutoADB && adb.CanForward(c.Config.Endpoint) {
		res, err := adb.ForwardChromeWithOptions(ctx, c.Config, resolveOpts(true), c.adbRunner)
		if err != nil {
			return nil, err
		}
		if res.Serial != "" {
			c.mu.Lock()
			if c.requestedSerial != "" || (c.Config.Serial != "" && c.Config.Serial != res.Serial) {
				c.Config.Serial = res.Serial
			}
			c.requestedSerial = ""
			c.mu.Unlock()
		}
		forwarded = true
		c.repairForward = false
	}

	cl, err := dialOnce(5 * time.Second)
	if err != nil {
		if aerr := c.assertActive(); aerr != nil {
			return nil, aerr
		}
		if !c.Config.AutoADB {
			return nil, errs.New(
				"CDP_UNAVAILABLE",
				"Could not connect to Chrome: "+err.Error(),
				"Check CHROME_CDP_URL. For Android, keep Chrome foregrounded with the screen unlocked and forward its debugging socket with adb.",
				nil,
			)
		}
		if !forwarded {
			res, ferr := adb.ForwardChromeWithOptions(ctx, c.Config, resolveOpts(false), c.adbRunner)
			if ferr != nil {
				return nil, ferr
			}
			if res.Serial != "" {
				c.mu.Lock()
				if c.requestedSerial != "" || (c.Config.Serial != "" && c.Config.Serial != res.Serial) {
					c.Config.Serial = res.Serial
				}
				c.requestedSerial = ""
				c.mu.Unlock()
			}
		}
		until := time.Now().Add(6 * time.Second)
		lastErr := err
		for time.Now().Before(until) {
			if aerr := c.assertActive(); aerr != nil {
				return nil, aerr
			}
			rem := time.Until(until)
			if rem > 5*time.Second {
				rem = 5 * time.Second
			}
			if rem < 200*time.Millisecond {
				rem = 200 * time.Millisecond
			}
			cl, lastErr = dialOnce(rem)
			if lastErr == nil {
				break
			}
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(250 * time.Millisecond):
			}
		}
		if cl == nil {
			return nil, errs.New(
				"CDP_UNAVAILABLE",
				"ADB forwarding completed, but Chrome is still unreachable: "+lastErr.Error(),
				"Keep Chrome foregrounded with the screen unlocked, then call browser_status with reconnect: true. Check the current wireless debugging port and Chrome debugging socket.",
				map[string]any{"phase": "connecting", "endpoint": c.Config.Endpoint},
			)
		}
	}

	if err := c.assertActive(); err != nil {
		_ = cl.Close()
		return nil, err
	}

	dlDir, _ := os.MkdirTemp("", "chrome-control-downloads-*")
	c.mu.Lock()
	c.client = cl
	c.downloadDir = dlDir
	c.mu.Unlock()

	unsubBegin := cl.Subscribe("*", "Browser.downloadWillBegin", c.onDownloadWillBegin)
	unsubProg := cl.Subscribe("*", "Browser.downloadProgress", c.onDownloadProgress)
	unsubPageBegin := cl.Subscribe("*", "Page.downloadWillBegin", c.onDownloadWillBegin)
	unsubPageProg := cl.Subscribe("*", "Page.downloadProgress", c.onDownloadProgress)
	unsubTargetCreated := cl.Subscribe("", "Target.targetCreated", c.onTargetCreated)
	unsubTargetInfoChanged := cl.Subscribe("", "Target.targetInfoChanged", c.onTargetInfoChanged)
	unsubTargetDestroyed := cl.Subscribe("", "Target.targetDestroyed", c.onTargetDestroyed)
	c.mu.Lock()
	c.globalUnsubs = append(
		c.globalUnsubs,
		unsubBegin,
		unsubProg,
		unsubPageBegin,
		unsubPageProg,
		unsubTargetCreated,
		unsubTargetInfoChanged,
		unsubTargetDestroyed,
	)
	c.mu.Unlock()

	var setupWG sync.WaitGroup
	if dlDir != "" {
		setupWG.Add(1)
		go func() {
			defer setupWG.Done()
			bctx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
			defer cancel()
			_ = cl.Call(bctx, "", "Browser.setDownloadBehavior", map[string]any{
				"behavior":      "allowAndName",
				"downloadPath":  dlDir,
				"eventsEnabled": true,
			}, nil)
		}()
	}

	var discoverErr error
	setupWG.Add(1)
	go func() {
		defer setupWG.Done()
		dctx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
		defer cancel()
		discoverErr = cl.Call(dctx, "", "Target.setDiscoverTargets", map[string]any{"discover": true}, nil)
	}()
	setupWG.Wait()

	if discoverErr == nil {
		c.mu.Lock()
		if c.client == cl {
			c.targetDiscoveryActive = true
		}
		c.mu.Unlock()
	}

	return cl, nil
}

func isUsablePageTarget(info TargetInfo) bool {
	return info.Type == "page" && info.URL != "" && info.URL != ":"
}

type removedTargetResources struct {
	ps *PageState
	st *events.PageEvents
	fc *flow.FlowCapture
}

func (r removedTargetResources) close() {
	if r.ps != nil {
		r.ps.close()
	}
	if r.st != nil {
		r.st.Close()
	}
	if r.fc != nil {
		r.fc.Close()
	}
}

func syncPageMetadata(ps *PageState, info TargetInfo) {
	if ps == nil {
		return
	}
	ps.mu.Lock()
	if info.URL != "" {
		ps.url = info.URL
	}
	if info.Title != "" {
		ps.title = info.Title
	}
	ps.mu.Unlock()
}

func (c *BrowserController) assignTabIDLocked(targetID string) string {
	tabID, ok := c.targetTabs[targetID]
	if !ok {
		if targetID != "" {
			tabID = "tab_" + targetID
		} else {
			tabID = fmt.Sprintf("tab_%s_%d", c.prefix, c.sequence.Add(1))
		}
		c.targetTabs[targetID] = tabID
	}
	return tabID
}

func (c *BrowserController) reconcileSelectionLocked() {
	if _, ok := c.tabInfo[c.selected]; !ok {
		c.selected = ""
	}
	if len(c.tabInfo) == 1 && c.selected == "" && len(c.tabOrder) == 1 {
		c.selected = c.tabOrder[0]
	}
}

func (c *BrowserController) detachTargetLocked(targetID string) (string, removedTargetResources, bool) {
	tabID, ok := c.targetTabs[targetID]
	if !ok {
		return "", removedTargetResources{}, false
	}
	delete(c.targetTabs, targetID)
	delete(c.tabInfo, tabID)
	ps := c.pages[tabID]
	delete(c.pages, tabID)
	delete(c.lastSnapshotByTab, tabID)
	if c.lastSnapshot != nil && c.lastSnapshot["tab_id"] == tabID {
		c.lastSnapshot = nil
	}
	st := c.eventStreams[tabID]
	delete(c.eventStreams, tabID)
	fc := c.flowCaptures[tabID]
	delete(c.flowCaptures, tabID)
	return tabID, removedTargetResources{ps: ps, st: st, fc: fc}, true
}

func (c *BrowserController) closeTargetWaitersLocked(targetID string) {
	if targetID == "" {
		return
	}
	waiters := c.targetWaiters[targetID]
	if len(waiters) == 0 {
		return
	}
	delete(c.targetWaiters, targetID)
	for _, ch := range waiters {
		close(ch)
	}
}

func (c *BrowserController) unregisterTargetWaiter(targetID string, ch chan struct{}) {
	c.mu.Lock()
	defer c.mu.Unlock()
	waiters := c.targetWaiters[targetID]
	if len(waiters) == 0 {
		return
	}
	filtered := waiters[:0]
	for _, w := range waiters {
		if w != ch {
			filtered = append(filtered, w)
		}
	}
	if len(filtered) == 0 {
		delete(c.targetWaiters, targetID)
	} else {
		c.targetWaiters[targetID] = filtered
	}
}

func (c *BrowserController) upsertTargetLocked(info TargetInfo) *PageState {
	tabID := c.assignTabIDLocked(info.TargetID)
	c.tabInfo[tabID] = info
	foundInOrder := false
	for _, existing := range c.tabOrder {
		if existing == tabID {
			foundInOrder = true
			break
		}
	}
	if !foundInOrder {
		c.tabOrder = append(c.tabOrder, tabID)
	}
	c.reconcileSelectionLocked()
	c.closeTargetWaitersLocked(info.TargetID)
	return c.pages[tabID]
}

func (c *BrowserController) removeTargetLocked(targetID string) removedTargetResources {
	tabID, res, ok := c.detachTargetLocked(targetID)
	if !ok {
		return removedTargetResources{}
	}
	if len(c.tabOrder) > 0 {
		nextOrder := make([]string, 0, len(c.tabOrder))
		for _, existing := range c.tabOrder {
			if existing != tabID {
				nextOrder = append(nextOrder, existing)
			}
		}
		c.tabOrder = nextOrder
	}
	c.reconcileSelectionLocked()
	return res
}

func (c *BrowserController) upsertTarget(info TargetInfo) {
	c.mu.Lock()
	ps := c.upsertTargetLocked(info)
	c.mu.Unlock()
	syncPageMetadata(ps, info)
}

func (c *BrowserController) removeTarget(targetID string) {
	c.mu.Lock()
	res := c.removeTargetLocked(targetID)
	c.mu.Unlock()
	res.close()
}

func (c *BrowserController) onTargetCreated(ev cdp.Event) {
	var p struct {
		TargetInfo TargetInfo `json:"targetInfo"`
	}
	if err := json.Unmarshal(ev.Params, &p); err != nil || !isUsablePageTarget(p.TargetInfo) {
		return
	}
	c.upsertTarget(p.TargetInfo)
}

func (c *BrowserController) onTargetInfoChanged(ev cdp.Event) {
	var p struct {
		TargetInfo TargetInfo `json:"targetInfo"`
	}
	if err := json.Unmarshal(ev.Params, &p); err != nil {
		return
	}
	if !isUsablePageTarget(p.TargetInfo) {
		if p.TargetInfo.TargetID == "" {
			return
		}
		c.removeTarget(p.TargetInfo.TargetID)
		return
	}
	c.upsertTarget(p.TargetInfo)
}

func (c *BrowserController) onTargetDestroyed(ev cdp.Event) {
	var p struct {
		TargetID string `json:"targetId"`
	}
	if err := json.Unmarshal(ev.Params, &p); err != nil || p.TargetID == "" {
		return
	}
	c.removeTarget(p.TargetID)
}

func (c *BrowserController) onDownloadWillBegin(ev cdp.Event) {
	var p struct {
		FrameID           string `json:"frameId"`
		GUID              string `json:"guid"`
		URL               string `json:"url"`
		SuggestedFilename string `json:"suggestedFilename"`
	}
	if err := json.Unmarshal(ev.Params, &p); err != nil || p.GUID == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	var targetPage *PageState
	for _, ps := range c.pages {
		if ps.SessionID == ev.SessionID && ev.SessionID != "" {
			targetPage = ps
			break
		}
		ps.mu.Lock()
		_, hasFrame := ps.frames[p.FrameID]
		ps.mu.Unlock()
		if hasFrame {
			targetPage = ps
			break
		}
	}
	if targetPage == nil && c.selected != "" {
		targetPage = c.pages[c.selected]
	}
	tabID := ""
	if targetPage != nil {
		tabID = targetPage.TabID
	}
	rec := &DownloadRecord{
		DownloadID:        fmt.Sprintf("dl_%s_%d", c.prefix, c.sequence.Add(1)),
		GUID:              p.GUID,
		TabID:             tabID,
		URL:               p.URL,
		SuggestedFilename: p.SuggestedFilename,
		Status:            "pending",
		CreatedAt:         time.Now().UnixMilli(),
	}
	c.downloadsByGUID[p.GUID] = rec
	if targetPage != nil {
		targetPage.mu.Lock()
		targetPage.downloads = append(targetPage.downloads, rec)
		if len(targetPage.downloads) > 20 {
			targetPage.downloads = targetPage.downloads[len(targetPage.downloads)-20:]
		}
		targetPage.mu.Unlock()
	}
}

func (c *BrowserController) onDownloadProgress(ev cdp.Event) {
	var p struct {
		GUID  string `json:"guid"`
		State string `json:"state"`
	}
	if err := json.Unmarshal(ev.Params, &p); err != nil || p.GUID == "" {
		return
	}
	c.mu.Lock()
	rec := c.downloadsByGUID[p.GUID]
	dlDir := c.downloadDir
	c.mu.Unlock()
	if rec == nil {
		return
	}
	var resolvedPath string
	if p.State == "completed" && dlDir != "" {
		candidate := filepath.Join(dlDir, p.GUID)
		if _, err := os.Stat(candidate); err == nil {
			resolvedPath = candidate
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	switch p.State {
	case "completed":
		rec.Status = "completed"
		if resolvedPath != "" {
			rec.Path = resolvedPath
		}
	case "canceled":
		rec.Status = "failed"
		rec.Error = "Download was canceled."
	}
}

// ClearRefs invalidates snapshot references and releases retained DOM nodes asynchronously.
func (c *BrowserController) ClearRefs() {
	c.clearRefsForSession("")
}

func (c *BrowserController) clearRefsForSession(skipSessionID string) {
	c.mu.Lock()
	c.lastSnapshot = nil
	frames := c.snapshotFrames
	c.snapshotFrames = nil
	c.refs = make(map[string]refEntry)
	cl := c.client
	c.mu.Unlock()

	if cl == nil || !cl.IsConnected() || len(frames) == 0 {
		return
	}
	for _, f := range frames {
		if skipSessionID != "" && f.SessionID == skipSessionID {
			continue
		}
		entry := f
		go func() {
			rctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
			defer cancel()
			snapJSON, err := json.Marshal(entry.SnapshotID)
			if err != nil {
				return
			}
			params := map[string]any{
				"expression":    "(" + dom.ClearNodesJS + ")(" + string(snapJSON) + ")",
				"returnByValue": true,
				"awaitPromise":  false,
			}
			if entry.ContextID > 0 {
				params["contextId"] = entry.ContextID
			}
			_ = cl.Call(rctx, entry.SessionID, "Runtime.evaluate", params, nil)
		}()
	}
}

func (c *BrowserController) clearStateLocked(markStopped bool) {
	c.mu.Lock()
	if markStopped {
		c.stopped = true
	}
	cl := c.client
	c.client = nil
	c.targetDiscoveryActive = false
	unsubs := c.globalUnsubs
	c.globalUnsubs = nil
	pages := c.pages
	c.pages = make(map[string]*PageState)
	streams := c.eventStreams
	c.eventStreams = make(map[string]*events.PageEvents)
	captures := c.flowCaptures
	c.flowCaptures = make(map[string]*flow.FlowCapture)
	c.tabInfo = make(map[string]TargetInfo)
	c.tabOrder = nil
	c.targetTabs = make(map[string]string)
	targetWaiters := c.targetWaiters
	c.targetWaiters = make(map[string][]chan struct{})
	c.refs = make(map[string]refEntry)
	c.snapshotFrames = nil
	c.lastSnapshot = nil
	c.lastSnapshotByTab = make(map[string]map[string]any)
	if markStopped {
		c.selected = ""
	}
	c.downloadsByGUID = make(map[string]*DownloadRecord)
	dlDir := c.downloadDir
	c.downloadDir = ""
	c.mu.Unlock()

	for _, waiters := range targetWaiters {
		for _, ch := range waiters {
			close(ch)
		}
	}
	for _, fn := range unsubs {
		fn()
	}
	for _, s := range streams {
		s.Close()
	}
	for _, fc := range captures {
		fc.Close()
	}
	for _, ps := range pages {
		ps.close()
	}
	if cl != nil {
		_ = cl.Close()
	}
	if dlDir != "" {
		_ = os.RemoveAll(dlDir)
	}
}

// Disconnect closes the CDP WebSocket while preserving Chrome and all open tabs.
func (c *BrowserController) Disconnect() {
	c.clearStateLocked(true)
}

// SyncPages queries browser target metadata without attaching to background renderers.
func (c *BrowserController) SyncPages(ctx context.Context) ([]TargetInfo, error) {
	cl, err := c.Connect(ctx)
	if err != nil {
		return nil, err
	}
	if err := c.assertActive(); err != nil {
		return nil, err
	}
	tctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	var res struct {
		TargetInfos []TargetInfo `json:"targetInfos"`
	}
	if err := cl.Call(tctx, "", "Target.getTargets", nil, &res); err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, errs.New("SESSION_TIMEOUT", "Chrome did not answer a browser metadata request.", "Call browser_status with reconnect: true. Keep Chrome foregrounded and the screen unlocked.", nil)
		}
		return nil, err
	}
	if err := c.assertActive(); err != nil {
		return nil, err
	}

	available := make([]TargetInfo, 0, len(res.TargetInfos))
	liveTargets := make(map[string]bool)
	for _, info := range res.TargetInfos {
		if isUsablePageTarget(info) {
			available = append(available, info)
			liveTargets[info.TargetID] = true
		}
	}

	type pageMetadataSync struct {
		ps   *PageState
		info TargetInfo
	}

	var detached []removedTargetResources
	var metadataUpdates []pageMetadataSync

	c.mu.Lock()

	for targetID := range c.targetTabs {
		if !liveTargets[targetID] {
			if _, res, ok := c.detachTargetLocked(targetID); ok {
				detached = append(detached, res)
			}
		}
	}

	var newOrder []string
	seenTab := make(map[string]bool)
	for _, existing := range c.tabOrder {
		if _, ok := c.tabInfo[existing]; ok {
			newOrder = append(newOrder, existing)
			seenTab[existing] = true
		}
	}

	for _, info := range available {
		tabID := c.assignTabIDLocked(info.TargetID)
		c.tabInfo[tabID] = info
		if !seenTab[tabID] {
			newOrder = append(newOrder, tabID)
			seenTab[tabID] = true
		}
		if ps, ok := c.pages[tabID]; ok {
			metadataUpdates = append(metadataUpdates, pageMetadataSync{ps: ps, info: info})
		}
		c.closeTargetWaitersLocked(info.TargetID)
	}
	c.tabOrder = newOrder

	c.reconcileSelectionLocked()

	out := make([]TargetInfo, 0, len(c.tabOrder))
	for _, id := range c.tabOrder {
		out = append(out, c.tabInfo[id])
	}
	c.mu.Unlock()

	for _, res := range detached {
		res.close()
	}
	for _, upd := range metadataUpdates {
		syncPageMetadata(upd.ps, upd.info)
	}
	return out, nil
}

// TabSummary is the public representation of an open Chrome tab.
type TabSummary struct {
	TabID    string `json:"tab_id"`
	URL      string `json:"url"`
	Title    string `json:"title"`
	Selected bool   `json:"selected"`
}

// Tabs lists all usable Chrome page tabs with explicit IDs.
func (c *BrowserController) Tabs(ctx context.Context) ([]TabSummary, error) {
	if _, err := c.SyncPages(ctx); err != nil {
		return nil, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.tabsFromStateLocked(), nil
}

func (c *BrowserController) tabsFromStateLocked() []TabSummary {
	tabs := make([]TabSummary, 0, len(c.tabOrder))
	for _, id := range c.tabOrder {
		info := c.tabInfo[id]
		title := info.Title
		if ps, ok := c.pages[id]; ok && ps.hasDialog() {
			title = "(dialog open)"
		} else if title == "" {
			title = "(loading)"
		}
		tabs = append(tabs, TabSummary{
			TabID:    id,
			URL:      info.URL,
			Title:    title,
			Selected: c.selected == id,
		})
	}
	return tabs
}

// Page resolves and lazily attaches to the requested tab (or the selected tab).
func (c *BrowserController) Page(ctx context.Context, tabID string, activate bool) (*PageState, string, error) {
	return c.page(ctx, tabID, activate, false)
}

func (c *BrowserController) page(ctx context.Context, tabID string, activate, bringToFront bool) (*PageState, string, error) {
	if _, err := c.Connect(ctx); err != nil {
		return nil, "", err
	}
	c.mu.Lock()
	discoveryActive := c.targetDiscoveryActive && c.client != nil && c.client.IsConnected()
	id := tabID
	if id == "" {
		id = c.selected
	}
	_, exists := c.tabInfo[id]
	hasLive := len(c.tabOrder) > 0
	c.mu.Unlock()

	if discoveryActive && id != "" && exists {
		return c.pageFromSynced(ctx, id, activate, hasLive, bringToFront)
	}

	live, err := c.SyncPages(ctx)
	if err != nil {
		return nil, "", err
	}
	return c.pageFromSynced(ctx, tabID, activate, len(live) > 0, bringToFront)
}

// PageFromSynced resolves and lazily attaches to the requested tab using the
// already-synced tab list without repeating Target.getTargets.
func (c *BrowserController) PageFromSynced(ctx context.Context, tabID string, activate bool) (*PageState, string, error) {
	c.mu.Lock()
	hasLive := len(c.tabOrder) > 0
	c.mu.Unlock()
	return c.pageFromSynced(ctx, tabID, activate, hasLive, false)
}

func (c *BrowserController) pageFromSynced(ctx context.Context, tabID string, activate, hasLive, bringToFront bool) (*PageState, string, error) {
	c.mu.Lock()
	id := tabID
	if id == "" {
		id = c.selected
	}
	info, exists := c.tabInfo[id]
	ps := c.pages[id]
	cl := c.client
	var tabs []TabSummary
	if (id == "" || !exists) && hasLive {
		tabs = c.tabsFromStateLocked()
	}
	c.mu.Unlock()

	if id == "" || !exists {
		if len(tabs) > 0 {
			return nil, "", errs.New(
				"TAB_SELECTION_REQUIRED",
				"Select a tab explicitly before controlling it.",
				"Call browser_tabs, then browser_select_tab with a tab_id. You can also pass tab_id to a tool.",
				map[string]any{"tabs": tabs},
			)
		}
		return nil, "", errs.New(
			"NO_TABS",
			"Chrome has no open web page targets.",
			"Open a tab in Chrome or call browser_new_tab.",
			map[string]any{"tabs": []TabSummary{}},
		)
	}

	if ps == nil {
		attached, err := c.attachPage(ctx, cl, id, info, bringToFront)
		if err != nil {
			return nil, "", err
		}
		return attached, id, nil
	}

	if activate {
		if cl == nil {
			return nil, "", errs.New("CDP_UNAVAILABLE", "Not connected to Chrome.", "Call browser_status to reconnect.", nil)
		}
		actx, cancel := context.WithTimeout(ctx, time.Duration(c.Config.ActionTimeout)*time.Millisecond)
		var activateErr error
		if bringToFront {
			var wg sync.WaitGroup
			wg.Add(2)
			go func() {
				defer wg.Done()
				activateErr = cl.Call(actx, "", "Target.activateTarget", map[string]any{"targetId": info.TargetID}, nil)
			}()
			go func() {
				defer wg.Done()
				_ = cl.Call(actx, ps.SessionID, "Page.bringToFront", nil, nil)
			}()
			wg.Wait()
		} else {
			activateErr = cl.Call(actx, "", "Target.activateTarget", map[string]any{"targetId": info.TargetID}, nil)
		}
		cancel()
		if activateErr != nil {
			if errors.Is(activateErr, context.DeadlineExceeded) {
				return nil, "", errs.New("SESSION_TIMEOUT", "The selected tab did not respond before the deadline.", "Keep Chrome foregrounded and the screen unlocked, then reconnect and select the intended tab. Other tabs have not been closed.", map[string]any{"tab_id": id})
			}
			return nil, "", activateErr
		}
		if err := c.assertActive(); err != nil {
			return nil, "", err
		}
	} else if bringToFront && cl != nil {
		_ = cl.Call(ctx, ps.SessionID, "Page.bringToFront", nil, nil)
	}

	return ps, id, nil
}

func (c *BrowserController) attachPage(ctx context.Context, cl *cdp.Client, tabID string, info TargetInfo, bringToFront bool) (*PageState, error) {
	if cl == nil {
		c.mu.Lock()
		cl = c.client
		c.mu.Unlock()
	}
	if cl == nil {
		return nil, errs.New("CDP_UNAVAILABLE", "Not connected to Chrome.", "Call browser_status to reconnect.", nil)
	}

	actx, cancel := context.WithTimeout(ctx, time.Duration(c.Config.ActionTimeout)*time.Millisecond)
	defer cancel()

	// Stage 1: activate and attach concurrently.
	var (
		activateErr error
		attachErr   error
		attachRes   struct {
			SessionID string `json:"sessionId"`
		}
		stage1WG sync.WaitGroup
	)
	stage1WG.Add(2)
	go func() {
		defer stage1WG.Done()
		activateErr = cl.Call(actx, "", "Target.activateTarget", map[string]any{"targetId": info.TargetID}, nil)
	}()
	go func() {
		defer stage1WG.Done()
		attachErr = cl.Call(actx, "", "Target.attachToTarget", map[string]any{
			"targetId": info.TargetID,
			"flatten":  true,
		}, &attachRes)
	}()
	stage1WG.Wait()

	if activateErr != nil {
		if errors.Is(activateErr, context.DeadlineExceeded) {
			return nil, errs.New("SESSION_TIMEOUT", "The selected tab did not respond before the deadline.", "Keep Chrome foregrounded and the screen unlocked, then reconnect and select the intended tab. Other tabs have not been closed.", map[string]any{"tab_id": tabID})
		}
		return nil, activateErr
	}
	if err := c.assertActive(); err != nil {
		return nil, err
	}
	if attachErr != nil {
		if errors.Is(attachErr, context.DeadlineExceeded) {
			return nil, errs.New("SESSION_TIMEOUT", "The selected tab did not initialize before the deadline.", "Keep Chrome foregrounded and the screen unlocked, then reconnect and select the intended tab. Other tabs have not been closed.", map[string]any{"tab_id": tabID})
		}
		return nil, attachErr
	}

	ps := &PageState{
		TabID:            tabID,
		TargetID:         info.TargetID,
		SessionID:        attachRes.SessionID,
		frames:           make(map[string]*FrameInfo),
		frameContexts:    make(map[string]int),
		isolatedContexts: make(map[string]int),
		url:              info.URL,
		title:            info.Title,
	}

	c.subscribePageEvents(cl, ps)

	// Stage 2: enable Page domain, fetch frame tree, and optionally bring tab to front concurrently.
	var (
		enableErr error
		treeErr   error
		treeRes   struct {
			FrameTree frameTreeNode `json:"frameTree"`
		}
		stage2WG sync.WaitGroup
	)
	stage2WG.Add(2)
	go func() {
		defer stage2WG.Done()
		enableErr = cl.Call(actx, ps.SessionID, "Page.enable", nil, nil)
	}()
	go func() {
		defer stage2WG.Done()
		treeErr = cl.Call(actx, ps.SessionID, "Page.getFrameTree", nil, &treeRes)
	}()
	if bringToFront {
		stage2WG.Add(1)
		go func() {
			defer stage2WG.Done()
			_ = cl.Call(actx, ps.SessionID, "Page.bringToFront", nil, nil)
		}()
	}
	stage2WG.Wait()

	if enableErr != nil {
		ps.close()
		return nil, enableErr
	}

	if treeErr == nil {
		ps.mu.Lock()
		ps.mainFrameID = treeRes.FrameTree.Frame.ID
		seenOrder := make(map[string]bool, len(ps.frameOrder))
		for _, existingID := range ps.frameOrder {
			seenOrder[existingID] = true
		}
		var walk func(node frameTreeNode)
		walk = func(node frameTreeNode) {
			f := &FrameInfo{
				ID:       node.Frame.ID,
				ParentID: node.Frame.ParentID,
				URL:      node.Frame.URL,
				Name:     node.Frame.Name,
			}
			ps.frames[f.ID] = f
			if !seenOrder[f.ID] {
				ps.frameOrder = append(ps.frameOrder, f.ID)
				seenOrder[f.ID] = true
			}
			for _, child := range node.ChildFrames {
				walk(child)
			}
		}
		walk(treeRes.FrameTree)
		if mf := ps.frames[ps.mainFrameID]; mf != nil && mf.URL != "" {
			ps.url = mf.URL
		}
		ps.mu.Unlock()
	}

	c.mu.Lock()
	c.pages[tabID] = ps
	c.mu.Unlock()
	return ps, nil
}

type frameTreeNode struct {
	Frame struct {
		ID       string `json:"id"`
		ParentID string `json:"parentId"`
		URL      string `json:"url"`
		Name     string `json:"name"`
	} `json:"frame"`
	ChildFrames []frameTreeNode `json:"childFrames"`
}

func (c *BrowserController) subscribePageEvents(cl *cdp.Client, ps *PageState) {
	sid := ps.SessionID

	ps.unsubs = append(ps.unsubs,
		cl.Subscribe(sid, "Runtime.executionContextCreated", func(ev cdp.Event) {
			var p struct {
				Context struct {
					ID      int `json:"id"`
					AuxData struct {
						IsDefault bool   `json:"isDefault"`
						FrameID   string `json:"frameId"`
					} `json:"auxData"`
				} `json:"context"`
			}
			if err := json.Unmarshal(ev.Params, &p); err == nil && p.Context.AuxData.IsDefault && p.Context.AuxData.FrameID != "" {
				ps.mu.Lock()
				ps.frameContexts[p.Context.AuxData.FrameID] = p.Context.ID
				ps.mu.Unlock()
			}
		}),
		cl.Subscribe(sid, "Runtime.executionContextDestroyed", func(ev cdp.Event) {
			var p struct {
				ExecutionContextID int `json:"executionContextId"`
			}
			if err := json.Unmarshal(ev.Params, &p); err == nil {
				ps.mu.Lock()
				for fid, cid := range ps.frameContexts {
					if cid == p.ExecutionContextID {
						delete(ps.frameContexts, fid)
					}
				}
				for fid, cid := range ps.isolatedContexts {
					if cid == p.ExecutionContextID {
						delete(ps.isolatedContexts, fid)
					}
				}
				ps.mu.Unlock()
			}
		}),
		cl.Subscribe(sid, "Runtime.executionContextsCleared", func(ev cdp.Event) {
			ps.mu.Lock()
			ps.frameContexts = make(map[string]int)
			ps.isolatedContexts = make(map[string]int)
			ps.mu.Unlock()
		}),
		cl.Subscribe(sid, "Page.frameAttached", func(ev cdp.Event) {
			var p struct {
				FrameID       string `json:"frameId"`
				ParentFrameID string `json:"parentFrameId"`
			}
			if err := json.Unmarshal(ev.Params, &p); err == nil && p.FrameID != "" {
				ps.mu.Lock()
				if _, ok := ps.frames[p.FrameID]; !ok {
					ps.frames[p.FrameID] = &FrameInfo{ID: p.FrameID, ParentID: p.ParentFrameID}
					ps.frameOrder = append(ps.frameOrder, p.FrameID)
				}
				ps.mu.Unlock()
			}
		}),
		cl.Subscribe(sid, "Page.frameNavigated", func(ev cdp.Event) {
			var p struct {
				Frame struct {
					ID       string `json:"id"`
					ParentID string `json:"parentId"`
					URL      string `json:"url"`
					Name     string `json:"name"`
				} `json:"frame"`
			}
			if err := json.Unmarshal(ev.Params, &p); err == nil && p.Frame.ID != "" {
				ps.mu.Lock()
				f := &FrameInfo{
					ID:       p.Frame.ID,
					ParentID: p.Frame.ParentID,
					URL:      p.Frame.URL,
					Name:     p.Frame.Name,
				}
				if _, exists := ps.frames[f.ID]; !exists {
					ps.frameOrder = append(ps.frameOrder, f.ID)
				}
				ps.frames[f.ID] = f
				delete(ps.frameContexts, f.ID)
				delete(ps.isolatedContexts, f.ID)
				if p.Frame.ParentID == "" {
					ps.mainFrameID = f.ID
					ps.url = f.URL
					ps.crashed = false
				}
				var listeners []func(string)
				if len(ps.navListeners) > 0 {
					listeners = make([]func(string), 0, len(ps.navListeners))
					for _, fn := range ps.navListeners {
						if fn != nil {
							listeners = append(listeners, fn)
						}
					}
				}
				ps.mu.Unlock()
				for _, fn := range listeners {
					fn(f.ID)
				}
			}
		}),
		cl.Subscribe(sid, "Page.frameDetached", func(ev cdp.Event) {
			var p struct {
				FrameID string `json:"frameId"`
			}
			if err := json.Unmarshal(ev.Params, &p); err == nil && p.FrameID != "" {
				ps.mu.Lock()
				delete(ps.frames, p.FrameID)
				delete(ps.frameContexts, p.FrameID)
				delete(ps.isolatedContexts, p.FrameID)
				ps.mu.Unlock()
			}
		}),
		cl.Subscribe(sid, "Page.javascriptDialogOpening", func(ev cdp.Event) {
			var p struct {
				Type          string `json:"type"`
				Message       string `json:"message"`
				DefaultPrompt string `json:"defaultPrompt"`
			}
			if err := json.Unmarshal(ev.Params, &p); err == nil {
				ps.mu.Lock()
				ps.dialog = &DialogInfo{
					Type:         p.Type,
					Message:      p.Message,
					DefaultValue: p.DefaultPrompt,
				}
				ch := ps.dialogCh
				ps.dialogCh = nil
				ps.mu.Unlock()
				if ch != nil {
					close(ch)
				}
			}
		}),
		cl.Subscribe(sid, "Page.javascriptDialogClosed", func(ev cdp.Event) {
			ps.mu.Lock()
			ps.dialog = nil
			ps.mu.Unlock()
		}),
		cl.Subscribe(sid, "Page.fileChooserOpened", func(ev cdp.Event) {
			var p struct {
				FrameID       string `json:"frameId"`
				BackendNodeID int    `json:"backendNodeId"`
				Mode          string `json:"mode"`
			}
			if err := json.Unmarshal(ev.Params, &p); err == nil {
				ps.mu.Lock()
				ps.fileChooser = &FileChooserInfo{
					FrameID:       p.FrameID,
					BackendNodeID: p.BackendNodeID,
					Multiple:      p.Mode == "selectMultiple",
				}
				ps.mu.Unlock()
			}
		}),
		cl.Subscribe(sid, "Fetch.requestPaused", func(ev cdp.Event) {
			go c.handleFetchPaused(cl, ps, ev)
		}),
		cl.Subscribe(sid, "Inspector.targetCrashed", func(ev cdp.Event) {
			ps.mu.Lock()
			ps.crashed = true
			ps.fileChooserInterceptEnabled = false
			ps.frameContexts = make(map[string]int)
			ps.isolatedContexts = make(map[string]int)
			ps.mu.Unlock()
		}),
	)
}

// SelectTab activates and selects a specific tab, returning its fresh snapshot.
func (c *BrowserController) SelectTab(ctx context.Context, tabID string) (map[string]any, error) {
	ps, id, err := c.page(ctx, tabID, true, true)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	c.selected = id
	c.mu.Unlock()

	return c.SnapshotForPage(ctx, ps, id, SnapshotOptions{TabID: id})
}

// NewTab opens a new tab at url, activates it, and returns its snapshot.
func (c *BrowserController) NewTab(ctx context.Context, targetURL string) (map[string]any, error) {
	if targetURL == "" {
		targetURL = "about:blank"
	}
	cl, err := c.Connect(ctx)
	if err != nil {
		return nil, err
	}
	if err := c.NoteInput("new_tab", ""); err != nil {
		return nil, err
	}
	var createRes struct {
		TargetID string `json:"targetId"`
	}
	if err := cl.Call(ctx, "", "Target.createTarget", map[string]any{"url": targetURL}, &createRes); err != nil {
		return nil, err
	}
	c.SetOutcomeExecuted()

	deadline := time.Now().Add(time.Duration(c.Config.ActionTimeout) * time.Millisecond)
	var tabID string
	for time.Now().Before(deadline) {
		if c.isTargetDiscoveryActive() {
			c.mu.Lock()
			tabID = c.targetTabs[createRes.TargetID]
			var waitCh chan struct{}
			if tabID == "" && c.targetDiscoveryActive && c.client != nil && c.client.IsConnected() {
				waitCh = make(chan struct{})
				c.targetWaiters[createRes.TargetID] = append(c.targetWaiters[createRes.TargetID], waitCh)
			}
			c.mu.Unlock()
			if tabID != "" {
				break
			}
			if waitCh != nil {
				waitDur := 500 * time.Millisecond
				if rem := time.Until(deadline); rem < waitDur {
					waitDur = rem
				}
				if waitDur > 0 {
					timer := time.NewTimer(waitDur)
					select {
					case <-waitCh:
						timer.Stop()
						c.mu.Lock()
						tabID = c.targetTabs[createRes.TargetID]
						c.mu.Unlock()
						if tabID == "" {
							if err := c.assertActive(); err != nil {
								return nil, err
							}
						}
					case <-ctx.Done():
						timer.Stop()
						c.unregisterTargetWaiter(createRes.TargetID, waitCh)
						return nil, ctx.Err()
					case <-timer.C:
						c.unregisterTargetWaiter(createRes.TargetID, waitCh)
					}
				} else {
					c.unregisterTargetWaiter(createRes.TargetID, waitCh)
				}
				if tabID != "" {
					break
				}
			}
		}
		if _, err := c.SyncPages(ctx); err != nil {
			return nil, err
		}
		c.mu.Lock()
		tabID = c.targetTabs[createRes.TargetID]
		c.mu.Unlock()
		if tabID != "" {
			break
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
	if tabID == "" {
		return nil, errs.New(
			"SESSION_TIMEOUT",
			"Chrome created a tab, but did not expose its page before the deadline.",
			"Call browser_status and inspect the tab list before trying again. Keep Chrome foregrounded and the screen unlocked.",
			map[string]any{"target_id": createRes.TargetID},
		)
	}
	c.mu.Lock()
	c.selected = tabID
	c.Outcome["tab_id"] = tabID
	c.Outcome["executed"] = true
	hasLive := len(c.tabOrder) > 0
	c.mu.Unlock()

	ps, id, err := c.pageFromSynced(ctx, tabID, true, hasLive, true)
	if err != nil {
		return nil, err
	}
	if targetURL != "about:blank" {
		_ = c.waitForDocumentReady(ctx, ps, time.Duration(c.Config.ActionTimeout)*time.Millisecond)
	}
	return c.SnapshotForPage(ctx, ps, id, SnapshotOptions{TabID: id})
}

// CloseTab closes only the specified tab and returns remaining tabs.
func (c *BrowserController) CloseTab(ctx context.Context, tabID string) (map[string]any, error) {
	ps, id, err := c.Page(ctx, tabID, false)
	if err != nil {
		return nil, err
	}
	c.ClearRefs()
	if err := c.NoteInput("close_tab", id); err != nil {
		return nil, err
	}
	c.mu.Lock()
	cl := c.client
	c.mu.Unlock()
	if err := cl.Call(ctx, "", "Target.closeTarget", map[string]any{"targetId": ps.TargetID}, nil); err != nil {
		return nil, err
	}
	c.SetOutcomeExecuted()
	time.Sleep(50 * time.Millisecond)
	tabs, err := c.Tabs(ctx)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"closed_tab_id": id,
		"tabs":          tabs,
	}, nil
}

// HandleDialog accepts or dismisses a pending JavaScript dialog and returns a fresh snapshot.
func (c *BrowserController) HandleDialog(ctx context.Context, tabID string, accept bool, promptText *string) (map[string]any, error) {
	ps, id, err := c.Page(ctx, tabID, false)
	if err != nil {
		return nil, err
	}
	dlg := ps.getDialog()
	if dlg == nil {
		return nil, errs.New("NO_DIALOG", "There is no pending JavaScript dialog in this tab.", "Call browser_snapshot to inspect the page.", nil)
	}
	if err := c.NoteInput("handle_dialog", id); err != nil {
		return nil, err
	}
	c.mu.Lock()
	cl := c.client
	c.mu.Unlock()

	params := map[string]any{"accept": accept}
	if promptText != nil {
		params["promptText"] = *promptText
	}
	if err := cl.Call(ctx, ps.SessionID, "Page.handleJavaScriptDialog", params, nil); err != nil {
		return nil, err
	}
	ps.mu.Lock()
	ps.dialog = nil
	ps.mu.Unlock()
	c.SetOutcomeExecuted()

	time.Sleep(250 * time.Millisecond)
	snap, err := c.snapshotPage(ctx, ps, id, SnapshotOptions{TabID: id})
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"accepted": accept,
		"snapshot": snap,
	}, nil
}

// ResolveRef resolves a snapshot element ref to a live CDP RemoteObject objectId + frameID.
func (c *BrowserController) ResolveRef(ctx context.Context, ref string, ps *PageState) (objectID string, frameID string, err error) {
	c.mu.Lock()
	entry, ok := c.refs[ref]
	c.mu.Unlock()
	if !ok || entry.TabID != ps.TabID || entry.SessionID != ps.SessionID {
		return "", "", errs.New("STALE_REF", "The element reference is outdated or belongs to another tab.", "Call browser_snapshot on the intended tab and use a ref from that result.", nil)
	}
	expr := fmt.Sprintf("(%s)(%d)", dom.ResolveNodeJS, entry.Index)
	_, objID, err := c.evalWithContext(ctx, ps, entry.ContextID, expr, false, false, "chrome-control-target")
	if err != nil || objID == "" {
		return "", "", errs.New("STALE_REF", "The element was removed or the page navigated.", "Call browser_snapshot and choose a fresh reference.", nil)
	}
	return objID, entry.FrameID, nil
}

// ResolveFrame resolves an optional snapshot frame_id ("frame_0", "frame_1", ...) to a FrameInfo and index.
func (c *BrowserController) ResolveFrame(ps *PageState, frameID string) (FrameInfo, int, error) {
	if frameID == "" {
		if f, ok := ps.frameByIndex(0); ok {
			return f, 0, nil
		}
		return FrameInfo{ID: ps.mainFrameID, URL: ps.currentURL()}, 0, nil
	}
	if !strings.HasPrefix(frameID, "frame_") {
		return FrameInfo{}, 0, errs.New("FRAME_UNAVAILABLE", fmt.Sprintf("Frame %s is not available.", frameID), "Call browser_snapshot without frame_id to list current frames.", map[string]any{"frame_id": frameID})
	}
	idx, err := strconv.Atoi(strings.TrimPrefix(frameID, "frame_"))
	if err != nil {
		return FrameInfo{}, 0, errs.New("FRAME_UNAVAILABLE", fmt.Sprintf("Frame %s is not available.", frameID), "Call browser_snapshot without frame_id to list current frames.", map[string]any{"frame_id": frameID})
	}
	f, ok := ps.frameByIndex(idx)
	if !ok {
		return FrameInfo{}, 0, errs.New("FRAME_UNAVAILABLE", fmt.Sprintf("Frame %s is not available.", frameID), "Call browser_snapshot without frame_id to list current frames.", map[string]any{"frame_id": frameID})
	}
	return f, idx, nil
}

// ResolveSelector resolves a CSS selector inside the specified frame (or main frame) to a live RemoteObject objectId.
func (c *BrowserController) ResolveSelector(ctx context.Context, ps *PageState, frameID, selector string) (objectID string, cdpFrameID string, err error) {
	frame, idx, err := c.ResolveFrame(ps, frameID)
	if err != nil {
		return "", "", err
	}
	selJSON, err := json.Marshal(selector)
	if err != nil {
		return "", "", err
	}
	expr := "(" + dom.QuerySelectorJS + ")(" + string(selJSON) + ")"
	_, objID, err := c.evalInFrame(ctx, ps, frame.ID, expr, false, false, "chrome-control-target")
	if err != nil {
		if strings.Contains(err.Error(), "INVALID_SELECTOR:") {
			return "", "", errs.New("INVALID_SELECTOR", fmt.Sprintf("Invalid CSS selector %q.", selector), "Provide a valid CSS selector.", map[string]any{"selector": selector})
		}
		return "", "", err
	}
	if objID == "" {
		frameLabel := frameID
		if frameLabel == "" {
			frameLabel = fmt.Sprintf("frame_%d", idx)
		}
		return "", "", errs.New("ELEMENT_NOT_FOUND", fmt.Sprintf("No element matched selector %q.", selector), "Verify the CSS selector and frame_id, or call browser_snapshot to inspect available elements.", map[string]any{
			"selector": selector,
			"frame_id": frameLabel,
		})
	}
	return objID, frame.ID, nil
}

func (c *BrowserController) releaseObject(sessionID, objectID string) {
	if objectID == "" {
		return
	}
	c.mu.Lock()
	cl := c.client
	c.mu.Unlock()
	if cl == nil || !cl.IsConnected() {
		return
	}
	go func() {
		rctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		defer cancel()
		_ = cl.Call(rctx, sessionID, "Runtime.releaseObject", map[string]any{"objectId": objectID}, nil)
	}()
}

// ensureRuntimeEnabled lazily enables the Runtime CDP domain for this page session.
// Kept lazy because eager Runtime.enable causes Chrome to serialize console.* arguments
// (triggering anti-DevTools scripts that redirect pages to about:blank).
func (c *BrowserController) ensureRuntimeEnabled(ctx context.Context, ps *PageState) error {
	ps.mu.Lock()
	if ps.runtimeEnabled {
		ps.mu.Unlock()
		return nil
	}
	ps.mu.Unlock()

	c.mu.Lock()
	cl := c.client
	c.mu.Unlock()
	if cl == nil {
		return errs.New("NOT_CONNECTED", "Not connected to Chrome.", "Call browser_status or browser_tabs first.", nil)
	}
	if err := cl.Call(ctx, ps.SessionID, "Runtime.enable", nil, nil); err != nil {
		return err
	}
	ps.mu.Lock()
	ps.runtimeEnabled = true
	ps.mu.Unlock()
	return nil
}

// EnsureRuntimeEnabledForPage lazily enables Runtime events on an already-resolved page without repeating Target.getTargets.
func (c *BrowserController) EnsureRuntimeEnabledForPage(ctx context.Context, ps *PageState) error {
	return c.ensureRuntimeEnabled(ctx, ps)
}

// ensureDOMEnabled lazily enables the DOM CDP domain only when DOM.* methods are needed.
func (c *BrowserController) ensureDOMEnabled(ctx context.Context, ps *PageState) error {
	ps.mu.Lock()
	if ps.domEnabled {
		ps.mu.Unlock()
		return nil
	}
	ps.mu.Unlock()

	c.mu.Lock()
	cl := c.client
	c.mu.Unlock()
	if cl == nil {
		return errs.New("NOT_CONNECTED", "Not connected to Chrome.", "Call browser_status or browser_tabs first.", nil)
	}
	if err := cl.Call(ctx, ps.SessionID, "DOM.enable", nil, nil); err != nil {
		return err
	}
	ps.mu.Lock()
	ps.domEnabled = true
	ps.mu.Unlock()
	return nil
}

// ensureAccessibilityEnabled lazily enables the Accessibility CDP domain once per attached page session.
func (c *BrowserController) ensureAccessibilityEnabled(ctx context.Context, ps *PageState) error {
	ps.mu.Lock()
	if ps.accessibilityEnabled {
		ps.mu.Unlock()
		return nil
	}
	ps.mu.Unlock()

	c.mu.Lock()
	cl := c.client
	c.mu.Unlock()
	if cl == nil {
		return errs.New("NOT_CONNECTED", "Not connected to Chrome.", "Call browser_status or browser_tabs first.", nil)
	}
	if err := cl.Call(ctx, ps.SessionID, "Accessibility.enable", nil, nil); err != nil {
		return err
	}
	ps.mu.Lock()
	ps.accessibilityEnabled = true
	ps.mu.Unlock()
	return nil
}

// ensureFileChooserInterceptEnabled lazily enables file chooser dialog interception once per attached page session.
func (c *BrowserController) ensureFileChooserInterceptEnabled(ctx context.Context, ps *PageState) error {
	ps.mu.Lock()
	if ps.fileChooserInterceptEnabled {
		ps.mu.Unlock()
		return nil
	}
	ps.mu.Unlock()

	c.mu.Lock()
	cl := c.client
	c.mu.Unlock()
	if cl == nil {
		return errs.New("NOT_CONNECTED", "Not connected to Chrome.", "Call browser_status or browser_tabs first.", nil)
	}
	if err := cl.Call(ctx, ps.SessionID, "Page.setInterceptFileChooserDialog", map[string]any{"enabled": true}, nil); err != nil {
		return err
	}
	ps.mu.Lock()
	ps.fileChooserInterceptEnabled = true
	ps.mu.Unlock()
	return nil
}

// ensureIsolatedWorld returns (or creates) an isolated JS execution context for frameID
// via Page.createIsolatedWorld, avoiding Runtime.enable and keeping helper globals out of
// the page's main JS world.
func (c *BrowserController) ensureIsolatedWorld(ctx context.Context, ps *PageState, frameID string) (int, error) {
	if frameID == "" {
		ps.mu.Lock()
		frameID = ps.mainFrameID
		ps.mu.Unlock()
	}
	if frameID == "" {
		return 0, nil
	}
	if ctxID := ps.isolatedContextIDForFrame(frameID); ctxID > 0 {
		return ctxID, nil
	}

	c.mu.Lock()
	cl := c.client
	c.mu.Unlock()
	if cl == nil {
		return 0, errs.New("NOT_CONNECTED", "Not connected to Chrome.", "Call browser_status or browser_tabs first.", nil)
	}
	var res struct {
		ExecutionContextID int `json:"executionContextId"`
	}
	if err := cl.Call(ctx, ps.SessionID, "Page.createIsolatedWorld", map[string]any{
		"frameId":             frameID,
		"worldName":           "chrome-control",
		"grantUniveralAccess": false,
	}, &res); err != nil {
		return 0, err
	}
	if res.ExecutionContextID > 0 {
		ps.mu.Lock()
		ps.isolatedContexts[frameID] = res.ExecutionContextID
		ps.mu.Unlock()
	}
	return res.ExecutionContextID, nil
}

// evalInFrame evaluates a JS expression in a frame's isolated execution context.
func (c *BrowserController) evalInFrame(ctx context.Context, ps *PageState, frameID, expression string, returnByValue, awaitPromise bool, objectGroup string) (json.RawMessage, string, error) {
	val, objID, _, err := c.evalInFrameContext(ctx, ps, frameID, expression, returnByValue, awaitPromise, objectGroup)
	return val, objID, err
}

func (c *BrowserController) evalInFrameContext(ctx context.Context, ps *PageState, frameID, expression string, returnByValue, awaitPromise bool, objectGroup string) (json.RawMessage, string, int, error) {
	if ps.isCrashed() {
		return nil, "", 0, targetCrashedError(ps.TabID)
	}
	ps.mu.Lock()
	mainID := ps.mainFrameID
	targetFrameID := frameID
	if targetFrameID == "" {
		targetFrameID = mainID
	}
	ps.mu.Unlock()

	for attempt := 0; attempt < 2; attempt++ {
		ctxID, err := c.ensureIsolatedWorld(ctx, ps, targetFrameID)
		if err != nil {
			// Fallback to main world only if isolated world creation is unsupported
			// for this target (e.g., non-standard frame or test mock).
			if targetFrameID == "" || targetFrameID == mainID {
				val, objID, evalErr := c.evalWithContext(ctx, ps, 0, expression, returnByValue, awaitPromise, objectGroup)
				return val, objID, 0, evalErr
			}
			if fallbackID := ps.contextIDForFrame(targetFrameID); fallbackID > 0 {
				val, objID, evalErr := c.evalWithContext(ctx, ps, fallbackID, expression, returnByValue, awaitPromise, objectGroup)
				return val, objID, fallbackID, evalErr
			}
			return nil, "", 0, fmt.Errorf("frame execution context not available for %s: %w", targetFrameID, err)
		}
		val, objID, err := c.evalWithContext(ctx, ps, ctxID, expression, returnByValue, awaitPromise, objectGroup)
		if err != nil && attempt == 0 && targetFrameID != "" && isContextDestroyedErr(err) {
			ps.mu.Lock()
			delete(ps.isolatedContexts, targetFrameID)
			ps.mu.Unlock()
			continue
		}
		return val, objID, ctxID, err
	}
	return nil, "", 0, fmt.Errorf("frame execution context not available for %s", targetFrameID)
}

// evalInMainWorld evaluates a JS expression in the page's default (main) JS world.
// Used by browser_evaluate so user scripts can access page globals (window.*).
// For the main frame, Runtime.evaluate is called without contextId so Runtime.enable is not needed.
// For subframes, if a main-world context is already known (e.g. Runtime.enable was explicitly
// activated for browser_console_messages), it is used; otherwise we evaluate in the frame's
// isolated world via Page.createIsolatedWorld without calling Runtime.enable (avoiding
// anti-DevTools scripts that detect Runtime.enable via console.* serialization and redirect
// the tab to about:blank).
func (c *BrowserController) evalInMainWorld(ctx context.Context, ps *PageState, frameID, expression string, returnByValue, awaitPromise bool, objectGroup string) (json.RawMessage, string, error) {
	if ps.isCrashed() {
		return nil, "", targetCrashedError(ps.TabID)
	}
	ps.mu.Lock()
	mainID := ps.mainFrameID
	ps.mu.Unlock()

	var ctxID int
	if frameID != "" && frameID != mainID {
		ctxID = ps.contextIDForFrame(frameID)
		if ctxID == 0 {
			// Fall back to isolated world for cross-frame evaluation so we never call
			// Runtime.enable implicitly on subframe browser_evaluate calls.
			return c.evalInFrame(ctx, ps, frameID, expression, returnByValue, awaitPromise, objectGroup)
		}
	}
	return c.evalWithContext(ctx, ps, ctxID, expression, returnByValue, awaitPromise, objectGroup)
}

func (c *BrowserController) evalWithContext(ctx context.Context, ps *PageState, ctxID int, expression string, returnByValue, awaitPromise bool, objectGroup string) (json.RawMessage, string, error) {
	c.mu.Lock()
	cl := c.client
	c.mu.Unlock()
	params := map[string]any{
		"expression":    expression,
		"returnByValue": returnByValue,
		"awaitPromise":  awaitPromise,
	}
	if objectGroup != "" {
		params["objectGroup"] = objectGroup
	}
	if ctxID > 0 {
		params["contextId"] = ctxID
	}

	var res struct {
		Result struct {
			Type        string          `json:"type"`
			Subtype     string          `json:"subtype"`
			Value       json.RawMessage `json:"value"`
			ObjectID    string          `json:"objectId"`
			Description string          `json:"description"`
		} `json:"result"`
		ExceptionDetails *struct {
			Text      string `json:"text"`
			Exception *struct {
				Description string `json:"description"`
			} `json:"exception"`
		} `json:"exceptionDetails"`
	}
	if err := cl.Call(ctx, ps.SessionID, "Runtime.evaluate", params, &res); err != nil {
		return nil, "", err
	}
	if res.ExceptionDetails != nil {
		msg := res.ExceptionDetails.Text
		if res.ExceptionDetails.Exception != nil && res.ExceptionDetails.Exception.Description != "" {
			msg = res.ExceptionDetails.Exception.Description
		}
		return nil, "", errors.New(msg)
	}
	return res.Result.Value, res.Result.ObjectID, nil
}

// callOnObject invokes a JS function on a retained CDP RemoteObject.
func (c *BrowserController) callOnObject(ctx context.Context, sessionID, objectID, fnDecl string, args []any, returnByValue, awaitPromise bool, objectGroup string) (json.RawMessage, string, error) {
	c.mu.Lock()
	cl := c.client
	c.mu.Unlock()
	cdpArgs := make([]map[string]any, 0, len(args))
	for _, a := range args {
		cdpArgs = append(cdpArgs, map[string]any{"value": a})
	}
	params := map[string]any{
		"objectId":            objectID,
		"functionDeclaration": fnDecl,
		"arguments":           cdpArgs,
		"returnByValue":       returnByValue,
		"awaitPromise":        awaitPromise,
	}
	if objectGroup != "" {
		params["objectGroup"] = objectGroup
	}
	var res struct {
		Result struct {
			Type     string          `json:"type"`
			Subtype  string          `json:"subtype"`
			Value    json.RawMessage `json:"value"`
			ObjectID string          `json:"objectId"`
		} `json:"result"`
		ExceptionDetails *struct {
			Text      string `json:"text"`
			Exception *struct {
				Description string `json:"description"`
			} `json:"exception"`
		} `json:"exceptionDetails"`
	}
	if err := cl.Call(ctx, sessionID, "Runtime.callFunctionOn", params, &res); err != nil {
		return nil, "", err
	}
	if res.ExceptionDetails != nil {
		msg := res.ExceptionDetails.Text
		if res.ExceptionDetails.Exception != nil && res.ExceptionDetails.Exception.Description != "" {
			msg = res.ExceptionDetails.Exception.Description
		}
		return nil, "", errors.New(msg)
	}
	return res.Result.Value, res.Result.ObjectID, nil
}

var documentReadyFallbackInterval = 1000 * time.Millisecond

func isReadyStateSatisfied(targetState, readyState string) bool {
	if targetState == "load" {
		return readyState == "complete"
	}
	return readyState == "interactive" || readyState == "complete"
}

func (c *BrowserController) checkDocumentReadyState(ctx context.Context, ps *PageState, targetState string, evalTimeout time.Duration) bool {
	if ps.isCrashed() || evalTimeout <= 0 {
		return false
	}
	tctx, cancel := context.WithTimeout(ctx, evalTimeout)
	raw, _, err := c.evalWithContext(tctx, ps, 0, `document.readyState`, true, false, "")
	cancel()
	if err != nil {
		return false
	}
	var state string
	return json.Unmarshal(raw, &state) == nil && isReadyStateSatisfied(targetState, state)
}

func (c *BrowserController) waitForDocumentLoadState(ctx context.Context, ps *PageState, state string, timeout time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if timeout <= 0 {
		return nil
	}
	c.mu.Lock()
	cl := c.client
	c.mu.Unlock()
	if cl == nil {
		return nil
	}

	readyCh := make(chan struct{}, 1)
	notify := func(cdp.Event) {
		select {
		case readyCh <- struct{}{}:
		default:
		}
	}

	// Register temporary CDP listeners before checking document.readyState so
	// lifecycle events firing during the initial check cannot be missed.
	unsubLoad := cl.Subscribe(ps.SessionID, "Page.loadEventFired", notify)
	defer unsubLoad()
	if state != "load" {
		unsubDOM := cl.Subscribe(ps.SessionID, "Page.domContentEventFired", notify)
		defer unsubDOM()
	}

	deadline := time.Now().Add(timeout)
	remaining := time.Until(deadline)
	if remaining <= 0 {
		return nil
	}

	if c.checkDocumentReadyState(ctx, ps, state, min(1000*time.Millisecond, remaining)) {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	remaining = time.Until(deadline)
	if remaining <= 0 {
		return nil
	}

	timer := time.NewTimer(remaining)
	defer timer.Stop()

	fallbackInterval := documentReadyFallbackInterval
	if fallbackInterval <= 0 {
		fallbackInterval = 1000 * time.Millisecond
	}
	fallbackTicker := time.NewTicker(fallbackInterval)
	defer fallbackTicker.Stop()

	for {
		select {
		case <-readyCh:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
			return nil
		case <-fallbackTicker.C:
			rem := time.Until(deadline)
			if rem <= 0 {
				return nil
			}
			if c.checkDocumentReadyState(ctx, ps, state, min(1000*time.Millisecond, rem)) {
				return nil
			}
			if err := ctx.Err(); err != nil {
				return err
			}
		}
	}
}

func (c *BrowserController) waitForDocumentReady(ctx context.Context, ps *PageState, timeout time.Duration) error {
	return c.waitForDocumentLoadState(ctx, ps, "domcontentloaded", timeout)
}

func (c *BrowserController) untilDialog(ctx context.Context, ps *PageState, fn func() error) error {
	ps.mu.Lock()
	if ps.dialog != nil {
		ps.mu.Unlock()
		return nil
	}
	if ps.dialogCh == nil {
		ps.dialogCh = make(chan struct{})
	}
	ch := ps.dialogCh
	ps.mu.Unlock()

	errCh := make(chan error, 1)
	go func() {
		errCh <- fn()
	}()

	select {
	case err := <-errCh:
		return err
	case <-ch:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func isContextDestroyedErr(err error) bool {
	if err == nil {
		return false
	}
	s := strings.ToLower(err.Error())
	return strings.Contains(s, "context") || strings.Contains(s, "navigation") || strings.Contains(s, "detached")
}
