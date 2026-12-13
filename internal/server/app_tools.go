package server

import (
	"context"
	"strings"

	"github.com/rendoarsandi/chrome-control/internal/android"
	"github.com/rendoarsandi/chrome-control/internal/browser"
	"github.com/rendoarsandi/chrome-control/internal/errs"
	"github.com/rendoarsandi/chrome-control/internal/mcp"
)

func appWaitForSchema() map[string]any {
	return map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"description":          "Optional post-action Android UI wait condition.",
		"properties": map[string]any{
			"text":           map[string]any{"type": "string", "maxLength": 200},
			"text_absent":    map[string]any{"type": "string", "maxLength": 200},
			"resource_id":    map[string]any{"type": "string", "maxLength": 200},
			"package":        map[string]any{"type": "string", "maxLength": 200},
			"package_absent": map[string]any{"type": "string", "maxLength": 200},
			"timeout_ms":     map[string]any{"type": "integer", "minimum": 100, "maximum": 25000, "default": 8000},
		},
	}
}

func addAppObserveProps(props map[string]any) map[string]any {
	props["snapshot"] = map[string]any{
		"type":        "boolean",
		"default":     true,
		"description": "Set false to skip re-dumping the Android UI tree after this action (faster when chaining actions).",
	}
	props["wait_for"] = appWaitForSchema()
	props["include_screenshot"] = map[string]any{"type": "boolean"}
	props["annotate_screenshot"] = map[string]any{"type": "boolean"}
	return props
}

func parseAppWaitFor(args map[string]any) (*android.WaitOptions, error) {
	raw, ok := args["wait_for"]
	if !ok || raw == nil {
		return nil, nil
	}
	m, ok := raw.(map[string]any)
	if !ok {
		return nil, errs.New("INVALID_ARGUMENTS", "wait_for must be an object.", "Pass wait_for with text, text_absent, resource_id, package, or package_absent.", nil)
	}
	w := &android.WaitOptions{
		Text:          strVal(m, "text"),
		TextAbsent:    strVal(m, "text_absent"),
		ResourceID:    strVal(m, "resource_id"),
		Package:       strVal(m, "package"),
		PackageAbsent: strVal(m, "package_absent"),
		TimeoutMS:     argInt(m, "timeout_ms", 8000),
	}
	if w.Text == "" && w.TextAbsent == "" && w.ResourceID == "" && w.Package == "" && w.PackageAbsent == "" {
		return nil, errs.New("INVALID_ARGUMENTS", "wait_for requires at least one condition.", "Set text, text_absent, resource_id, package, or package_absent.", nil)
	}
	return w, nil
}

func argIntPtr(args map[string]any, key string) *int {
	v, ok := args[key]
	if !ok || v == nil {
		return nil
	}
	switch n := v.(type) {
	case int:
		return &n
	case int64:
		i := int(n)
		return &i
	case float64:
		i := int(n)
		return &i
	}
	return nil
}

func appResultWithScreenshot(value map[string]any, cap android.ScreenshotCapture) mcp.ToolResult {
	res := okResult(value)
	if cap.Err != nil {
		res.StructuredContent["screenshot_error"] = errs.Describe(cap.Err)
		return res
	}
	res.Content = append(res.Content, mcp.ContentItem{
		Type:     "image",
		Data:     cap.Data,
		MimeType: "image/jpeg",
	})
	return res
}

func (a *App) appObservedResult(ctx context.Context, args map[string]any, value map[string]any) mcp.ToolResult {
	if cap, ok := android.ExtractObservedScreenshot(value); ok {
		return appResultWithScreenshot(value, cap)
	}
	res := okResult(value)
	if !argBool(args, "include_screenshot", false) {
		return res
	}
	data, _, err := a.android.Screenshot(ctx, android.ScreenshotOptions{
		Annotate: argBool(args, "annotate_screenshot", false),
	})
	if err != nil {
		res.StructuredContent["screenshot_error"] = errs.Describe(err)
		return res
	}
	res.Content = append(res.Content, mcp.ContentItem{
		Type:     "image",
		Data:     data,
		MimeType: "image/jpeg",
	})
	return res
}

func (a *App) registerAppTools() {
	a.register(
		"app_status",
		"Check Android ADB connectivity, screen size, wake/lock state, and foreground app/activity (works even when Chrome is closed). Supply android_serial or reconnect to switch or repair ADB wireless connections.",
		objSchema(map[string]any{
			"reconnect":      map[string]any{"type": "boolean", "default": false},
			"android_serial": map[string]any{"type": "string", "minLength": 1, "maxLength": 200, "description": "Explicit authorized ADB serial or wireless debugging IP:port."},
		}),
		false, false, true, false,
		func(ctx context.Context, _ *browser.BrowserController, args map[string]any) (mcp.ToolResult, error) {
			serial := strVal(args, "android_serial")
			val, err := a.android.Status(ctx, android.StatusOptions{
				Reconnect:     argBool(args, "reconnect", false),
				AndroidSerial: serial,
			})
			if err != nil {
				return mcp.ToolResult{}, err
			}
			if rs := a.android.ResolvedSerial(); rs != "" {
				a.mu.Lock()
				if serial != "" || (a.cfg.Serial != "" && a.cfg.Serial != rs) {
					a.cfg.Serial = rs
				}
				a.mu.Unlock()
			}
			return okResult(val), nil
		},
	)

	a.register(
		"app_snapshot",
		"Dump the current Android screen's accessibility UI hierarchy via uiautomator and return compact or JSON elements with refs (a1, a2, ...), labels, resource IDs, flags, and foreground package/activity.",
		objSchema(map[string]any{
			"format":              map[string]any{"type": "string", "enum": []string{"compact", "json"}, "description": "compact (default) returns token-efficient elements_text; json returns structured elements[]."},
			"compact":             map[string]any{"type": "boolean", "description": "Shorthand for format: \"compact\"."},
			"filter":              map[string]any{"type": "string", "maxLength": 200, "description": "Optional case-insensitive substring filter matching text, content_desc, resource_id, or class."},
			"interactive_only":    map[string]any{"type": "boolean", "default": false, "description": "Return only clickable, editable, checkable, or scrollable elements."},
			"include_bounds":      map[string]any{"type": "boolean", "default": false, "description": "Include pixel bounds @[x,y,wxh] in compact output."},
			"max_elements":        map[string]any{"type": "integer", "minimum": 1, "maximum": 400, "default": 150},
			"include_screenshot":  map[string]any{"type": "boolean"},
			"annotate_screenshot": map[string]any{"type": "boolean"},
		}),
		false, false, true, false,
		func(ctx context.Context, _ *browser.BrowserController, args map[string]any) (mcp.ToolResult, error) {
			fmtOpt := strVal(args, "format")
			if argBool(args, "compact", false) {
				fmtOpt = "compact"
			}
			snapOpts := android.SnapshotOptions{
				Format:          fmtOpt,
				Filter:          strVal(args, "filter"),
				InteractiveOnly: argBool(args, "interactive_only", false),
				IncludeBounds:   argBool(args, "include_bounds", false),
				MaxElements:     argInt(args, "max_elements", 150),
			}
			if argBool(args, "include_screenshot", false) {
				val, cap, err := a.android.SnapshotWithScreenshot(ctx, snapOpts, android.ScreenshotOptions{
					Annotate: argBool(args, "annotate_screenshot", false),
				})
				if err != nil {
					return mcp.ToolResult{}, err
				}
				return appResultWithScreenshot(val, cap), nil
			}
			val, err := a.android.Snapshot(ctx, snapOpts)
			if err != nil {
				return mcp.ToolResult{}, err
			}
			return okResult(val), nil
		},
	)

	a.register(
		"app_screenshot",
		"Capture the Android device screen as a JPEG image (via ADB screencap). Set annotate: true to draw Set-of-Marks numbered ref boxes (a1, a2, ...) from app_snapshot.",
		objSchema(map[string]any{
			"max_dim":  map[string]any{"type": "integer", "minimum": 200, "maximum": 4096, "default": 1280, "description": "Maximum width or height in pixels (default 1280)."},
			"annotate": map[string]any{"type": "boolean", "default": false, "description": "Draw numbered ref overlays (a1, a2, ...) onto the screenshot."},
		}),
		false, false, true, false,
		func(ctx context.Context, _ *browser.BrowserController, args map[string]any) (mcp.ToolResult, error) {
			data, meta, err := a.android.Screenshot(ctx, android.ScreenshotOptions{
				MaxDim:   argInt(args, "max_dim", 1280),
				Annotate: argBool(args, "annotate", false),
			})
			if err != nil {
				return mcp.ToolResult{}, err
			}
			res := okResult(meta)
			res.Content = append(res.Content, mcp.ContentItem{
				Type:     "image",
				Data:     data,
				MimeType: "image/jpeg",
			})
			return res, nil
		},
	)

	a.register(
		"app_tap",
		"Tap or long-press an Android UI element by snapshot ref (a1, a2, ...), visible text/content_desc, resource_id, or explicit screen pixel coordinates (x, y).",
		objSchema(addAppObserveProps(map[string]any{
			"ref":         map[string]any{"type": "string", "maxLength": 32, "description": "Element ref from the latest app_snapshot, e.g. a1."},
			"text":        map[string]any{"type": "string", "maxLength": 200, "description": "Tap element matching text or content_desc."},
			"resource_id": map[string]any{"type": "string", "maxLength": 200, "description": "Tap element matching Android resource-id (full or short ID)."},
			"x":           map[string]any{"type": "integer", "minimum": 0, "maximum": 10000},
			"y":           map[string]any{"type": "integer", "minimum": 0, "maximum": 10000},
			"long_press":  map[string]any{"type": "boolean", "default": false},
			"duration_ms": map[string]any{"type": "integer", "minimum": 100, "maximum": 5000, "default": 700, "description": "Duration for long_press in milliseconds."},
			"tap_count":   map[string]any{"type": "integer", "minimum": 1, "maximum": 3, "default": 1},
		})),
		false, true, false, true,
		func(ctx context.Context, _ *browser.BrowserController, args map[string]any) (mcp.ToolResult, error) {
			wf, err := parseAppWaitFor(args)
			if err != nil {
				return mcp.ToolResult{}, err
			}
			val, err := a.android.Tap(ctx, android.TapOptions{
				Ref:                strVal(args, "ref"),
				Text:               strVal(args, "text"),
				ResourceID:         strVal(args, "resource_id"),
				X:                  argIntPtr(args, "x"),
				Y:                  argIntPtr(args, "y"),
				LongPress:          argBool(args, "long_press", false),
				DurationMS:         argInt(args, "duration_ms", 700),
				TapCount:           argInt(args, "tap_count", 1),
				WaitFor:            wf,
				IncludeSnapshot:    argBool(args, "snapshot", true),
				IncludeScreenshot:  argBool(args, "include_screenshot", false),
				AnnotateScreenshot: argBool(args, "annotate_screenshot", false),
			})
			if err != nil {
				return mcp.ToolResult{}, err
			}
			return a.appObservedResult(ctx, args, val), nil
		},
	)

	a.register(
		"app_swipe",
		"Swipe or scroll on the Android screen by direction (up scrolls down, down scrolls up, left, right — optionally inside a ref container) or explicit pixel coordinates (x1, y1, x2, y2).",
		objSchema(addAppObserveProps(map[string]any{
			"direction":   map[string]any{"type": "string", "enum": []string{"up", "down", "left", "right"}, "description": "Finger swipe direction: up scrolls content down, down scrolls content up."},
			"ref":         map[string]any{"type": "string", "maxLength": 32, "description": "Optional scrollable container ref from app_snapshot."},
			"distance":    map[string]any{"type": "number", "minimum": 0.1, "maximum": 0.9, "default": 0.55, "description": "Fraction of screen/container size to swipe."},
			"x1":          map[string]any{"type": "integer", "minimum": 0, "maximum": 10000},
			"y1":          map[string]any{"type": "integer", "minimum": 0, "maximum": 10000},
			"x2":          map[string]any{"type": "integer", "minimum": 0, "maximum": 10000},
			"y2":          map[string]any{"type": "integer", "minimum": 0, "maximum": 10000},
			"duration_ms": map[string]any{"type": "integer", "minimum": 50, "maximum": 5000, "default": 300},
		})),
		false, true, false, false,
		func(ctx context.Context, _ *browser.BrowserController, args map[string]any) (mcp.ToolResult, error) {
			wf, err := parseAppWaitFor(args)
			if err != nil {
				return mcp.ToolResult{}, err
			}
			val, err := a.android.Swipe(ctx, android.SwipeOptions{
				Direction:          strVal(args, "direction"),
				Ref:                strVal(args, "ref"),
				Distance:           argFloat(args, "distance", 0.55),
				X1:                 argIntPtr(args, "x1"),
				Y1:                 argIntPtr(args, "y1"),
				X2:                 argIntPtr(args, "x2"),
				Y2:                 argIntPtr(args, "y2"),
				DurationMS:         argInt(args, "duration_ms", 300),
				WaitFor:            wf,
				IncludeSnapshot:    argBool(args, "snapshot", true),
				IncludeScreenshot:  argBool(args, "include_screenshot", false),
				AnnotateScreenshot: argBool(args, "annotate_screenshot", false),
			})
			if err != nil {
				return mcp.ToolResult{}, err
			}
			return a.appObservedResult(ctx, args, val), nil
		},
	)

	a.register(
		"app_type",
		"Type printable ASCII text into the focused Android input field (or tap ref first). Supports clear, newlines, tabs, and press_enter.",
		objSchema(addAppObserveProps(map[string]any{
			"text":        map[string]any{"type": "string", "maxLength": 2000},
			"ref":         map[string]any{"type": "string", "maxLength": 32, "description": "Optional EditText ref to tap before typing."},
			"clear":       map[string]any{"type": "boolean", "default": false, "description": "Select all and clear existing field text before typing."},
			"press_enter": map[string]any{"type": "boolean", "default": false},
		}), "text"),
		false, true, false, true,
		func(ctx context.Context, _ *browser.BrowserController, args map[string]any) (mcp.ToolResult, error) {
			txt, ok := argString(args, "text")
			if !ok {
				return mcp.ToolResult{}, errs.New("INVALID_ARGUMENTS", "text is required.", "Provide text to type.", nil)
			}
			wf, err := parseAppWaitFor(args)
			if err != nil {
				return mcp.ToolResult{}, err
			}
			val, err := a.android.Type(ctx, android.TypeOptions{
				Ref:                strVal(args, "ref"),
				Text:               txt,
				Clear:              argBool(args, "clear", false),
				PressEnter:         argBool(args, "press_enter", false),
				WaitFor:            wf,
				IncludeSnapshot:    argBool(args, "snapshot", true),
				IncludeScreenshot:  argBool(args, "include_screenshot", false),
				AnnotateScreenshot: argBool(args, "annotate_screenshot", false),
			})
			if err != nil {
				return mcp.ToolResult{}, err
			}
			return a.appObservedResult(ctx, args, val), nil
		},
	)

	a.register(
		"app_key",
		"Press an Android hardware, navigation, or system key (back, home, recents, enter, tab, delete, wakeup, sleep, power, volume_up, volume_down, notifications, quick_settings, or KEYCODE_*).",
		objSchema(addAppObserveProps(map[string]any{
			"key":        map[string]any{"type": "string", "minLength": 1, "maxLength": 64},
			"long_press": map[string]any{"type": "boolean", "default": false},
		}), "key"),
		false, true, false, true,
		func(ctx context.Context, _ *browser.BrowserController, args map[string]any) (mcp.ToolResult, error) {
			wf, err := parseAppWaitFor(args)
			if err != nil {
				return mcp.ToolResult{}, err
			}
			val, err := a.android.Key(ctx, android.KeyOptions{
				Key:                strVal(args, "key"),
				LongPress:          argBool(args, "long_press", false),
				WaitFor:            wf,
				IncludeSnapshot:    argBool(args, "snapshot", true),
				IncludeScreenshot:  argBool(args, "include_screenshot", false),
				AnnotateScreenshot: argBool(args, "annotate_screenshot", false),
			})
			if err != nil {
				return mcp.ToolResult{}, err
			}
			return a.appObservedResult(ctx, args, val), nil
		},
	)

	a.register(
		"app_manage",
		"Manage Android apps: launch a package/activity, open a URI/deep link (open_uri), force-stop a package (stop), list installed packages (list), or inspect the foreground app (current).",
		objSchema(addAppObserveProps(map[string]any{
			"operation":      map[string]any{"type": "string", "enum": []string{"launch", "stop", "list", "current", "open_uri"}},
			"package":        map[string]any{"type": "string", "maxLength": 200, "description": "Android package name (e.g. com.whatsapp, com.android.settings)."},
			"activity":       map[string]any{"type": "string", "maxLength": 250, "description": "Optional activity component for launch."},
			"uri":            map[string]any{"type": "string", "maxLength": 2048, "description": "URI or deep link for open_uri."},
			"filter":         map[string]any{"type": "string", "maxLength": 200, "description": "Substring filter for list."},
			"include_system": map[string]any{"type": "boolean", "default": false, "description": "Include system packages in list (default lists user-installed packages)."},
		}), "operation"),
		false, true, false, true,
		func(ctx context.Context, _ *browser.BrowserController, args map[string]any) (mcp.ToolResult, error) {
			op := strings.ToLower(strVal(args, "operation"))
			wf, err := parseAppWaitFor(args)
			if err != nil {
				return mcp.ToolResult{}, err
			}
			// Default snapshot=true for launch/open_uri, false for stop/list/current unless explicitly requested.
			defaultSnap := op == "launch" || op == "open_uri"
			val, err := a.android.Manage(ctx, android.ManageOptions{
				Operation:          op,
				Package:            strVal(args, "package"),
				Activity:           strVal(args, "activity"),
				URI:                strVal(args, "uri"),
				Filter:             strVal(args, "filter"),
				IncludeSystem:      argBool(args, "include_system", false),
				WaitFor:            wf,
				IncludeSnapshot:    argBool(args, "snapshot", defaultSnap),
				IncludeScreenshot:  argBool(args, "include_screenshot", false),
				AnnotateScreenshot: argBool(args, "annotate_screenshot", false),
			})
			if err != nil {
				return mcp.ToolResult{}, err
			}
			return a.appObservedResult(ctx, args, val), nil
		},
	)

	a.register(
		"app_wait",
		"Wait for an Android UI condition (text, text_absent, resource_id, package, package_absent) or a bounded delay in milliseconds.",
		objSchema(map[string]any{
			"text":                map[string]any{"type": "string", "maxLength": 200},
			"text_absent":         map[string]any{"type": "string", "maxLength": 200},
			"resource_id":         map[string]any{"type": "string", "maxLength": 200},
			"package":             map[string]any{"type": "string", "maxLength": 200},
			"package_absent":      map[string]any{"type": "string", "maxLength": 200},
			"milliseconds":        map[string]any{"type": "integer", "minimum": 0, "maximum": 5000, "default": 500},
			"timeout_ms":          map[string]any{"type": "integer", "minimum": 100, "maximum": 25000, "default": 8000},
			"include_screenshot":  map[string]any{"type": "boolean"},
			"annotate_screenshot": map[string]any{"type": "boolean"},
		}),
		false, false, true, false,
		func(ctx context.Context, _ *browser.BrowserController, args map[string]any) (mcp.ToolResult, error) {
			val, err := a.android.Wait(ctx, android.WaitOptions{
				Text:               strVal(args, "text"),
				TextAbsent:         strVal(args, "text_absent"),
				ResourceID:         strVal(args, "resource_id"),
				Package:            strVal(args, "package"),
				PackageAbsent:      strVal(args, "package_absent"),
				MS:                 argInt(args, "milliseconds", 500),
				TimeoutMS:          argInt(args, "timeout_ms", 8000),
				IncludeScreenshot:  argBool(args, "include_screenshot", false),
				AnnotateScreenshot: argBool(args, "annotate_screenshot", false),
			})
			if err != nil {
				return mcp.ToolResult{}, err
			}
			return a.appObservedResult(ctx, args, val), nil
		},
	)

	a.register(
		"app_batch",
		"Run up to 10 sequential Android actions (tap, swipe, type, key, launch, open_uri, stop, wait) and capture ONE final UI snapshot (much faster than separate uiautomator dumps).",
		objSchema(addAppObserveProps(map[string]any{
			"actions": map[string]any{
				"type":     "array",
				"minItems": 1,
				"maxItems": 10,
				"items": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"action":      map[string]any{"type": "string", "enum": []string{"tap", "swipe", "type", "key", "launch", "open_uri", "stop", "wait"}},
						"ref":         map[string]any{"type": "string", "maxLength": 32},
						"text":        map[string]any{"type": "string", "maxLength": 2000},
						"resource_id": map[string]any{"type": "string", "maxLength": 200},
						"x":           map[string]any{"type": "integer"},
						"y":           map[string]any{"type": "integer"},
						"x1":          map[string]any{"type": "integer"},
						"y1":          map[string]any{"type": "integer"},
						"x2":          map[string]any{"type": "integer"},
						"y2":          map[string]any{"type": "integer"},
						"direction":   map[string]any{"type": "string", "enum": []string{"up", "down", "left", "right"}},
						"distance":    map[string]any{"type": "number"},
						"duration_ms": map[string]any{"type": "integer"},
						"long_press":  map[string]any{"type": "boolean"},
						"tap_count":   map[string]any{"type": "integer"},
						"clear":       map[string]any{"type": "boolean"},
						"press_enter": map[string]any{"type": "boolean"},
						"key":         map[string]any{"type": "string"},
						"package":     map[string]any{"type": "string"},
						"activity":    map[string]any{"type": "string"},
						"uri":         map[string]any{"type": "string"},
						"milliseconds": map[string]any{"type": "integer"},
						"wait_for":    appWaitForSchema(),
					},
					"required": []string{"action"},
				},
			},
		}), "actions"),
		false, true, false, true,
		func(ctx context.Context, _ *browser.BrowserController, args map[string]any) (mcp.ToolResult, error) {
			rawList, ok := args["actions"].([]any)
			if !ok {
				if mapList, ok2 := args["actions"].([]map[string]any); ok2 {
					rawList = make([]any, len(mapList))
					for i, m := range mapList {
						rawList[i] = m
					}
				} else {
					return mcp.ToolResult{}, errs.New("INVALID_ARGUMENTS", "actions must be an array of 1-10 step objects.", "Pass actions: [{action: \"tap\", ref: \"a1\"}, ...].", nil)
				}
			}
			steps := make([]android.BatchStep, 0, len(rawList))
			for _, item := range rawList {
				m, ok := item.(map[string]any)
				if !ok {
					return mcp.ToolResult{}, errs.New("INVALID_ARGUMENTS", "Each action item must be an object.", "Pass valid step objects.", nil)
				}
				step := android.BatchStep{
					Action:     strVal(m, "action"),
					Ref:        strVal(m, "ref"),
					Text:       strVal(m, "text"),
					ResourceID: strVal(m, "resource_id"),
					X:          argIntPtr(m, "x"),
					Y:          argIntPtr(m, "y"),
					X1:         argIntPtr(m, "x1"),
					Y1:         argIntPtr(m, "y1"),
					X2:         argIntPtr(m, "x2"),
					Y2:         argIntPtr(m, "y2"),
					Direction:  strVal(m, "direction"),
					Distance:   argFloat(m, "distance", 0.55),
					DurationMS: argInt(m, "duration_ms", 0),
					LongPress:  argBool(m, "long_press", false),
					TapCount:   argInt(m, "tap_count", 1),
					Clear:      argBool(m, "clear", false),
					PressEnter: argBool(m, "press_enter", false),
					Key:        strVal(m, "key"),
					Package:    strVal(m, "package"),
					Activity:   strVal(m, "activity"),
					URI:        strVal(m, "uri"),
				}
				if step.Action == "wait" {
					if wf, err := parseAppWaitFor(m); err != nil {
						return mcp.ToolResult{}, err
					} else if wf != nil {
						step.Wait = wf
					} else {
						step.Wait = &android.WaitOptions{MS: argInt(m, "milliseconds", 500)}
					}
				}
				steps = append(steps, step)
			}
			wf, err := parseAppWaitFor(args)
			if err != nil {
				return mcp.ToolResult{}, err
			}
			val, err := a.android.Batch(ctx, android.BatchOptions{
				Actions:            steps,
				WaitFor:            wf,
				IncludeSnapshot:    argBool(args, "snapshot", true),
				IncludeScreenshot:  argBool(args, "include_screenshot", false),
				AnnotateScreenshot: argBool(args, "annotate_screenshot", false),
			})
			if err != nil {
				return mcp.ToolResult{}, err
			}
			return a.appObservedResult(ctx, args, val), nil
		},
	)
}
