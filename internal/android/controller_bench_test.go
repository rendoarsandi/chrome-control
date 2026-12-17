package android

import (
	"bytes"
	"context"
	"errors"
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
