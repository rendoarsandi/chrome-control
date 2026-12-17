package android

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/png"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rendoarsandi/chrome-control/internal/config"
)

const (
	benchStandardADBRTT = 40 * time.Millisecond
	benchUIDumpRTT      = 200 * time.Millisecond
)

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func newBenchController(b *testing.B, pollMatchOn int32, adbCalls *atomic.Int64, dumpCalls *atomic.Int64) *Controller {
	b.Helper()
	var fgPolls atomic.Int32

	runner := func(ctx context.Context, _ string, args []string) (string, string, error) {
		if adbCalls != nil {
			adbCalls.Add(1)
		}
		joined := strings.Join(args, " ")
		switch {
		case strings.Contains(joined, "uiautomator dump /dev/tty"):
			if dumpCalls != nil {
				dumpCalls.Add(1)
			}
			if err := sleepCtx(ctx, benchUIDumpRTT); err != nil {
				return "", "", err
			}
			return sampleHierarchyXML, "", nil
		case strings.Contains(joined, "wm size"):
			if err := sleepCtx(ctx, benchStandardADBRTT); err != nil {
				return "", "", err
			}
			return "Physical size: 1080x2400\n", "", nil
		case strings.Contains(joined, "dumpsys window displays"):
			if err := sleepCtx(ctx, benchStandardADBRTT); err != nil {
				return "", "", err
			}
			if pollMatchOn > 0 {
				n := fgPolls.Add(1)
				if n < pollMatchOn {
					return "mCurrentFocus=Window{abc u0 com.android.launcher/.Launcher}\n", "", nil
				}
			}
			return "mCurrentFocus=Window{abc u0 com.example.chat/.MainActivity}\n", "", nil
		case strings.Contains(joined, "dumpsys power"):
			if err := sleepCtx(ctx, benchStandardADBRTT); err != nil {
				return "", "", err
			}
			return "mWakefulness=Awake\nmDreamingLockscreen=false\n", "", nil
		default:
			if err := sleepCtx(ctx, benchStandardADBRTT); err != nil {
				return "", "", err
			}
			return "", "", nil
		}
	}

	cfg, _ := config.ReadConfig(func(string) (string, bool) { return "", false })
	ctrl := NewController(cfg, Options{ADBRunner: runner})
	// Pre-populate resolved serial to simulate a warm-serial controller.
	ctrl.mu.Lock()
	ctrl.serial = "SERIAL123"
	ctrl.mu.Unlock()
	return ctrl
}

func BenchmarkControllerStatusWarmSerial(b *testing.B) {
	ctx := context.Background()
	var totalCalls atomic.Int64
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		ctrl := newBenchController(b, 0, &totalCalls, nil)
		if _, err := ctrl.Status(ctx, StatusOptions{}); err != nil {
			b.Fatalf("Status failed: %v", err)
		}
	}
	b.StopTimer()
	b.ReportMetric(float64(totalCalls.Load())/float64(b.N), "adb-calls/op")
}

func BenchmarkControllerSnapshotWarmSerial(b *testing.B) {
	ctx := context.Background()
	var totalCalls atomic.Int64
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		ctrl := newBenchController(b, 0, &totalCalls, nil)
		if _, err := ctrl.Snapshot(ctx, SnapshotOptions{}); err != nil {
			b.Fatalf("Snapshot failed: %v", err)
		}
	}
	b.StopTimer()
	b.ReportMetric(float64(totalCalls.Load())/float64(b.N), "adb-calls/op")
}

func BenchmarkControllerWaitPackageOnlyPoll5(b *testing.B) {
	ctx := context.Background()
	var totalCalls, totalDumps atomic.Int64
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		ctrl := newBenchController(b, 5, &totalCalls, &totalDumps)
		res, err := ctrl.Wait(ctx, WaitOptions{
			Package:   "com.example.chat",
			TimeoutMS: 8000,
		})
		if err != nil || res["matched"] != true {
			b.Fatalf("Wait failed: err=%v res=%+v", err, res)
		}
	}
	b.StopTimer()
	b.ReportMetric(float64(totalCalls.Load())/float64(b.N), "adb-calls/op")
	b.ReportMetric(float64(totalDumps.Load())/float64(b.N), "ui-dumps/op")
}

func newTextWaitBenchController(b *testing.B, pollMatchOn int32, adbCalls, dumpCalls, dumpsysCalls *atomic.Int64) *Controller {
	b.Helper()
	var uiPolls atomic.Int32
	const loadingXML = `<?xml version='1.0' encoding='UTF-8' standalone='yes' ?><hierarchy rotation="0"><node index="0" text="Loading" resource-id="com.example.chat:id/loading" class="android.widget.TextView" package="com.example.chat" bounds="[0,0][540,120]" /></hierarchy>`

	runner := func(ctx context.Context, _ string, args []string) (string, string, error) {
		if adbCalls != nil {
			adbCalls.Add(1)
		}
		joined := strings.Join(args, " ")
		switch {
		case strings.Contains(joined, "uiautomator dump /dev/tty"):
			if dumpCalls != nil {
				dumpCalls.Add(1)
			}
			if err := sleepCtx(ctx, benchUIDumpRTT); err != nil {
				return "", "", err
			}
			if pollMatchOn > 0 && uiPolls.Add(1) < pollMatchOn {
				return loadingXML, "", nil
			}
			return sampleHierarchyXML, "", nil
		case strings.Contains(joined, "wm size"):
			if err := sleepCtx(ctx, benchStandardADBRTT); err != nil {
				return "", "", err
			}
			return "Physical size: 1080x2400\n", "", nil
		case strings.Contains(joined, "dumpsys window displays"):
			if dumpsysCalls != nil {
				dumpsysCalls.Add(1)
			}
			if err := sleepCtx(ctx, benchStandardADBRTT); err != nil {
				return "", "", err
			}
			return "mCurrentFocus=Window{abc u0 com.example.chat/.MainActivity}\n", "", nil
		default:
			if err := sleepCtx(ctx, benchStandardADBRTT); err != nil {
				return "", "", err
			}
			return "", "", nil
		}
	}

	cfg, _ := config.ReadConfig(func(string) (string, bool) { return "", false })
	ctrl := NewController(cfg, Options{ADBRunner: runner})
	ctrl.mu.Lock()
	ctrl.serial = "SERIAL123"
	ctrl.mu.Unlock()
	return ctrl
}

func BenchmarkControllerWaitTextPoll5(b *testing.B) {
	ctx := context.Background()
	var totalCalls, totalDumps, totalDumpsys atomic.Int64
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		ctrl := newTextWaitBenchController(b, 5, &totalCalls, &totalDumps, &totalDumpsys)
		res, err := ctrl.Wait(ctx, WaitOptions{
			Text:      "Send",
			TimeoutMS: 8000,
		})
		if err != nil || res["matched"] != true {
			b.Fatalf("Wait failed: err=%v res=%+v", err, res)
		}
	}
	b.StopTimer()
	b.ReportMetric(float64(totalCalls.Load())/float64(b.N), "adb-calls/op")
	b.ReportMetric(float64(totalDumps.Load())/float64(b.N), "ui-dumps/op")
	b.ReportMetric(float64(totalDumpsys.Load())/float64(b.N), "dumpsys-calls/op")
}

func BenchmarkControllerType10LinesTabbed(b *testing.B) {
	ctx := context.Background()
	lines := make([]string, 10)
	for i := range lines {
		lines[i] = "col1\tcol2"
	}
	text := strings.Join(lines, "\n")

	var totalCalls atomic.Int64
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		ctrl := newBenchController(b, 0, &totalCalls, nil)
		if _, err := ctrl.Type(ctx, TypeOptions{
			Text:       text,
			Clear:      true,
			PressEnter: true,
		}); err != nil {
			b.Fatalf("Type failed: %v", err)
		}
	}
	b.StopTimer()
	b.ReportMetric(float64(totalCalls.Load())/float64(b.N), "adb-calls/op")
}

func BenchmarkResizeImageRGBA(b *testing.B) {
	nrgba := image.NewNRGBA(image.Rect(0, 0, 1080, 2400))
	for i := 0; i < len(nrgba.Pix); i += 4 {
		nrgba.Pix[i] = uint8(i)
		nrgba.Pix[i+1] = uint8(i >> 2)
		nrgba.Pix[i+2] = uint8(i >> 4)
		nrgba.Pix[i+3] = 0xff
	}

	rgba := image.NewRGBA(image.Rect(0, 0, 1080, 2400))
	copy(rgba.Pix, nrgba.Pix)

	b.Run("NRGBA_1080x2400_to_576x1280", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for range b.N {
			_ = resizeImageRGBA(nrgba, 576, 1280)
		}
	})

	b.Run("RGBA_1080x2400_to_576x1280", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for range b.N {
			_ = resizeImageRGBA(rgba, 576, 1280)
		}
	})
}

func makeBenchPNG(b *testing.B, w, h int) []byte {
	b.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for i := 0; i < len(img.Pix); i += 4 {
		img.Pix[i] = 40
		img.Pix[i+1] = 90
		img.Pix[i+2] = 180
		img.Pix[i+3] = 255
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		b.Fatalf("encode bench png: %v", err)
	}
	return buf.Bytes()
}

func newVisualBenchController(b *testing.B, pngBytes []byte, failDevTTY bool, adbCalls *atomic.Int64) *Controller {
	b.Helper()
	const (
		simStandardRTT  = 50 * time.Millisecond
		simDumpRTT      = 400 * time.Millisecond
		simScreencapRTT = 300 * time.Millisecond
	)
	runner := func(ctx context.Context, _ string, args []string) (string, string, error) {
		if adbCalls != nil {
			adbCalls.Add(1)
		}
		joined := strings.Join(args, " ")
		switch {
		case strings.Contains(joined, "wm size"):
			if err := sleepCtx(ctx, simStandardRTT); err != nil {
				return "", "", err
			}
			return "Physical size: 1080x2400\n", "", nil
		case strings.Contains(joined, "dumpsys window displays"):
			if err := sleepCtx(ctx, simStandardRTT); err != nil {
				return "", "", err
			}
			return "mCurrentFocus=Window{abc u0 com.example.chat/.MainActivity}\n", "", nil
		default:
			if err := sleepCtx(ctx, simStandardRTT); err != nil {
				return "", "", err
			}
			return "", "", nil
		}
	}
	bytesRunner := func(ctx context.Context, name string, args []string) ([]byte, string, error) {
		if adbCalls != nil {
			adbCalls.Add(1)
		}
		joined := strings.Join(args, " ")
		switch {
		case strings.Contains(joined, "uiautomator dump /dev/tty"):
			if failDevTTY {
				if err := sleepCtx(ctx, simStandardRTT); err != nil {
					return nil, "", err
				}
				return nil, "ERROR: /dev/tty unsupported", errors.New("exit status 1")
			}
			if err := sleepCtx(ctx, simDumpRTT); err != nil {
				return nil, "", err
			}
			return []byte(sampleHierarchyXML), "", nil
		case strings.Contains(joined, "uiautomator dump "+dumpTmpPath):
			if err := sleepCtx(ctx, simDumpRTT); err != nil {
				return nil, "", err
			}
			return []byte(sampleHierarchyXML), "", nil
		case strings.Contains(joined, "screencap -p"):
			if err := sleepCtx(ctx, simScreencapRTT); err != nil {
				return nil, "", err
			}
			return pngBytes, "", nil
		default:
			out, stderr, err := runner(ctx, name, args)
			return []byte(out), stderr, err
		}
	}
	cfg, _ := config.ReadConfig(func(string) (string, bool) { return "", false })
	ctrl := NewController(cfg, Options{ADBRunner: runner, ADBBytesRunner: bytesRunner})
	ctrl.mu.Lock()
	ctrl.serial = "SERIAL123"
	ctrl.screenW = 1080
	ctrl.screenH = 2400
	ctrl.mu.Unlock()
	return ctrl
}

func BenchmarkControllerScreenshotAnnotatedAfterClearRefs(b *testing.B) {
	ctx := context.Background()
	pngBytes := makeBenchPNG(b, 540, 1200)
	var totalCalls atomic.Int64
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		ctrl := newVisualBenchController(b, pngBytes, false, &totalCalls)
		ctrl.ClearRefs()
		if _, _, err := ctrl.Screenshot(ctx, ScreenshotOptions{Annotate: true}); err != nil {
			b.Fatalf("Screenshot failed: %v", err)
		}
	}
	b.StopTimer()
	b.ReportMetric(float64(totalCalls.Load())/float64(b.N), "adb-calls/op")
}

func BenchmarkControllerSnapshotWithScreenshot(b *testing.B) {
	ctx := context.Background()
	pngBytes := makeBenchPNG(b, 540, 1200)
	var totalCalls atomic.Int64
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		ctrl := newVisualBenchController(b, pngBytes, false, &totalCalls)
		if _, cap, err := ctrl.SnapshotWithScreenshot(ctx, SnapshotOptions{}, ScreenshotOptions{Annotate: true}); err != nil || cap.Err != nil {
			b.Fatalf("SnapshotWithScreenshot failed: err=%v capErr=%v", err, cap.Err)
		}
	}
	b.StopTimer()
	b.ReportMetric(float64(totalCalls.Load())/float64(b.N), "adb-calls/op")
}

func BenchmarkControllerTapSnapshotAndScreenshot(b *testing.B) {
	ctx := context.Background()
	pngBytes := makeBenchPNG(b, 540, 1200)
	var totalCalls atomic.Int64
	x, y := 100, 200
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		ctrl := newVisualBenchController(b, pngBytes, false, &totalCalls)
		res, err := ctrl.Tap(ctx, TapOptions{
			X: &x,
			Y: &y,
			ObserveOptions: ObserveOptions{
				IncludeSnapshot:    true,
				IncludeScreenshot:  true,
				AnnotateScreenshot: true,
			},
		})
		if err != nil {
			b.Fatalf("Tap failed: %v", err)
		}
		if cap, ok := ExtractObservedScreenshot(res); !ok || cap.Err != nil {
			b.Fatalf("expected screenshot capture: ok=%v err=%v", ok, cap.Err)
		}
	}
	b.StopTimer()
	b.ReportMetric(float64(totalCalls.Load())/float64(b.N), "adb-calls/op")
}

func BenchmarkControllerDumpUIXMLFallback(b *testing.B) {
	ctx := context.Background()
	var totalCalls atomic.Int64
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		ctrl := newVisualBenchController(b, nil, true, &totalCalls)
		if _, err := ctrl.dumpUIXML(ctx, "SERIAL123"); err != nil {
			b.Fatalf("dumpUIXML fallback failed: %v", err)
		}
	}
	b.StopTimer()
	b.ReportMetric(float64(totalCalls.Load())/float64(b.N), "adb-calls/op")
}

func BenchmarkControllerDumpUIXMLFallbackCached(b *testing.B) {
	ctx := context.Background()
	var totalCalls atomic.Int64
	ctrl := newVisualBenchController(b, nil, true, &totalCalls)
	// Warm up per-serial /dev/tty capability cache once so b.N measures steady-state calls.
	if _, err := ctrl.dumpUIXML(ctx, "SERIAL123"); err != nil {
		b.Fatalf("dumpUIXML warmup failed: %v", err)
	}
	totalCalls.Store(0)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := ctrl.dumpUIXML(ctx, "SERIAL123"); err != nil {
			b.Fatalf("dumpUIXML cached fallback failed: %v", err)
		}
	}
	b.StopTimer()
	b.ReportMetric(float64(totalCalls.Load())/float64(b.N), "adb-calls/op")
}

func makeBenchHierarchyXML(nodeCount int) string {
	var sb strings.Builder
	sb.Grow(nodeCount * 280)
	sb.WriteString(`<?xml version='1.0' encoding='UTF-8' standalone='yes' ?>`)
	sb.WriteString(`<hierarchy rotation="0">`)
	sb.WriteString(`<node index="0" text="" resource-id="com.example.feed:id/root" class="android.widget.FrameLayout" package="com.example.feed" content-desc="" checkable="false" checked="false" clickable="false" enabled="true" focusable="false" focused="false" scrollable="false" long-clickable="false" password="false" selected="false" bounds="[0,0][1080,2400]">`)
	sb.WriteString(`<node index="0" text="" resource-id="com.example.feed:id/list" class="androidx.recyclerview.widget.RecyclerView" package="com.example.feed" content-desc="" checkable="false" checked="false" clickable="false" enabled="true" focusable="true" focused="false" scrollable="true" long-clickable="false" password="false" selected="false" bounds="[0,120][1080,2280]">`)

	// Each feed item adds 4 nodes: a clickable container plus 3 child nodes (title, subtitle, action button).
	remaining := nodeCount - 2
	itemIdx := 0
	for remaining >= 4 {
		y1 := 120 + (itemIdx%20)*100
		y2 := y1 + 96
		fmt.Fprintf(&sb,
			`<node index="%d" text="" resource-id="com.example.feed:id/row_%d" class="android.widget.LinearLayout" package="com.example.feed" content-desc="" checkable="false" checked="false" clickable="true" enabled="true" focusable="true" focused="false" scrollable="false" long-clickable="false" password="false" selected="false" bounds="[0,%d][1080,%d]">`,
			itemIdx, itemIdx, y1, y2,
		)
		fmt.Fprintf(&sb,
			`<node index="0" text="Item %d Title" resource-id="com.example.feed:id/title_%d" class="android.widget.TextView" package="com.example.feed" content-desc="" checkable="false" checked="false" clickable="false" enabled="true" focusable="false" focused="false" scrollable="false" long-clickable="false" password="false" selected="false" bounds="[32,%d][760,%d]" />`,
			itemIdx, itemIdx, y1+8, y1+48,
		)
		fmt.Fprintf(&sb,
			`<node index="1" text="Subtitle details %d" resource-id="com.example.feed:id/sub_%d" class="android.widget.TextView" package="com.example.feed" content-desc="" checkable="false" checked="false" clickable="false" enabled="true" focusable="false" focused="false" scrollable="false" long-clickable="false" password="false" selected="false" bounds="[32,%d][760,%d]" />`,
			itemIdx, itemIdx, y1+50, y2-8,
		)
		fmt.Fprintf(&sb,
			`<node index="2" text="Open" resource-id="com.example.feed:id/open_%d" class="android.widget.Button" package="com.example.feed" content-desc="" checkable="false" checked="false" clickable="true" enabled="true" focusable="true" focused="false" scrollable="false" long-clickable="false" password="false" selected="false" bounds="[800,%d][1048,%d]" />`,
			itemIdx, y1+16, y2-16,
		)
		sb.WriteString(`</node>`)
		itemIdx++
		remaining -= 4
	}
	for i := range remaining {
		fmt.Fprintf(&sb,
			`<node index="%d" text="Extra %d" resource-id="com.example.feed:id/extra_%d" class="android.widget.TextView" package="com.example.feed" content-desc="" checkable="false" checked="false" clickable="false" enabled="true" focusable="false" focused="false" scrollable="false" long-clickable="false" password="false" selected="false" bounds="[32,200][500,260]" />`,
			i, i, i,
		)
	}
	sb.WriteString(`</node></node></hierarchy>`)
	return sb.String()
}

func BenchmarkParseBounds(b *testing.B) {
	inputs := []string{
		"[0,120][1080,240]",
		"[-40,-10][1040,220]",
		"  [40,2100][860,2240]  ",
		"[0,0][0,0]",
		"invalid",
	}
	b.ReportAllocs()
	b.ResetTimer()
	var okCount int
	for i := range b.N {
		if _, ok := ParseBounds(inputs[i%len(inputs)]); ok {
			okCount++
		}
	}
	if okCount == -1 {
		b.Fatal("unreachable")
	}
}

func BenchmarkParseHierarchy(b *testing.B) {
	for _, n := range []int{500, 1500, 3000} {
		xmlDoc := makeBenchHierarchyXML(n)
		b.Run(fmt.Sprintf("nodes_%d_max150", n), func(b *testing.B) {
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				elems, pkg, rot, trunc, err := ParseHierarchy(xmlDoc, ParseOptions{MaxElements: 150})
				if err != nil || len(elems) != 150 || pkg != "com.example.feed" || rot != 0 || !trunc {
					b.Fatalf("unexpected result: len=%d pkg=%q rot=%d trunc=%v err=%v", len(elems), pkg, rot, trunc, err)
				}
			}
		})
	}
}
