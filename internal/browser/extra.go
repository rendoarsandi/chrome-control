package browser

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/rendoarsandi/chrome-control/internal/cdp"
	"github.com/rendoarsandi/chrome-control/internal/dom"
	"github.com/rendoarsandi/chrome-control/internal/errs"
	"github.com/rendoarsandi/chrome-control/internal/events"
	"github.com/rendoarsandi/chrome-control/internal/flow"
	"github.com/rendoarsandi/chrome-control/internal/media"
	"github.com/rendoarsandi/chrome-control/internal/safepath"
)

func (c *BrowserController) allowedFileRoots() ([]string, bool) {
	if len(c.Config.AllowedDirs) > 0 {
		return c.Config.AllowedDirs, true
	}
	return []string{safepath.DefaultExportDir()}, false
}

func mapSafePathError(prefix, subject string, err error) error {
	switch {
	case errors.Is(err, safepath.ErrInvalidPath):
		return errs.New(prefix+"_PATH_INVALID", subject+" path must be an absolute local path.", "Provide an absolute path inside CHROME_ALLOWED_DIRS.", nil)
	case errors.Is(err, safepath.ErrOutsideRoot), errors.Is(err, safepath.ErrNoAllowedRoots):
		return errs.New(prefix+"_PATH_FORBIDDEN", subject+" path must stay inside allowed directories.", "Configure CHROME_ALLOWED_DIRS in the MCP server environment to include this directory.", nil)
	case errors.Is(err, safepath.ErrFileExists):
		return errs.New(prefix+"_FILE_EXISTS", subject+" destination file already exists.", "Choose a new filename inside CHROME_ALLOWED_DIRS or pass overwrite: true to replace an existing file.", nil)
	case errors.Is(err, safepath.ErrNotRegularFile):
		return errs.New(prefix+"_PATH_FORBIDDEN", subject+" path must reference a regular file inside allowed directories (not a directory or symlink).", "Provide a regular file path inside CHROME_ALLOWED_DIRS.", nil)
	default:
		return err
	}
}

var uploadMimeTypes = map[string]string{
	".jpg": "image/jpeg", ".jpeg": "image/jpeg", ".png": "image/png", ".gif": "image/gif",
	".webp": "image/webp", ".svg": "image/svg+xml", ".bmp": "image/bmp", ".ico": "image/x-icon",
	".pdf": "application/pdf", ".txt": "text/plain", ".md": "text/markdown", ".csv": "text/csv",
	".json": "application/json", ".xml": "application/xml", ".html": "text/html", ".htm": "text/html",
	".rtf": "application/rtf", ".zip": "application/zip", ".gz": "application/gzip", ".tar": "application/x-tar",
	".doc": "application/msword", ".docx": "application/vnd.openxmlformats-officedocument.wordprocessingml.document",
	".xls": "application/vnd.ms-excel", ".xlsx": "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet",
	".ppt": "application/vnd.ms-powerpoint", ".pptx": "application/vnd.openxmlformats-officedocument.presentationml.presentation",
	".mp3": "audio/mpeg", ".wav": "audio/wav", ".ogg": "audio/ogg", ".m4a": "audio/mp4",
	".mp4": "video/mp4", ".webm": "video/webm", ".mov": "video/quicktime",
}

// UploadOptions configures BrowserController.Upload.
type UploadOptions struct {
	TabID             string
	Ref               string
	Selector          string
	FrameID           string
	Paths             []string
	WaitFor           *WaitCondition
	IncludeSnapshot   bool
	IncludeScreenshot bool
}

func (c *BrowserController) resolveUploadChooser(ctx context.Context, ps *PageState) (string, error) {
	ps.mu.Lock()
	chooser := ps.fileChooser
	ps.mu.Unlock()
	if chooser == nil {
		return "", errs.New("FILE_INPUT_REQUIRED", "No file input reference, selector, or intercepted file chooser is available.", "Use a file_input ref from browser_snapshot, pass selector/frame_id, or click Browse files, then call browser_upload.", nil)
	}
	c.mu.Lock()
	cl := c.client
	c.mu.Unlock()
	if err := c.ensureDOMEnabled(ctx, ps); err != nil {
		return "", errs.New("FILE_INPUT_REQUIRED", "Failed to enable DOM inspection for the intercepted file input.", "Click Browse files again, pass selector/frame_id, or use a file_input ref from browser_snapshot.", nil)
	}
	var resolved struct {
		Object struct {
			ObjectID string `json:"objectId"`
		} `json:"object"`
	}
	if err := cl.Call(ctx, ps.SessionID, "DOM.resolveNode", map[string]any{
		"backendNodeId": chooser.BackendNodeID,
		"objectGroup":   "chrome-control-target",
	}, &resolved); err != nil || resolved.Object.ObjectID == "" {
		return "", errs.New("FILE_INPUT_REQUIRED", "The intercepted file input is no longer available.", "Click Browse files again, pass selector/frame_id, or use a file_input ref from browser_snapshot.", nil)
	}
	return resolved.Object.ObjectID, nil
}

func (c *BrowserController) performUpload(ctx context.Context, ps *PageState, id, targetObjID string, paths []string) ([]map[string]any, error) {
	rawCheck, _, err := c.callOnObject(ctx, ps.SessionID, targetObjID, `function() {
		return { file: this.tagName === 'INPUT' && this.type === 'file', multiple: Boolean(this.multiple), attached: Boolean(this.isConnected) };
	}`, nil, true, false, "")
	if err != nil {
		return nil, err
	}
	var chk struct {
		File     bool `json:"file"`
		Multiple bool `json:"multiple"`
		Attached bool `json:"attached"`
	}
	if err := json.Unmarshal(rawCheck, &chk); err != nil || !chk.File || !chk.Attached {
		return nil, errs.New("FILE_INPUT_REQUIRED", "The upload target is not a connected file input.", "Inspect a fresh snapshot and choose the correct file_input ref or CSS selector.", nil)
	}
	if len(paths) > 1 && !chk.Multiple {
		return nil, errs.New("FILE_COUNT_INVALID", "This input accepts only one file.", "Provide one file path for this upload control.", nil)
	}

	roots, _ := c.allowedFileRoots()
	var total int64
	payloadFiles := make([]map[string]any, 0, len(paths))
	metaFiles := make([]map[string]any, 0, len(paths))
	for _, p := range paths {
		data, resolved, err := safepath.ReadFile(p, roots, 20*1024*1024)
		if err != nil {
			if errors.Is(err, safepath.ErrInvalidPath) || errors.Is(err, safepath.ErrOutsideRoot) || errors.Is(err, safepath.ErrNoAllowedRoots) {
				return nil, mapSafePathError("UPLOAD", "Upload", err)
			}
			if errors.Is(err, safepath.ErrFileTooLarge) || errors.Is(err, safepath.ErrNotRegularFile) {
				return nil, errs.New("UPLOAD_FILE_LIMIT", "Uploads require regular files up to 20 MiB each and 50 MiB total.", "Choose smaller regular files inside CHROME_ALLOWED_DIRS and upload at most ten files per call.", nil)
			}
			return nil, errs.New("UPLOAD_FILE_UNAVAILABLE", "Cannot read local file: "+p, "Check the path and file permissions inside CHROME_ALLOWED_DIRS.", nil)
		}
		total += int64(len(data))
		if total > 50*1024*1024 {
			return nil, errs.New("UPLOAD_FILE_LIMIT", "Uploads require regular files up to 20 MiB each and 50 MiB total.", "Choose smaller files and upload at most ten files per call.", nil)
		}
		baseName := filepath.Base(resolved.FullPath)
		mime := uploadMimeTypes[strings.ToLower(filepath.Ext(baseName))]
		if mime == "" {
			mime = "application/octet-stream"
		}
		payloadFiles = append(payloadFiles, map[string]any{
			"name":     baseName,
			"mimeType": mime,
			"base64":   base64.StdEncoding.EncodeToString(data),
		})
		metaFiles = append(metaFiles, map[string]any{
			"name": baseName,
			"size": len(data),
		})
	}

	if err := c.NoteInput("upload", id); err != nil {
		return nil, err
	}
	rawRes, _, err := c.callOnObject(ctx, ps.SessionID, targetObjID, dom.UploadFilesJS, []any{payloadFiles}, true, false, "")
	if err != nil {
		return nil, err
	}
	var upRes struct {
		OK bool `json:"ok"`
	}
	if json.Unmarshal(rawRes, &upRes) != nil || !upRes.OK {
		return nil, errs.New("UPLOAD_FAILED", "Could not attach files to the input element.", "Inspect a fresh snapshot and retry.", nil)
	}
	c.SetOutcomeExecuted()
	ps.mu.Lock()
	ps.fileChooser = nil
	ps.mu.Unlock()
	return metaFiles, nil
}

// Upload attaches local host files to a file_input ref, CSS selector, or intercepted file chooser via DataTransfer.
func (c *BrowserController) Upload(ctx context.Context, opts UploadOptions) (map[string]any, error) {
	ps, id, err := c.Page(ctx, opts.TabID, false)
	if err != nil {
		return nil, err
	}
	if dlg := ps.getDialog(); dlg != nil {
		return nil, errs.New("DIALOG_OPEN", "A JavaScript dialog is blocking this tab.", "Call browser_handle_dialog.", map[string]any{"dialog": dlg})
	}

	var targetObjID string
	if opts.Ref != "" {
		targetObjID, _, err = c.ResolveRef(ctx, opts.Ref, ps)
		if err != nil {
			return nil, err
		}
	} else if opts.Selector != "" {
		targetObjID, _, err = c.ResolveSelector(ctx, ps, opts.FrameID, opts.Selector)
		if err != nil {
			return nil, err
		}
	} else {
		targetObjID, err = c.resolveUploadChooser(ctx, ps)
		if err != nil {
			return nil, err
		}
	}
	defer c.releaseObject(ps.SessionID, targetObjID)

	metaFiles, err := c.performUpload(ctx, ps, id, targetObjID, opts.Paths)
	if err != nil {
		return nil, err
	}
	c.ClearRefs()

	return c.Observe(ctx, ps, id, map[string]any{
		"action":   "upload",
		"executed": true,
		"files":    metaFiles,
	}, opts.WaitFor, false, opts.IncludeSnapshot, ObserveMeta{
		IncludeScreenshot: opts.IncludeScreenshot,
	})
}

// ScreenshotOptions configures BrowserController.Screenshot.
type ScreenshotOptions struct {
	TabID    string
	Ref      string
	Full     bool
	MaxDim   int
	Annotate bool
}

// Screenshot captures a JPEG viewport, full-page, or element crop screenshot with optional Set-of-Marks badges.
func (c *BrowserController) Screenshot(ctx context.Context, opts ScreenshotOptions) (dataBase64 string, meta map[string]any, err error) {
	ps, id, err := c.Page(ctx, opts.TabID, false)
	if err != nil {
		return "", nil, err
	}
	return c.screenshotForPage(ctx, ps, id, opts)
}

// ScreenshotFromSynced captures a screenshot using the already-synced tab list without repeating Target.getTargets.
func (c *BrowserController) ScreenshotFromSynced(ctx context.Context, opts ScreenshotOptions) (dataBase64 string, meta map[string]any, err error) {
	ps, id, err := c.PageFromSynced(ctx, opts.TabID, false)
	if err != nil {
		return "", nil, err
	}
	return c.screenshotForPage(ctx, ps, id, opts)
}

func (c *BrowserController) screenshotForPage(ctx context.Context, ps *PageState, id string, opts ScreenshotOptions) (dataBase64 string, meta map[string]any, err error) {
	if dlg := ps.getDialog(); dlg != nil {
		return "", nil, errs.New("DIALOG_OPEN", "A JavaScript dialog is open in this tab.", "Read browser_snapshot, then call browser_handle_dialog.", map[string]any{"dialog": dlg})
	}
	if opts.Ref != "" && opts.Full {
		return "", nil, errs.New("SCREENSHOT_SCOPE_INVALID", "Choose an element crop or a full page screenshot.", "Use ref for a crop, or full: true without ref.", nil)
	}

	var clip map[string]float64
	if opts.Ref != "" {
		targetObjID, targetFrameID, err := c.ResolveRef(ctx, opts.Ref, ps)
		if err != nil {
			return "", nil, err
		}
		defer c.releaseObject(ps.SessionID, targetObjID)
		rawBox, _, err := c.callOnObject(ctx, ps.SessionID, targetObjID, `function() {
			this.scrollIntoView({ block: 'center', inline: 'center', behavior: 'instant' });
			const b = this.getBoundingClientRect();
			return { x: b.x, y: b.y, width: b.width, height: b.height, vw: innerWidth, vh: innerHeight };
		}`, nil, true, false, "")
		if err != nil {
			return "", nil, err
		}
		var b struct {
			X      float64 `json:"x"`
			Y      float64 `json:"y"`
			Width  float64 `json:"width"`
			Height float64 `json:"height"`
			VW     float64 `json:"vw"`
			VH     float64 `json:"vh"`
		}
		if err := json.Unmarshal(rawBox, &b); err != nil {
			return "", nil, err
		}
		if targetFrameID != "" && targetFrameID != ps.mainFrameID {
			if ox, oy, oerr := c.frameViewportOffset(ctx, ps, targetFrameID, b.X+b.Width/2, b.Y+b.Height/2); oerr == nil {
				b.X += ox
				b.Y += oy
			}
		}
		x := math.Max(0, b.X)
		y := math.Max(0, b.Y)
		w := math.Min(b.VW, b.X+b.Width) - x
		h := math.Min(b.VH, b.Y+b.Height) - y
		if w <= 0 || h <= 0 {
			return "", nil, errs.New("ELEMENT_NOT_VISIBLE", "The screenshot target has no visible viewport area.", "Scroll its parent into view and inspect a fresh snapshot.", nil)
		}
		clip = map[string]float64{"x": x, "y": y, "width": w, "height": h}
	}

	var annotatedFrames []snapshotFrameEntry
	annotatedMeta := map[string]any{}
	defer func() {
		if len(annotatedFrames) == 0 {
			return
		}
		ps.mu.Lock()
		mainFrameID := ps.mainFrameID
		ps.mu.Unlock()

		unmountExpr := "(" + dom.UnmountAnnotationsJS + ")()"
		runBoundedFrameWorkers(context.Background(), len(annotatedFrames), maxSnapshotFrameWorkers, func(idx int) {
			entry := annotatedFrames[idx]
			uctx, cancel := context.WithTimeout(context.Background(), 1000*time.Millisecond)
			defer cancel()
			if entry.ContextID <= 0 && entry.FrameID != "" && entry.FrameID != mainFrameID {
				_, _, _ = c.evalInFrame(uctx, ps, entry.FrameID, unmountExpr, true, false, "")
			} else {
				_, _, _ = c.evalWithContext(uctx, ps, entry.ContextID, unmountExpr, true, false, "")
			}
		})
	}()

	if opts.Annotate {
		c.mu.Lock()
		needSnap := c.lastSnapshot == nil || c.lastSnapshot["tab_id"] != id || len(c.snapshotFrames) == 0
		c.mu.Unlock()
		if needSnap {
			if _, err := c.snapshotPage(ctx, ps, id, SnapshotOptions{TabID: id}); err != nil {
				return "", nil, err
			}
		}
		c.mu.Lock()
		frames := append([]snapshotFrameEntry(nil), c.snapshotFrames...)
		snapID := ""
		if c.lastSnapshot != nil {
			snapID, _ = c.lastSnapshot["snapshot_id"].(string)
		}
		c.mu.Unlock()

		mountTargets := make([]snapshotFrameEntry, 0, len(frames))
		for _, entry := range frames {
			if len(entry.Labels) > 0 {
				mountTargets = append(mountTargets, entry)
			}
		}

		totalCount := 0
		if len(mountTargets) > 0 {
			type mountResult struct {
				ok    bool
				count int
			}
			results := make([]mountResult, len(mountTargets))
			runBoundedFrameWorkers(ctx, len(mountTargets), maxSnapshotFrameWorkers, func(idx int) {
				entry := mountTargets[idx]
				labelsJSON, err := json.Marshal(entry.Labels)
				if err != nil {
					return
				}
				expr := "(" + dom.MountAnnotationsJS + ")(" + string(labelsJSON) + ")"
				rawCnt, _, merr := c.evalWithContext(ctx, ps, entry.ContextID, expr, true, false, "")
				if merr == nil {
					var cnt int
					_ = json.Unmarshal(rawCnt, &cnt)
					results[idx] = mountResult{ok: true, count: cnt}
				}
			})

			annotatedFrames = make([]snapshotFrameEntry, 0, len(mountTargets))
			for idx, res := range results {
				if res.ok {
					annotatedFrames = append(annotatedFrames, mountTargets[idx])
					totalCount += res.count
				}
			}
		}
		annotatedMeta["annotated"] = true
		annotatedMeta["snapshot_id"] = snapID
		annotatedMeta["annotated_count"] = totalCount
	}

	c.mu.Lock()
	cl := c.client
	c.mu.Unlock()

	sctx, cancel := context.WithTimeout(ctx, time.Duration(c.Config.ActionTimeout)*time.Millisecond)
	defer cancel()

	params := map[string]any{
		"format":  "jpeg",
		"quality": 70,
	}
	meta = map[string]any{
		"tab_id": id,
		"url":    ps.currentURL(),
	}
	for k, v := range annotatedMeta {
		meta[k] = v
	}

	if opts.Full || opts.MaxDim > 0 || clip != nil {
		var metrics struct {
			CSSContentSize struct {
				X      float64 `json:"x"`
				Y      float64 `json:"y"`
				Width  float64 `json:"width"`
				Height float64 `json:"height"`
			} `json:"cssContentSize"`
			ContentSize struct {
				Width float64 `json:"width"`
			} `json:"contentSize"`
			CSSVisualViewport struct {
				PageX        float64 `json:"pageX"`
				PageY        float64 `json:"pageY"`
				ClientWidth  float64 `json:"clientWidth"`
				ClientHeight float64 `json:"clientHeight"`
			} `json:"cssVisualViewport"`
		}
		if err := cl.Call(sctx, ps.SessionID, "Page.getLayoutMetrics", nil, &metrics); err == nil {
			var capX, capY, capW, capH float64
			if clip != nil {
				capX = clip["x"] + metrics.CSSVisualViewport.PageX
				capY = clip["y"] + metrics.CSSVisualViewport.PageY
				capW = clip["width"]
				capH = clip["height"]
			} else if opts.Full {
				capX = metrics.CSSContentSize.X
				capY = metrics.CSSContentSize.Y
				capW = metrics.CSSContentSize.Width
				capH = metrics.CSSContentSize.Height
			} else {
				capX = metrics.CSSVisualViewport.PageX
				capY = metrics.CSSVisualViewport.PageY
				capW = metrics.CSSVisualViewport.ClientWidth
				capH = metrics.CSSVisualViewport.ClientHeight
			}
			if capW > 0 && capH > 0 {
				maxEdge := float64(opts.MaxDim)
				if maxEdge <= 0 {
					maxEdge = 16384
				}
				scale := math.Min(1, maxEdge/math.Max(capW, capH))
				deviceScale := 1.0
				if metrics.CSSContentSize.Width > 0 && metrics.ContentSize.Width > 0 {
					deviceScale = metrics.ContentSize.Width / metrics.CSSContentSize.Width
				}
				params["captureBeyondViewport"] = opts.Full
				params["clip"] = map[string]any{
					"x":      capX,
					"y":      capY,
					"width":  capW,
					"height": capH,
					"scale":  scale / deviceScale,
				}
				meta["clip"] = map[string]any{"x": capX, "y": capY, "width": capW, "height": capH}
				if opts.Full || opts.MaxDim > 0 {
					meta["scale"] = scale
					meta["full"] = opts.Full
				}
			}
		}
	}

	var shot struct {
		Data string `json:"data"`
	}
	if err := cl.Call(sctx, ps.SessionID, "Page.captureScreenshot", params, &shot); err != nil {
		return "", nil, err
	}
	return shot.Data, meta, nil
}

// Events returns (and lazily starts) the selected-page CDP event stream.
func (c *BrowserController) Events(ctx context.Context, tabID string) (string, *events.PageEvents, bool, error) {
	ps, id, err := c.Page(ctx, tabID, false)
	if err != nil {
		return "", nil, false, err
	}
	return c.EventsForPage(ctx, ps, id)
}

// EventsForPage returns (and lazily starts) the CDP event stream for an already-resolved page without repeating Target.getTargets.
func (c *BrowserController) EventsForPage(ctx context.Context, ps *PageState, id string) (string, *events.PageEvents, bool, error) {
	if id == "" && ps != nil {
		id = ps.TabID
	}
	c.mu.Lock()
	existing := c.eventStreams[id]
	cl := c.client
	c.mu.Unlock()
	if existing != nil {
		return id, existing, false, nil
	}
	if cl == nil {
		return "", nil, false, errs.New("NOT_CONNECTED", "Not connected to Chrome.", "Call browser_status or browser_tabs first.", nil)
	}

	stream := events.New()
	sid := ps.SessionID
	stream.AddUnsub(cl.Subscribe(sid, "Network.requestWillBeSent", func(ev cdp.Event) {
		var p struct {
			RequestID string `json:"requestId"`
			Type      string `json:"type"`
			Request   struct {
				URL    string `json:"url"`
				Method string `json:"method"`
			} `json:"request"`
		}
		if json.Unmarshal(ev.Params, &p) == nil {
			stream.NoteRequestStart(p.RequestID, p.Type)
			stream.Push(map[string]any{
				"type":          "request",
				"request_id":    p.RequestID,
				"url":           p.Request.URL,
				"method":        p.Request.Method,
				"resource_type": p.Type,
			})
		}
	}))
	stream.AddUnsub(cl.Subscribe(sid, "Network.responseReceived", func(ev cdp.Event) {
		var p struct {
			RequestID string `json:"requestId"`
			Response  struct {
				URL      string `json:"url"`
				Status   int    `json:"status"`
				MimeType string `json:"mimeType"`
			} `json:"response"`
		}
		if json.Unmarshal(ev.Params, &p) == nil {
			stream.Push(map[string]any{
				"type":       "response",
				"request_id": p.RequestID,
				"url":        p.Response.URL,
				"status":     p.Response.Status,
				"mime_type":  p.Response.MimeType,
			})
		}
	}))
	stream.AddUnsub(cl.Subscribe(sid, "Network.loadingFinished", func(ev cdp.Event) {
		var p struct {
			RequestID string `json:"requestId"`
		}
		if json.Unmarshal(ev.Params, &p) == nil {
			stream.NoteRequestEnd(p.RequestID)
			stream.Push(map[string]any{"type": "finished", "request_id": p.RequestID})
		}
	}))
	stream.AddUnsub(cl.Subscribe(sid, "Network.loadingFailed", func(ev cdp.Event) {
		var p struct {
			RequestID string `json:"requestId"`
			ErrorText string `json:"errorText"`
		}
		if json.Unmarshal(ev.Params, &p) == nil {
			stream.NoteRequestEnd(p.RequestID)
			evMap := map[string]any{"type": "failed", "request_id": p.RequestID}
			if p.ErrorText != "" {
				evMap["error"] = p.ErrorText
			}
			stream.Push(evMap)
		}
	}))
	stream.AddUnsub(cl.Subscribe(sid, "Runtime.consoleAPICalled", func(ev cdp.Event) {
		var p struct {
			Type string `json:"type"`
			Args []struct {
				Type        string `json:"type"`
				Value       any    `json:"value"`
				Description string `json:"description"`
			} `json:"args"`
		}
		if json.Unmarshal(ev.Params, &p) == nil {
			parts := make([]string, 0, len(p.Args))
			for _, a := range p.Args {
				if a.Value != nil {
					parts = append(parts, fmt.Sprint(a.Value))
				} else if a.Description != "" {
					parts = append(parts, a.Description)
				} else {
					parts = append(parts, a.Type)
				}
			}
			stream.Push(map[string]any{
				"type":  "console",
				"level": p.Type,
				"text":  truncateString(strings.Join(parts, " "), 4000),
			})
		}
	}))
	stream.AddUnsub(cl.Subscribe(sid, "Runtime.exceptionThrown", func(ev cdp.Event) {
		var p struct {
			ExceptionDetails struct {
				Text      string `json:"text"`
				Exception *struct {
					Description string `json:"description"`
				} `json:"exception"`
			} `json:"exceptionDetails"`
		}
		if json.Unmarshal(ev.Params, &p) == nil {
			txt := p.ExceptionDetails.Text
			if p.ExceptionDetails.Exception != nil && p.ExceptionDetails.Exception.Description != "" {
				txt = p.ExceptionDetails.Exception.Description
			}
			stream.Push(map[string]any{"type": "exception", "text": truncateString(txt, 4000)})
		}
	}))
	stream.AddUnsub(cl.Subscribe(sid, "Page.frameNavigated", func(ev cdp.Event) {
		var p struct {
			Frame struct {
				ID  string `json:"id"`
				URL string `json:"url"`
			} `json:"frame"`
		}
		if json.Unmarshal(ev.Params, &p) == nil {
			stream.Push(map[string]any{"type": "navigation", "frame_id": p.Frame.ID, "url": p.Frame.URL})
		}
	}))
	stream.AddUnsub(cl.Subscribe(sid, "Page.loadEventFired", func(ev cdp.Event) {
		stream.Push(map[string]any{"type": "load"})
	}))

	if err := cl.Call(ctx, sid, "Network.enable", nil, nil); err != nil {
		stream.Close()
		return "", nil, false, err
	}
	c.mu.Lock()
	c.eventStreams[id] = stream
	c.mu.Unlock()
	return id, stream, true, nil
}

// RouteArgs configures browser_route.
type RouteArgs struct {
	TabID       string
	Operation   string
	Pattern     string
	RouteAction string
	Status      int
	Body        string
	ContentType string
	Headers     map[string]string
	ErrorCode   string
}

var cdpErrorReasons = map[string]string{
	"aborted":              "Aborted",
	"accessdenied":         "AccessDenied",
	"addressunreachable":   "AddressUnreachable",
	"blockedbyclient":      "BlockedByClient",
	"blockedbyresponse":    "BlockedByResponse",
	"connectionaborted":    "ConnectionAborted",
	"connectionclosed":     "ConnectionClosed",
	"connectionfailed":     "ConnectionFailed",
	"connectionrefused":    "ConnectionRefused",
	"connectionreset":      "ConnectionReset",
	"internetdisconnected": "InternetDisconnected",
	"namenotresolved":      "NameNotResolved",
	"timedout":             "TimedOut",
	"failed":               "Failed",
}

func compileURLGlob(pattern string) (*regexp.Regexp, error) {
	var sb strings.Builder
	sb.WriteByte('^')
	for i := 0; i < len(pattern); i++ {
		if pattern[i] == '*' {
			if i+1 < len(pattern) && pattern[i+1] == '*' {
				sb.WriteString(".*")
				i++
			} else {
				sb.WriteString(`[^/]*`)
			}
		} else if pattern[i] == '?' {
			sb.WriteByte('.')
		} else {
			sb.WriteString(regexp.QuoteMeta(string(pattern[i])))
		}
	}
	sb.WriteByte('$')
	return regexp.Compile(sb.String())
}

func matchURLGlob(pattern, target string) bool {
	re, err := compileURLGlob(pattern)
	if err != nil {
		return false
	}
	return re.MatchString(target)
}

func (r RouteEntry) matchesURL(target string) bool {
	if r.compiled != nil {
		return r.compiled.MatchString(target)
	}
	return matchURLGlob(r.Pattern, target)
}

func matchRoute(routes []RouteEntry, targetURL string) *RouteEntry {
	for i := len(routes) - 1; i >= 0; i-- {
		if routes[i].matchesURL(targetURL) {
			return &routes[i]
		}
	}
	return nil
}

// globToCDPURLPattern translates a route glob pattern into a conservative
// superset CDP Fetch.RequestPattern urlPattern. In CDP urlPattern, '*' matches
// zero or more characters (including '/'), '?' matches any single character,
// and '\' is the escape character.
func globToCDPURLPattern(pattern string) string {
	var sb strings.Builder
	sb.Grow(len(pattern))
	for i := 0; i < len(pattern); i++ {
		switch pattern[i] {
		case '\\':
			sb.WriteString(`\\`)
		case '*':
			sb.WriteByte('*')
			for i+1 < len(pattern) && pattern[i+1] == '*' {
				i++
			}
		default:
			sb.WriteByte(pattern[i])
		}
	}
	return sb.String()
}

// buildFetchPatterns computes the deduplicated CDP Fetch.enable patterns list
// for the given active routes, collapsing to a single "*" if any route
// translates to "*".
func buildFetchPatterns(routes []RouteEntry) []map[string]any {
	seen := make(map[string]struct{}, len(routes))
	patterns := make([]map[string]any, 0, len(routes))
	for _, r := range routes {
		p := globToCDPURLPattern(r.Pattern)
		if p == "*" || p == "" {
			return []map[string]any{{"urlPattern": "*"}}
		}
		if _, ok := seen[p]; ok {
			continue
		}
		seen[p] = struct{}{}
		patterns = append(patterns, map[string]any{"urlPattern": p})
	}
	return patterns
}

func (c *BrowserController) handleFetchPaused(cl *cdp.Client, ps *PageState, ev cdp.Event) {
	var p struct {
		RequestID string `json:"requestId"`
		Request   struct {
			URL     string            `json:"url"`
			Headers map[string]string `json:"headers"`
		} `json:"request"`
	}
	if err := json.Unmarshal(ev.Params, &p); err != nil {
		return
	}
	ps.mu.Lock()
	routes := append([]RouteEntry(nil), ps.routes...)
	ps.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	// Match latest added route first (matching Playwright LIFO precedence).
	if r := matchRoute(routes, p.Request.URL); r != nil {
		switch r.RouteAction {
		case "abort":
			reason := cdpErrorReasons[strings.ToLower(r.ErrorCode)]
			if reason == "" {
				reason = "Failed"
			}
			_ = cl.Call(ctx, ps.SessionID, "Fetch.failRequest", map[string]any{
				"requestId":   p.RequestID,
				"errorReason": reason,
			}, nil)
		case "continue":
			merged := make(map[string]string, len(p.Request.Headers)+len(r.Headers))
			for k, v := range p.Request.Headers {
				merged[k] = v
			}
			for k, v := range r.Headers {
				merged[k] = v
			}
			hdrs := make([]map[string]string, 0, len(merged))
			for k, v := range merged {
				hdrs = append(hdrs, map[string]string{"name": k, "value": v})
			}
			_ = cl.Call(ctx, ps.SessionID, "Fetch.continueRequest", map[string]any{
				"requestId": p.RequestID,
				"headers":   hdrs,
			}, nil)
		default:
			hdrs := make([]map[string]string, 0, len(r.Headers)+1)
			hasCT := false
			for k, v := range r.Headers {
				if strings.EqualFold(k, "content-type") {
					hasCT = true
				}
				hdrs = append(hdrs, map[string]string{"name": k, "value": v})
			}
			if !hasCT && r.ContentType != "" {
				hdrs = append(hdrs, map[string]string{"name": "content-type", "value": r.ContentType})
			}
			_ = cl.Call(ctx, ps.SessionID, "Fetch.fulfillRequest", map[string]any{
				"requestId":       p.RequestID,
				"responseCode":    r.Status,
				"responseHeaders": hdrs,
				"body":            base64.StdEncoding.EncodeToString([]byte(r.Body)),
			}, nil)
		}
		return
	}
	_ = cl.Call(ctx, ps.SessionID, "Fetch.continueRequest", map[string]any{"requestId": p.RequestID}, nil)
}

// Route adds, lists, or removes CDP Fetch interception routes on a tab.
func (c *BrowserController) Route(ctx context.Context, args RouteArgs) (map[string]any, error) {
	ps, id, err := c.Page(ctx, args.TabID, false)
	if err != nil {
		return nil, err
	}
	op := args.Operation
	if op == "" {
		op = "add"
	}
	c.mu.Lock()
	cl := c.client
	c.mu.Unlock()

	if op == "list" {
		ps.mu.Lock()
		routes := append([]RouteEntry(nil), ps.routes...)
		ps.mu.Unlock()
		return map[string]any{"tab_id": id, "routes": routes}, nil
	}
	if op == "remove" {
		ps.routeMu.Lock()
		defer ps.routeMu.Unlock()

		ps.mu.Lock()
		var remaining []RouteEntry
		removed := 0
		for _, r := range ps.routes {
			if args.Pattern == "" || r.Pattern == args.Pattern {
				removed++
			} else {
				remaining = append(remaining, r)
			}
		}
		ps.routes = remaining
		disableFetch := len(remaining) == 0 && ps.fetchEnabled
		updateFetch := removed > 0 && len(remaining) > 0 && ps.fetchEnabled
		if disableFetch {
			ps.fetchEnabled = false
		}
		ps.mu.Unlock()
		if removed > 0 {
			_ = c.NoteInput("route", id)
			c.SetOutcomeExecuted()
		}
		if disableFetch {
			_ = cl.Call(ctx, ps.SessionID, "Fetch.disable", nil, nil)
		} else if updateFetch {
			_ = cl.Call(ctx, ps.SessionID, "Fetch.enable", map[string]any{
				"patterns": buildFetchPatterns(remaining),
			}, nil)
		}
		if remaining == nil {
			remaining = []RouteEntry{}
		}
		return map[string]any{"tab_id": id, "removed": removed, "routes": remaining}, nil
	}
	if args.Pattern == "" {
		return nil, errs.New("ROUTE_PATTERN_REQUIRED", "A URL pattern is required to add a route.", `Provide a glob pattern such as "**/api/*" or "*://example.com/*".`, nil)
	}
	compiled, err := compileURLGlob(args.Pattern)
	if err != nil {
		return nil, err
	}

	act := args.RouteAction
	if act == "" {
		act = "fulfill"
	}
	entry := RouteEntry{
		Pattern:     args.Pattern,
		RouteAction: act,
		Headers:     args.Headers,
		compiled:    compiled,
	}
	if act == "fulfill" {
		st := args.Status
		if st == 0 {
			st = 200
		}
		ct := args.ContentType
		if ct == "" {
			ct = "text/plain"
		}
		entry.Status = st
		entry.ContentType = ct
		entry.Body = args.Body
		entry.BodyBytes = len(args.Body)
	} else if act == "abort" {
		ec := args.ErrorCode
		if ec == "" {
			ec = "failed"
		}
		entry.ErrorCode = ec
	}

	ps.routeMu.Lock()
	defer ps.routeMu.Unlock()

	ps.mu.Lock()
	if len(ps.routes) >= 50 {
		ps.mu.Unlock()
		return nil, errs.New("ROUTE_LIMIT", "At most 50 active routes are supported per tab.", `Remove unused routes with operation: "remove".`, nil)
	}
	candidate := make([]RouteEntry, len(ps.routes)+1)
	copy(candidate, ps.routes)
	candidate[len(ps.routes)] = entry
	ps.mu.Unlock()

	if err := c.NoteInput("route", id); err != nil {
		return nil, err
	}
	if err := cl.Call(ctx, ps.SessionID, "Fetch.enable", map[string]any{
		"patterns": buildFetchPatterns(candidate),
	}, nil); err != nil {
		return nil, err
	}
	c.SetOutcomeExecuted()

	ps.mu.Lock()
	ps.fetchEnabled = true
	ps.routes = candidate
	routes := append([]RouteEntry(nil), ps.routes...)
	ps.mu.Unlock()
	return map[string]any{"tab_id": id, "added": args.Pattern, "routes": routes}, nil
}

// PDFArgs configures browser_pdf.
type PDFArgs struct {
	TabID             string
	Path              string
	Overwrite         bool
	Landscape         bool
	PrintBackground   bool
	Scale             float64
	PreferCSSPageSize bool
}

// PDF exports the selected tab via CDP Page.printToPDF.
func (c *BrowserController) PDF(ctx context.Context, args PDFArgs) (map[string]any, error) {
	roots, explicitRoots := c.allowedFileRoots()
	if args.Path != "" {
		if _, err := safepath.ResolvePath(args.Path, roots); err != nil {
			return nil, mapSafePathError("PDF", "PDF output", err)
		}
	}
	ps, id, err := c.Page(ctx, args.TabID, false)
	if err != nil {
		return nil, err
	}
	if dlg := ps.getDialog(); dlg != nil {
		return nil, errs.New("DIALOG_OPEN", "A JavaScript dialog is open in this tab.", "Read browser_snapshot, then call browser_handle_dialog.", map[string]any{"dialog": dlg})
	}
	c.mu.Lock()
	cl := c.client
	c.mu.Unlock()

	scale := args.Scale
	if scale <= 0 {
		scale = 1
	}
	pctx, cancel := context.WithTimeout(ctx, time.Duration(c.Config.ActionTimeout)*time.Millisecond)
	defer cancel()
	var res struct {
		Data string `json:"data"`
	}
	if err := cl.Call(pctx, ps.SessionID, "Page.printToPDF", map[string]any{
		"landscape":         args.Landscape,
		"printBackground":   args.PrintBackground,
		"scale":             scale,
		"preferCSSPageSize": args.PreferCSSPageSize,
	}, &res); err != nil {
		low := strings.ToLower(err.Error())
		if strings.Contains(low, "printtopdf is not implemented") || strings.Contains(low, "printing is not available") {
			return nil, errs.New("PDF_UNSUPPORTED", "This Chrome build does not support CDP Page.printToPDF.", "Use browser_screenshot with full: true on Android Chrome builds that disable headless PDF printing.", nil)
		}
		return nil, err
	}
	buf, err := base64.StdEncoding.DecodeString(res.Data)
	if err != nil {
		return nil, err
	}
	if args.Path != "" {
		written, err := safepath.WriteFile(args.Path, roots, buf, safepath.WriteOptions{
			Perm:       0o644,
			Overwrite:  args.Overwrite,
			CreateRoot: !explicitRoots,
		})
		if err != nil {
			return nil, mapSafePathError("PDF", "PDF output", err)
		}
		return map[string]any{"tab_id": id, "url": ps.currentURL(), "path": written.FullPath, "bytes": len(buf)}, nil
	}
	if len(buf) > 10*1024*1024 {
		return nil, errs.New("PDF_SIZE_LIMIT", "Generated PDF exceeds 10 MiB.", "Pass an absolute path inside CHROME_ALLOWED_DIRS to save large PDFs to disk.", nil)
	}
	return map[string]any{"tab_id": id, "url": ps.currentURL(), "bytes": len(buf), "data_base64": res.Data}, nil
}

// ListOrSaveDownloads lists captured downloads or saves a download to an explicit local path.
func (c *BrowserController) ListOrSaveDownloads(ctx context.Context, tabID, operation, downloadID, destPath string, overwrite bool) (map[string]any, error) {
	if operation == "" {
		operation = "list"
	}
	roots, explicitRoots := c.allowedFileRoots()
	if operation == "save" {
		if _, err := safepath.ResolvePath(destPath, roots); err != nil {
			return nil, mapSafePathError("DOWNLOAD", "Download output", err)
		}
	}
	ps, id, err := c.Page(ctx, tabID, false)
	if err != nil {
		return nil, err
	}
	if operation == "list" {
		c.mu.Lock()
		ps.mu.Lock()
		out := make([]*DownloadRecord, 0, len(ps.downloads))
		for _, r := range ps.downloads {
			cp := *r
			out = append(out, &cp)
		}
		ps.mu.Unlock()
		c.mu.Unlock()
		return map[string]any{"tab_id": id, "downloads": out}, nil
	}
	if operation == "save" {
		ps.mu.Lock()
		records := append([]*DownloadRecord(nil), ps.downloads...)
		ps.mu.Unlock()
		var rec *DownloadRecord
		if downloadID != "" {
			for _, r := range records {
				if r.DownloadID == downloadID {
					rec = r
					break
				}
			}
		} else if len(records) > 0 {
			rec = records[len(records)-1]
		}
		if rec == nil {
			return nil, errs.New("DOWNLOAD_NOT_FOUND", "No captured download was found for this tab.", `Click a download link first, then call browser_downloads({ operation: "list" }).`, nil)
		}
		// Wait briefly if download is still completing.
		deadline := time.Now().Add(time.Duration(c.Config.ActionTimeout) * time.Millisecond)
		for time.Now().Before(deadline) {
			c.mu.Lock()
			status := rec.Status
			c.mu.Unlock()
			if status != "pending" {
				break
			}
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(100 * time.Millisecond):
			}
		}
		c.mu.Lock()
		srcPath := rec.Path
		dlDir := c.downloadDir
		c.mu.Unlock()
		if srcPath == "" {
			return nil, errs.New("DOWNLOAD_UNAVAILABLE", "The downloaded file is not yet available on disk.", "Check browser_downloads({ operation: \"list\" }) or download from a desktop Chromium host.", nil)
		}
		written, err := safepath.CopyFile(dlDir, srcPath, destPath, roots, safepath.WriteOptions{
			Perm:       0o644,
			Overwrite:  overwrite,
			CreateRoot: !explicitRoots,
		})
		if err != nil {
			return nil, mapSafePathError("DOWNLOAD", "Download output", err)
		}
		c.mu.Lock()
		rec.SavedPath = written.FullPath
		rec.Status = "completed"
		cp := *rec
		c.mu.Unlock()
		return map[string]any{"tab_id": id, "saved": true, "path": written.FullPath, "download": &cp}, nil
	}
	return nil, errs.New("DOWNLOAD_OPERATION_INVALID", "Unknown download operation: "+operation, `Use "list" or "save".`, nil)
}

// CookieArgs configures browser_cookies.
type CookieArgs struct {
	TabID     string
	Operation string
	Name      string
	Value     *string
	URL       string
	Domain    string
	Path      string
	HTTPOnly  *bool
	Secure    *bool
	SameSite  string
	Expires   *float64
}

// Cookies gets, sets, deletes, or clears cookies via CDP Network.* methods.
func (c *BrowserController) Cookies(ctx context.Context, args CookieArgs) (map[string]any, error) {
	ps, id, err := c.Page(ctx, args.TabID, false)
	if err != nil {
		return nil, err
	}
	op := args.Operation
	if op == "" {
		op = "get"
	}
	c.mu.Lock()
	cl := c.client
	c.mu.Unlock()

	tctx, cancel := context.WithTimeout(ctx, time.Duration(c.Config.ActionTimeout)*time.Millisecond)
	defer cancel()

	switch op {
	case "get":
		targetURL := args.URL
		if targetURL == "" {
			targetURL = ps.currentURL()
		}
		params := map[string]any{}
		if strings.HasPrefix(strings.ToLower(targetURL), "http://") || strings.HasPrefix(strings.ToLower(targetURL), "https://") {
			params["urls"] = []string{targetURL}
		}
		var res struct {
			Cookies []struct {
				Name     string  `json:"name"`
				Value    string  `json:"value"`
				Domain   string  `json:"domain"`
				Path     string  `json:"path"`
				HTTPOnly bool    `json:"httpOnly"`
				Secure   bool    `json:"secure"`
				SameSite string  `json:"sameSite"`
				Expires  float64 `json:"expires"`
				Session  bool    `json:"session"`
			} `json:"cookies"`
		}
		if err := cl.Call(tctx, ps.SessionID, "Network.getCookies", params, &res); err != nil {
			return nil, err
		}
		out := make([]map[string]any, 0, len(res.Cookies))
		totalMatched := 0
		for _, ck := range res.Cookies {
			if args.Name != "" && ck.Name != args.Name {
				continue
			}
			totalMatched++
			if len(out) >= 200 {
				continue
			}
			item := map[string]any{
				"name":      ck.Name,
				"value":     ck.Value,
				"domain":    ck.Domain,
				"path":      ck.Path,
				"http_only": ck.HTTPOnly,
				"secure":    ck.Secure,
				"session":   ck.Session,
			}
			if ck.SameSite != "" {
				item["same_site"] = ck.SameSite
			}
			if ck.Expires > 0 {
				item["expires"] = ck.Expires
			}
			out = append(out, item)
		}
		return map[string]any{
			"tab_id":    id,
			"url":       targetURL,
			"cookies":   out,
			"truncated": totalMatched > 200,
		}, nil

	case "set":
		if args.Name == "" || args.Value == nil {
			return nil, errs.New("COOKIE_ARGUMENTS_INVALID", `Cookie name and value are required for operation: "set".`, "Pass both name and value.", nil)
		}
		params := map[string]any{
			"name":  args.Name,
			"value": *args.Value,
		}
		if args.URL != "" {
			params["url"] = args.URL
		} else if args.Domain == "" {
			params["url"] = ps.currentURL()
		}
		if args.Domain != "" {
			params["domain"] = args.Domain
		}
		if args.Path != "" {
			params["path"] = args.Path
		}
		if args.HTTPOnly != nil {
			params["httpOnly"] = *args.HTTPOnly
		}
		if args.Secure != nil {
			params["secure"] = *args.Secure
		}
		if args.SameSite != "" {
			params["sameSite"] = args.SameSite
		}
		if args.Expires != nil {
			params["expires"] = *args.Expires
		}
		if err := c.NoteInput("cookies", id); err != nil {
			return nil, err
		}
		var res struct {
			Success bool `json:"success"`
		}
		if err := cl.Call(tctx, ps.SessionID, "Network.setCookie", params, &res); err != nil {
			return nil, err
		}
		c.SetOutcomeExecuted()
		return map[string]any{"tab_id": id, "set": res.Success, "name": args.Name}, nil

	case "delete":
		if args.Name == "" {
			return nil, errs.New("COOKIE_ARGUMENTS_INVALID", `Cookie name is required for operation: "delete".`, "Pass the cookie name to delete.", nil)
		}
		params := map[string]any{"name": args.Name}
		if args.URL != "" {
			params["url"] = args.URL
		} else if args.Domain == "" {
			params["url"] = ps.currentURL()
		}
		if args.Domain != "" {
			params["domain"] = args.Domain
		}
		if args.Path != "" {
			params["path"] = args.Path
		}
		if err := c.NoteInput("cookies", id); err != nil {
			return nil, err
		}
		if err := cl.Call(tctx, ps.SessionID, "Network.deleteCookies", params, nil); err != nil {
			return nil, err
		}
		c.SetOutcomeExecuted()
		return map[string]any{"tab_id": id, "deleted": true, "name": args.Name}, nil

	case "clear":
		if err := c.NoteInput("cookies", id); err != nil {
			return nil, err
		}
		if err := cl.Call(tctx, ps.SessionID, "Network.clearBrowserCookies", nil, nil); err != nil {
			return nil, err
		}
		c.SetOutcomeExecuted()
		return map[string]any{"tab_id": id, "cleared": true}, nil

	default:
		return nil, errs.New("COOKIE_OPERATION_INVALID", "Unknown cookie operation: "+op, `Use "get", "set", "delete", or "clear".`, nil)
	}
}

func (c *BrowserController) performEvaluate(ctx context.Context, ps *PageState, id, frameID, expression string) (map[string]any, error) {
	f, _, err := c.ResolveFrame(ps, frameID)
	if err != nil {
		return nil, errs.New("FRAME_UNAVAILABLE", "This frame is no longer available.", "Inspect a fresh snapshot and choose a current frame_id.", nil)
	}
	targetFrameID := f.ID
	if dlg := ps.getDialog(); dlg != nil {
		return nil, errs.New("DIALOG_OPEN", "A JavaScript dialog is blocking evaluation.", "Call browser_handle_dialog.", map[string]any{"dialog": dlg})
	}
	if err := c.NoteInput("evaluate", id); err != nil {
		return nil, err
	}
	raw, _, err := c.evalInMainWorld(ctx, ps, targetFrameID, expression, true, true, "")
	if err != nil {
		return nil, err
	}
	c.SetOutcomeExecuted()

	serialized := "null"
	var resultVal any
	if len(raw) > 0 {
		serialized = string(raw)
		_ = json.Unmarshal(raw, &resultVal)
	}
	out := map[string]any{"tab_id": id, "executed": true}
	if len(serialized) > 20000 {
		out["result_text"] = serialized[:20000]
		out["truncated"] = true
	} else {
		out["result"] = resultVal
	}
	return out, nil
}

// Evaluate runs a JavaScript expression in the main frame or specified frame_id.
func (c *BrowserController) Evaluate(ctx context.Context, tabID, frameID, expression string, includeSnapshot bool) (map[string]any, error) {
	ps, id, err := c.Page(ctx, tabID, false)
	if err != nil {
		return nil, err
	}
	out, err := c.performEvaluate(ctx, ps, id, frameID, expression)
	if err != nil {
		if mhe, _ := c.CopyOutcome()["may_have_executed"].(bool); mhe {
			c.ClearRefs()
		}
		return nil, err
	}
	c.ClearRefs()
	if !includeSnapshot {
		out["refs_invalidated"] = true
		return out, nil
	}
	snap, err := c.SnapshotForPage(ctx, ps, id, SnapshotOptions{TabID: id})
	if err != nil {
		out["observation_error"] = errs.Describe(err)
		out["recovery"] = "Evaluation executed, but its snapshot failed. Inspect the page before repeating it."
		return out, nil
	}
	out["snapshot"] = snap
	return out, nil
}

var safeExecCDPMethods = map[string]struct{}{
	// DOM (read-only inspection and viewport scrolling)
	"DOM.enable":                 {},
	"DOM.disable":                {},
	"DOM.getDocument":            {},
	"DOM.describeNode":           {},
	"DOM.querySelector":          {},
	"DOM.querySelectorAll":       {},
	"DOM.getAttributes":          {},
	"DOM.getOuterHTML":           {},
	"DOM.getBoxModel":            {},
	"DOM.getContentQuads":        {},
	"DOM.getNodeForLocation":     {},
	"DOM.getFrameOwner":          {},
	"DOM.resolveNode":            {},
	"DOM.requestNode":            {},
	"DOM.requestChildNodes":      {},
	"DOM.scrollIntoViewIfNeeded": {},
	"DOM.performSearch":          {},
	"DOM.getSearchResults":       {},
	"DOM.discardSearchResults":   {},
	"DOM.getContainerForNode":    {},
	"DOM.getTopLayerElements":    {},

	// CSS (read-only style inspection)
	"CSS.enable":                  {},
	"CSS.disable":                 {},
	"CSS.getComputedStyleForNode": {},
	"CSS.getMatchedStylesForNode": {},
	"CSS.getInlineStylesForNode":  {},
	"CSS.getStyleSheetText":       {},
	"CSS.getBackgroundColors":     {},
	"CSS.getPlatformFontsForNode": {},
	"CSS.getMediaQueries":         {},
	"CSS.getLayersForNode":        {},

	// Page (read-only page metadata, layout, and screenshots)
	"Page.getLayoutMetrics":     {},
	"Page.getFrameTree":         {},
	"Page.getNavigationHistory": {},
	"Page.getResourceTree":      {},
	"Page.getAppManifest":       {},
	"Page.getManifestIcons":     {},
	"Page.bringToFront":         {},
	"Page.captureScreenshot":    {},

	// Accessibility (read-only AX tree inspection)
	"Accessibility.enable":           {},
	"Accessibility.disable":          {},
	"Accessibility.getFullAXTree":    {},
	"Accessibility.getPartialAXTree": {},
	"Accessibility.getRootAXNode":    {},
	"Accessibility.getChildAXNodes":  {},
	"Accessibility.queryAXTree":      {},

	// DOMSnapshot (read-only DOM snapshots)
	"DOMSnapshot.captureSnapshot": {},
	"DOMSnapshot.getSnapshot":     {},

	// Performance (read-only runtime metrics)
	"Performance.enable":     {},
	"Performance.disable":    {},
	"Performance.getMetrics": {},

	// Overlay (visual debugging highlights on page)
	"Overlay.enable":        {},
	"Overlay.disable":       {},
	"Overlay.highlightNode": {},
	"Overlay.highlightRect": {},
	"Overlay.highlightQuad": {},
	"Overlay.hideHighlight": {},

	// Network (safe page-scoped emulation/cache controls, no cookie/credential access)
	"Network.emulateNetworkConditions": {},
	"Network.setCacheDisabled":         {},
}

var execCDPCookieMethods = map[string]struct{}{
	"Network.getAllCookies":       {},
	"Network.getCookies":          {},
	"Network.setCookie":           {},
	"Network.setCookies":          {},
	"Network.deleteCookies":       {},
	"Network.clearBrowserCookies": {},
	"Storage.getCookies":          {},
	"Storage.setCookies":          {},
	"Storage.clearCookies":        {},
}

func isASCIIAlpha(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')) {
			return false
		}
	}
	return true
}

// ValidateExecCDPMethod enforces the explicit safe page-scoped CDP method policy
// for ExecCDP and browser_exec's cdp() helper.
func ValidateExecCDPMethod(method string, allowConsoleMessages bool) error {
	if strings.HasPrefix(method, "Browser.") || strings.HasPrefix(method, "Target.") {
		return errs.New(
			"CDP_SCOPE_INVALID",
			"CDP commands are scoped to the selected web page.",
			"Use list_tabs(), new_tab(), select_tab() and close_tab() for tab management.",
			map[string]any{"method": method},
		)
	}
	if method == "DOM.setFileInputFiles" {
		return errs.New(
			"CDP_SCOPE_INVALID",
			"CDP method DOM.setFileInputFiles is not permitted via cdp().",
			"Use upload() (or browser_upload) for local file uploads.",
			map[string]any{"method": method},
		)
	}
	if method == "Page.setDownloadBehavior" {
		return errs.New(
			"CDP_SCOPE_INVALID",
			"CDP method Page.setDownloadBehavior is not permitted via cdp().",
			"Use downloads() (or browser_downloads) for managed downloads.",
			map[string]any{"method": method},
		)
	}
	if _, isCookie := execCDPCookieMethods[method]; isCookie {
		return errs.New(
			"CDP_SCOPE_INVALID",
			fmt.Sprintf("CDP method %s is not permitted via cdp().", method),
			"Use cookies() (or browser_cookies) for page-scoped cookie inspection and management.",
			map[string]any{"method": method},
		)
	}
	if method == "Runtime.enable" || method == "Debugger.enable" {
		if !allowConsoleMessages {
			return errs.New(
				"CONSOLE_MESSAGES_DISABLED",
				fmt.Sprintf("CDP %s is disabled by default because it can trigger website anti-DevTools scripts (such as redirecting tabs to about:blank).", method),
				"Do not enable Runtime or Debugger unless the user explicitly asks for console/debugger inspection and sets CHROME_ALLOW_CONSOLE_MESSAGES=1 in the MCP server environment.",
				map[string]any{"method": method},
			)
		}
		return nil
	}
	if allowConsoleMessages && (method == "Runtime.disable" || method == "Debugger.disable") {
		return nil
	}
	if suffix, ok := strings.CutPrefix(method, "Emulation."); ok && isASCIIAlpha(suffix) {
		return nil
	}
	if _, ok := safeExecCDPMethods[method]; ok {
		return nil
	}
	return errs.New(
		"CDP_SCOPE_INVALID",
		fmt.Sprintf("CDP method %s is not permitted by the safe page-scoped CDP policy.", method),
		"Use a permitted read-only or Emulation.* page-scoped CDP method, or use managed tools such as upload(), downloads(), cookies(), route(), pdf(), or js().",
		map[string]any{"method": method},
	)
}

// ExecCDP sends a page-scoped CDP command directly on the selected tab's session.
func (c *BrowserController) ExecCDP(ctx context.Context, tabID, frameID, method string, params map[string]any) (any, error) {
	if err := ValidateExecCDPMethod(method, c.Config.AllowConsoleMessages); err != nil {
		return nil, err
	}
	ps, id, err := c.Page(ctx, tabID, false)
	if err != nil {
		return nil, err
	}
	if frameID != "" && frameID != "frame_0" {
		return nil, errs.New("FRAME_CDP_UNAVAILABLE", "This iframe shares its parent CDP session.", "Use js(expression, {frame_id}) for this iframe, or leave frame_id unset for page-scoped CDP commands.", nil)
	}
	if err := c.NoteInput("cdp", id); err != nil {
		return nil, err
	}
	c.mu.Lock()
	cl := c.client
	c.mu.Unlock()
	raw, err := cl.CallRaw(ctx, ps.SessionID, method, params)
	if err != nil {
		return nil, err
	}
	c.SetOutcomeExecuted()
	c.ClearRefs()
	if len(raw) > 1000000 {
		return nil, errs.New("CDP_RESULT_LIMIT", "CDP returned more than one megabyte.", "Request a smaller protocol result.", nil)
	}
	var out any
	if err := json.Unmarshal(raw, &out); err != nil {
		return map[string]any{}, nil
	}
	return out, nil
}

// FlowArgs configures browser_flow.
type FlowArgs struct {
	TabID       string
	Operation   string
	Name        string
	Description string
	RequestID   string
	Params      map[string]string
	Fields      []string
	Limit       int
	Mode        string
	Origin      string
	Path        string
	Reset       *bool
}

// Flow executes browser_flow operations (capture, stop, status, save, run, list, delete).
func (c *BrowserController) Flow(ctx context.Context, args FlowArgs) (map[string]any, error) {
	op := args.Operation
	if op == "" {
		op = "list"
	}
	switch op {
	case "list":
		return c.FlowStore.List(args.Origin, args.Path)
	case "delete":
		return c.FlowStore.Remove(args.Name, args.Path)
	case "run":
		var fetcher flow.PageFetcher
		if args.Mode != "http" {
			fetcher = func(fctx context.Context, reqURL, method string, headers map[string]string, body *string) (string, int, string, error) {
				ps, _, err := c.Page(fctx, args.TabID, false)
				if err != nil {
					return "", 0, "", err
				}
				payload := map[string]any{"url": reqURL, "method": method, "headers": headers}
				if body != nil {
					payload["body"] = *body
				}
				pJSON, _ := json.Marshal(payload)
				expr := `(async (req) => {
					const res = await fetch(req.url, {
						method: req.method,
						headers: req.headers,
						credentials: 'include',
						...(req.body !== undefined ? { body: req.body } : {}),
					});
					return { status: res.status, text: await res.text() };
				})(` + string(pJSON) + `)`
				raw, _, err := c.evalInFrame(fctx, ps, ps.mainFrameID, expr, true, true, "")
				if err != nil {
					return "", 0, "", err
				}
				var r struct {
					Status int    `json:"status"`
					Text   string `json:"text"`
				}
				if err := json.Unmarshal(raw, &r); err != nil {
					return "", 0, "", err
				}
				return ps.currentURL(), r.Status, r.Text, nil
			}
		}
		return c.FlowStore.Run(ctx, flow.RunOptions{
			Name:           args.Name,
			Params:         args.Params,
			Fields:         args.Fields,
			Limit:          args.Limit,
			Mode:           args.Mode,
			PageFetcher:    fetcher,
			Timeout:        time.Duration(c.Config.ActionTimeout) * time.Millisecond,
			Path:           args.Path,
			AllowLocalHTTP: c.Config.AllowLocalHTTP,
		})
	}

	ps, id, err := c.Page(ctx, args.TabID, false)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	cl := c.client
	existing := c.flowCaptures[id]
	c.mu.Unlock()

	switch op {
	case "capture":
		if existing != nil {
			if args.Reset == nil || *args.Reset {
				existing.Reset()
			}
			return map[string]any{"tab_id": id, "capturing": true, "newly_started": false, "url": ps.currentURL()}, nil
		}
		cap := flow.NewCapture(cl, ps.SessionID, ps.currentURL)
		if err := cap.Start(ctx); err != nil {
			cap.Close()
			return nil, err
		}
		c.mu.Lock()
		c.flowCaptures[id] = cap
		c.mu.Unlock()
		return map[string]any{"tab_id": id, "capturing": true, "newly_started": true, "url": ps.currentURL()}, nil

	case "stop":
		was := existing != nil
		if existing != nil {
			existing.Close()
			c.mu.Lock()
			delete(c.flowCaptures, id)
			c.mu.Unlock()
		}
		return map[string]any{"tab_id": id, "capturing": false, "was_capturing": was}, nil

	case "status":
		var cands []*flow.CapturedRequest
		if existing != nil {
			cands = existing.Candidates(ps.currentURL())
		}
		outCands := make([]map[string]any, 0, len(cands))
		for _, cand := range cands {
			outCands = append(outCands, map[string]any{
				"id":       cand.ID,
				"method":   cand.Method,
				"url":      cand.URL,
				"status":   cand.Status,
				"has_body": cand.RequestBody != nil,
			})
		}
		return map[string]any{
			"tab_id":     id,
			"capturing":  existing != nil,
			"url":        ps.currentURL(),
			"candidates": outCands,
		}, nil

	case "save":
		if existing == nil {
			return nil, errs.New("FLOW_CAPTURE_INACTIVE", "Flow capture is not active on this tab.", `Call browser_flow({ operation: "capture" }) before triggering the request, then save.`, nil)
		}
		cands := existing.Candidates(ps.currentURL())
		saved, err := c.FlowStore.BuildAndSave(args.Name, args.Description, ps.currentURL(), cands, existing.Secrets(), args.RequestID, args.Params, args.Path)
		if err != nil {
			return nil, err
		}
		saved["tab_id"] = id
		return saved, nil

	default:
		return nil, errs.New("FLOW_OPERATION_INVALID", "Unknown flow operation: "+op, "Use capture, stop, status, save, run, list, or delete.", nil)
	}
}

// MediaArgs configures browser_media.
type MediaArgs struct {
	TabID         string
	Operation     string
	Ref           string
	URL           string
	MediaType     string
	Index         int
	Path          string
	Overwrite     bool
	Mode          string
	DurationMS    int
	AudioOnly     bool
	PlayIfPaused  *bool
	ControlAction string
	CurrentTime   *float64
	Muted         *bool
	PlaybackRate  *float64
}

// Media inspects, controls, downloads, or records <video>/<audio> elements on the selected tab.
func (c *BrowserController) Media(ctx context.Context, args MediaArgs) (map[string]any, error) {
	op := args.Operation
	if op == "" {
		op = "download"
	}
	mediaType := args.MediaType
	if mediaType == "" {
		mediaType = "any"
	}
	roots, explicitRoots := c.allowedFileRoots()
	if (op == "download" || op == "record") && args.Path != "" {
		if _, err := safepath.ResolvePath(args.Path, roots); err != nil {
			return nil, mapSafePathError("MEDIA", "Media output", err)
		}
	}
	writeMediaFile := func(mimeType, mediaURL string, buf []byte) (string, error) {
		defaultDir := safepath.DefaultExportDir()
		writeRoots := roots
		createRoot := !explicitRoots
		if args.Path == "" {
			writeRoots = []string{defaultDir}
			createRoot = true
		}
		outPath, err := media.ResolveMediaOutputPath(args.Path, mimeType, mediaURL, writeRoots, defaultDir)
		if err != nil {
			return "", err
		}
		written, err := safepath.WriteFile(outPath, writeRoots, buf, safepath.WriteOptions{
			Perm:       0o644,
			Overwrite:  args.Overwrite && args.Path != "",
			CreateRoot: createRoot,
		})
		if err != nil {
			return "", mapSafePathError("MEDIA", "Media output", err)
		}
		return written.FullPath, nil
	}
	ps, id, err := c.Page(ctx, args.TabID, false)
	if err != nil {
		return nil, err
	}
	if dlg := ps.getDialog(); dlg != nil {
		return nil, errs.New("DIALOG_OPEN", "A JavaScript dialog is open in this tab.", "Read browser_snapshot, then call browser_handle_dialog.", map[string]any{"dialog": dlg})
	}

	if op == "inspect" {
		frames := ps.orderedFrames()
		if len(frames) == 0 {
			frames = []FrameInfo{{ID: ps.mainFrameID, URL: ps.currentURL()}}
		}
		if len(frames) > 25 {
			frames = frames[:25]
		}
		items := make([]map[string]any, 0)
		warnings := make([]map[string]any, 0)
		optsJSON, _ := json.Marshal(map[string]any{"mediaType": mediaType})
		expr := "(" + media.CollectFrameMediaJS + ")(" + string(optsJSON) + ")"

		type frameMediaInspectResult struct {
			raw       json.RawMessage
			err       error
			completed bool
		}
		results := make([]frameMediaInspectResult, len(frames))
		waveCtx, waveCancel := context.WithCancel(ctx)
		defer waveCancel()

		runBoundedFrameWorkers(waveCtx, len(frames), maxSnapshotFrameWorkers, func(i int) {
			timeout := 1500 * time.Millisecond
			if i == 0 {
				timeout = time.Duration(c.Config.ActionTimeout) * time.Millisecond
			}
			fctx, cancel := context.WithTimeout(waveCtx, timeout)
			raw, _, ferr := c.evalInFrame(fctx, ps, frames[i].ID, expr, true, false, "")
			cancel()
			results[i] = frameMediaInspectResult{raw: raw, err: ferr, completed: true}
			if ferr != nil && i == 0 {
				waveCancel()
			}
		})

		for i := range frames {
			fid := fmt.Sprintf("frame_%d", i)
			res := results[i]
			if !res.completed {
				if cerr := ctx.Err(); cerr != nil {
					res.err = cerr
				} else if cerr := waveCtx.Err(); cerr != nil {
					res.err = cerr
				}
			}
			if res.err != nil {
				if i == 0 {
					return nil, res.err
				}
				warnings = append(warnings, map[string]any{"frame_id": fid, "error": res.err.Error()})
				continue
			}
			var frameItems []map[string]any
			if json.Unmarshal(res.raw, &frameItems) == nil {
				for _, item := range frameItems {
					item["index"] = len(items)
					item["frame_id"] = fid
					items = append(items, item)
				}
			}
		}
		out := map[string]any{"tab_id": id, "url": ps.currentURL(), "media": items}
		if len(warnings) > 0 {
			out["warnings"] = warnings
		}
		return out, nil
	}

	// Resolve target element or direct URL.
	var elemObjID string
	var elemFrameID = ps.mainFrameID
	var directURL string
	defer func() {
		if elemObjID != "" {
			c.releaseObject(ps.SessionID, elemObjID)
		}
	}()

	if args.Ref != "" {
		rawObj, fid, err := c.ResolveRef(ctx, args.Ref, ps)
		if err != nil {
			return nil, err
		}
		rawInfo, _, err := c.callOnObject(ctx, ps.SessionID, rawObj, `function() {
			const node = this;
			const m = (node.tagName === 'VIDEO' || node.tagName === 'AUDIO') ? node : node.querySelector('video, audio');
			if (m) return { kind: 'media', isSelf: m === node };
			if (node.tagName === 'A' && node.href) return { kind: 'link', href: node.href };
			return { kind: 'invalid' };
		}`, nil, true, false, "")
		if err != nil {
			c.releaseObject(ps.SessionID, rawObj)
			return nil, err
		}
		var info struct {
			Kind   string `json:"kind"`
			IsSelf bool   `json:"isSelf"`
			Href   string `json:"href"`
		}
		_ = json.Unmarshal(rawInfo, &info)
		if info.Kind == "media" {
			elemFrameID = fid
			if info.IsSelf {
				elemObjID = rawObj
			} else {
				_, childObj, cerr := c.callOnObject(ctx, ps.SessionID, rawObj, `function() { return this.querySelector('video, audio'); }`, nil, false, false, "chrome-control-target")
				c.releaseObject(ps.SessionID, rawObj)
				if cerr != nil || childObj == "" {
					return nil, errs.New("MEDIA_TARGET_INVALID", "The target media element could not be resolved.", "Inspect a fresh browser_snapshot and try again.", nil)
				}
				elemObjID = childObj
			}
		} else if info.Kind == "link" && op == "download" {
			c.releaseObject(ps.SessionID, rawObj)
			directURL = info.Href
		} else {
			c.releaseObject(ps.SessionID, rawObj)
			return nil, errs.New("MEDIA_TARGET_INVALID", "The selected element is not a video, audio, player container, or media link.", "Select a video or audio ref from browser_snapshot or omit ref to match media on the page.", nil)
		}
	} else if args.URL != "" && op == "download" {
		base, _ := url.Parse(ps.currentURL())
		parsed, err := url.Parse(args.URL)
		if err != nil {
			return nil, errs.New("MEDIA_URL_INVALID", "Media URL is not valid.", "Provide a valid http, https, blob, or data URL.", nil)
		}
		if base != nil {
			parsed = base.ResolveReference(parsed)
		}
		if parsed.Scheme != "http" && parsed.Scheme != "https" && parsed.Scheme != "blob" && parsed.Scheme != "data" {
			return nil, errs.New("MEDIA_URL_INVALID", "Unsupported media URL protocol: "+parsed.Scheme+":", "Provide an http, https, blob, or data URL.", nil)
		}
		directURL = parsed.String()
	} else {
		// Find matching media element by index across frames using a parallel count-then-fetch lookup.
		if args.Index < 0 {
			return nil, errs.New("MEDIA_NOT_FOUND", "No matching video or audio element was found on the page.", "Inspect the page with browser_snapshot or pass a direct media url.", nil)
		}
		frames := ps.orderedFrames()
		if len(frames) == 0 {
			frames = []FrameInfo{{ID: ps.mainFrameID}}
		}
		if len(frames) > 25 {
			frames = frames[:25]
		}
		optsJSON, _ := json.Marshal(map[string]any{"mediaType": mediaType})
		countExpr := "(" + media.CountFrameMediaElementsJS + ")(" + string(optsJSON) + ")"

		// Phase 1: Count matching media elements per frame in parallel without creating RemoteObject handles.
		counts := make([]int, len(frames))
		runBoundedFrameWorkers(ctx, len(frames), maxSnapshotFrameWorkers, func(i int) {
			fctx := ctx
			var cancel context.CancelFunc
			if i > 0 {
				fctx, cancel = context.WithTimeout(ctx, 1500*time.Millisecond)
			} else if c.Config.ActionTimeout > 0 {
				fctx, cancel = context.WithTimeout(ctx, time.Duration(c.Config.ActionTimeout)*time.Millisecond)
			}
			rawCnt, _, ferr := c.evalInFrame(fctx, ps, frames[i].ID, countExpr, true, false, "")
			if cancel != nil {
				cancel()
			}
			if ferr != nil {
				return
			}
			var cnt int
			if json.Unmarshal(rawCnt, &cnt) == nil && cnt > 0 {
				counts[i] = cnt
			}
		})

		// Phase 2: Walk per-frame counts in exact orderedFrames() order and fetch only the winning element.
		remaining := args.Index
		targetIdx := -1
		localOffset := 0
		for i, cnt := range counts {
			if remaining < cnt {
				targetIdx = i
				localOffset = remaining
				break
			}
			remaining -= cnt
		}
		if targetIdx >= 0 {
			findOptsJSON, _ := json.Marshal(map[string]any{"mediaType": mediaType, "index": localOffset})
			findExpr := "(" + media.FindFrameMediaElementAtJS + ")(" + string(findOptsJSON) + ")"
			fctx := ctx
			var cancel context.CancelFunc
			if targetIdx > 0 {
				fctx, cancel = context.WithTimeout(ctx, 1500*time.Millisecond)
			} else if c.Config.ActionTimeout > 0 {
				fctx, cancel = context.WithTimeout(ctx, time.Duration(c.Config.ActionTimeout)*time.Millisecond)
			}
			_, itemObj, ferr := c.evalInFrame(fctx, ps, frames[targetIdx].ID, findExpr, false, false, "chrome-control-target")
			if cancel != nil {
				cancel()
			}
			if ferr == nil && itemObj != "" {
				elemObjID = itemObj
				elemFrameID = frames[targetIdx].ID
			}
		}
		if elemObjID == "" {
			return nil, errs.New("MEDIA_NOT_FOUND", "No matching video or audio element was found on the page.", "Inspect the page with browser_snapshot or pass a direct media url.", nil)
		}
	}

	recordClip := func() (map[string]any, error) {
		if elemObjID == "" {
			return nil, errs.New("MEDIA_ELEMENT_REQUIRED", "Recording requires a video or audio element on the page.", "Omit url or pass a video or audio ref from browser_snapshot.", nil)
		}
		durMS := args.DurationMS
		if durMS <= 0 {
			durMS = 5000
		}
		playIfPaused := args.PlayIfPaused == nil || *args.PlayIfPaused
		if err := c.NoteInput("media", id); err != nil {
			return nil, err
		}
		rTimeout := time.Duration(durMS+5000) * time.Millisecond
		if at := time.Duration(c.Config.ActionTimeout) * time.Millisecond; at > rTimeout {
			rTimeout = at
		}
		rctx, cancel := context.WithTimeout(ctx, rTimeout)
		defer cancel()
		rawRec, _, err := c.callOnObject(rctx, ps.SessionID, elemObjID, media.RecordElementMediaJS, []any{map[string]any{
			"durationMs":   durMS,
			"maxBytes":     media.MaxMediaBytes,
			"playIfPaused": playIfPaused,
			"audioOnly":    args.AudioOnly,
		}}, true, true, "")
		if err != nil {
			return nil, err
		}
		var rec struct {
			OK          bool     `json:"ok"`
			Code        string   `json:"code"`
			Message     string   `json:"message"`
			MimeType    string   `json:"mime_type"`
			Bytes       int      `json:"bytes"`
			DataBase64  string   `json:"data_base64"`
			CurrentTime float64  `json:"current_time"`
			Duration    *float64 `json:"duration"`
		}
		if err := json.Unmarshal(rawRec, &rec); err != nil || !rec.OK {
			code := rec.Code
			if code == "" {
				code = "MEDIA_RECORD_FAILED"
			}
			msg := rec.Message
			if msg == "" {
				msg = "Failed to record media stream."
			}
			return nil, errs.New(code, msg, "Ensure the media element can play without cross-origin restrictions, or pass a direct media URL for download.", nil)
		}
		c.SetOutcomeExecuted()
		buf, err := base64.StdEncoding.DecodeString(rec.DataBase64)
		if err != nil {
			return nil, err
		}
		outPath, err := writeMediaFile(rec.MimeType, "", buf)
		if err != nil {
			return nil, err
		}
		return map[string]any{
			"tab_id":       id,
			"url":          ps.currentURL(),
			"method":       "record",
			"path":         outPath,
			"mime_type":    rec.MimeType,
			"bytes":        len(buf),
			"duration_ms":  durMS,
			"current_time": rec.CurrentTime,
			"duration":     rec.Duration,
		}, nil
	}

	if op == "control" {
		if args.ControlAction == "seek" && args.CurrentTime == nil {
			return nil, errs.New("MEDIA_ARGUMENTS_INVALID", `Provide current_time when control_action is "seek".`, "Pass current_time in seconds.", nil)
		}
		if args.ControlAction == "rate" && args.PlaybackRate == nil {
			return nil, errs.New("MEDIA_ARGUMENTS_INVALID", `Provide playback_rate when control_action is "rate".`, "Pass playback_rate (for example 1.5).", nil)
		}
		if err := c.NoteInput("media", id); err != nil {
			return nil, err
		}
		opts := map[string]any{}
		if args.ControlAction != "" {
			opts["controlAction"] = args.ControlAction
		}
		if args.CurrentTime != nil {
			opts["currentTime"] = *args.CurrentTime
		}
		if args.Muted != nil {
			opts["muted"] = *args.Muted
		}
		if args.PlaybackRate != nil {
			opts["playbackRate"] = *args.PlaybackRate
		}
		rawState, _, err := c.callOnObject(ctx, ps.SessionID, elemObjID, media.ControlElementMediaJS, []any{opts}, true, true, "")
		if err != nil {
			return nil, err
		}
		c.SetOutcomeExecuted()
		var state map[string]any
		_ = json.Unmarshal(rawState, &state)
		return map[string]any{"tab_id": id, "url": ps.currentURL(), "executed": true, "media": state}, nil
	}

	if op == "record" {
		return recordClip()
	}

	if op == "download" {
		mode := args.Mode
		if mode == "" {
			mode = "auto"
		}
		if mode == "record" {
			return recordClip()
		}
		var meta map[string]any
		mediaURL := directURL
		if elemObjID != "" {
			if rawMeta, _, merr := c.callOnObject(ctx, ps.SessionID, elemObjID, media.InspectElementMediaJS, nil, true, false, ""); merr == nil {
				_ = json.Unmarshal(rawMeta, &meta)
				if mediaURL == "" {
					mediaURL, _ = meta["src"].(string)
				}
			}
		}
		if mediaURL == "" {
			if elemObjID != "" && mode == "auto" {
				return recordClip()
			}
			return nil, errs.New("MEDIA_URL_MISSING", "The media element has no downloadable source URL.", `Use operation: "record" to capture live playback from the element.`, nil)
		}

		attachTracks := func(out map[string]any) map[string]any {
			if meta != nil {
				if tr, ok := meta["tracks"].([]any); ok && len(tr) > 0 {
					out["tracks"] = tr
				}
			}
			return out
		}

		if strings.HasPrefix(mediaURL, "data:") {
			buf, mimeType, err := media.ParseDataURL(mediaURL, media.MaxMediaBytes)
			if err != nil {
				return nil, err
			}
			outPath, err := writeMediaFile(mimeType, "", buf)
			if err != nil {
				return nil, err
			}
			return attachTracks(map[string]any{
				"tab_id":    id,
				"url":       ps.currentURL(),
				"media_url": truncateString(mediaURL, 200),
				"method":    "data",
				"path":      outPath,
				"mime_type": mimeType,
				"bytes":     len(buf),
			}), nil
		}

		fetchInPage := func() (buf []byte, mimeType string, sizeExceeded bool, fetchErr string, ok bool) {
			fJSON, _ := json.Marshal(map[string]any{"mediaUrl": mediaURL, "maxBytes": media.MaxMediaBytes})
			expr := "(" + media.FetchMediaInPageJS + ")(" + string(fJSON) + ")"
			raw, _, err := c.evalInFrame(ctx, ps, elemFrameID, expr, true, true, "")
			if err != nil {
				return nil, "", false, err.Error(), false
			}
			var pr struct {
				OK           bool   `json:"ok"`
				SizeExceeded bool   `json:"size_exceeded"`
				MimeType     string `json:"mime_type"`
				DataBase64   string `json:"data_base64"`
				Error        string `json:"error"`
			}
			if err := json.Unmarshal(raw, &pr); err != nil {
				return nil, "", false, err.Error(), false
			}
			if !pr.OK {
				return nil, "", pr.SizeExceeded, pr.Error, false
			}
			b, err := base64.StdEncoding.DecodeString(pr.DataBase64)
			if err != nil {
				return nil, "", false, err.Error(), false
			}
			return b, pr.MimeType, false, "", true
		}

		if strings.HasPrefix(mediaURL, "blob:") {
			if mode == "fetch" {
				return nil, errs.New("MEDIA_MODE_INVALID", "Blob URLs can only be fetched inside the browser page or recorded.", `Use mode: "auto", mode: "page", or operation: "record".`, nil)
			}
			buf, mimeType, sizeExceeded, fetchErr, ok := fetchInPage()
			if ok {
				outPath, err := writeMediaFile(mimeType, mediaURL, buf)
				if err != nil {
					return nil, err
				}
				return attachTracks(map[string]any{
					"tab_id":    id,
					"url":       ps.currentURL(),
					"media_url": mediaURL,
					"method":    "page",
					"path":      outPath,
					"mime_type": mimeType,
					"bytes":     len(buf),
				}), nil
			}
			if elemObjID != "" && mode == "auto" {
				return recordClip()
			}
			if sizeExceeded {
				return nil, errs.New("MEDIA_SIZE_LIMIT", "Media file exceeds the 50 MiB download limit.", `Use operation: "record" with a bounded duration_ms to capture a shorter clip.`, nil)
			}
			if fetchErr == "" {
				fetchErr = "Could not download blob media URL."
			}
			return nil, errs.New("MEDIA_DOWNLOAD_FAILED", fetchErr, `Use operation: "record" to capture MediaSource or live playback.`, nil)
		}

		var buf []byte
		var mimeType, methodUsed string
		if mode == "page" || mode == "auto" {
			b, mt, sizeExceeded, fetchErr, ok := fetchInPage()
			if ok {
				buf, mimeType, methodUsed = b, mt, "page"
			} else if sizeExceeded {
				return nil, errs.New("MEDIA_SIZE_LIMIT", "Media file exceeds the 50 MiB download limit.", `Use operation: "record" with a bounded duration_ms to capture a shorter clip.`, nil)
			} else if mode == "page" {
				return nil, errs.New("MEDIA_DOWNLOAD_FAILED", "In-page media fetch failed: "+fetchErr, `Try mode: "auto" or mode: "fetch" for cross-origin media, or operation: "record".`, nil)
			}
		}
		if buf == nil {
			timeoutMS := minInt(20000, maxInt(2000, c.Config.RequestTimeout-2000))
			b, mt, err := media.FetchMediaHTTPWithOptions(ctx, mediaURL, ps.currentURL(), time.Duration(timeoutMS)*time.Millisecond, media.MaxMediaBytes, media.FetchOptions{
				AllowLocalHTTP: c.Config.AllowLocalHTTP,
			})
			if err != nil {
				return nil, err
			}
			buf, mimeType, methodUsed = b, mt, "fetch"
		}
		outPath, err := writeMediaFile(mimeType, mediaURL, buf)
		if err != nil {
			return nil, err
		}
		return attachTracks(map[string]any{
			"tab_id":    id,
			"url":       ps.currentURL(),
			"media_url": mediaURL,
			"method":    methodUsed,
			"path":      outPath,
			"mime_type": mimeType,
			"bytes":     len(buf),
		}), nil
	}

	return nil, errs.New("MEDIA_OPERATION_INVALID", "Unknown media operation: "+op, "Use download, record, inspect, or control.", nil)
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}
