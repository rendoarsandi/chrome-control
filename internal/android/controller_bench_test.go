package android

import (
	"context"
	"image"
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
