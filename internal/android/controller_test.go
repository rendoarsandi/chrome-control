package android

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rendoarsandi/chrome-control/internal/config"
	"github.com/rendoarsandi/chrome-control/internal/errs"
)

const sampleHierarchyXML = `<?xml version='1.0' encoding='UTF-8' standalone='yes' ?>
<hierarchy rotation="0">
  <node index="0" text="" resource-id="" class="android.widget.FrameLayout" package="com.example.chat" content-desc="" checkable="false" checked="false" clickable="false" enabled="true" focusable="false" focused="false" scrollable="false" long-clickable="false" password="false" selected="false" bounds="[0,0][1080,2400]">
    <node index="0" text="Inbox" resource-id="com.example.chat:id/title" class="android.widget.TextView" package="com.example.chat" content-desc="" checkable="false" checked="false" clickable="false" enabled="true" focusable="false" focused="false" scrollable="false" long-clickable="false" password="false" selected="false" bounds="[40,100][400,180]" />
    <node index="1" text="" resource-id="com.example.chat:id/message_input" class="android.widget.EditText" package="com.example.chat" content-desc="Message box" hint="Type a message" checkable="false" checked="false" clickable="true" enabled="true" focusable="true" focused="true" scrollable="false" long-clickable="true" password="false" selected="false" bounds="[40,2100][860,2240]" />
    <node index="2" text="Send" resource-id="com.example.chat:id/send_btn" class="android.widget.Button" package="com.example.chat" content-desc="" checkable="false" checked="false" clickable="true" enabled="true" focusable="true" focused="false" scrollable="false" long-clickable="false" password="false" selected="false" bounds="[880,2100][1040,2240]" />
    <node index="3" text="" resource-id="com.example.chat:id/chat_row" class="android.widget.LinearLayout" package="com.example.chat" content-desc="" checkable="false" checked="false" clickable="true" enabled="true" focusable="true" focused="false" scrollable="false" long-clickable="false" password="false" selected="false" bounds="[0,220][1080,420]">
      <node index="0" text="Alice" resource-id="" class="android.widget.TextView" package="com.example.chat" content-desc="" checkable="false" checked="false" clickable="false" enabled="true" focusable="false" focused="false" scrollable="false" long-clickable="false" password="false" selected="false" bounds="[40,240][300,300]" />
    </node>
  </node>
</hierarchy>`

func makeTestPNG(t *testing.T, w, h int, c color.RGBA) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, c)
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	return buf.Bytes()
}

func TestParseHierarchyAndCompactFormat(t *testing.T) {
	elems, pkg, rot, trunc, err := ParseHierarchy("UI hierchary dumped to: /dev/tty\n"+sampleHierarchyXML, ParseOptions{})
	if err != nil {
		t.Fatalf("ParseHierarchy error: %v", err)
	}
	if pkg != "com.example.chat" || rot != 0 || trunc {
		t.Fatalf("unexpected header: pkg=%q rot=%d trunc=%v", pkg, rot, trunc)
	}
	if len(elems) != 5 {
		t.Fatalf("expected 5 elements, got %d: %+v", len(elems), elems)
	}
	// Check clickable container synthesized child text "Alice"
	if elems[3].Ref != "a4" || elems[3].ContentDesc != "Alice" || !elems[3].Clickable {
		t.Fatalf("expected synthesized label on clickable row: %+v", elems[3])
	}
	// Check EditText role and center coordinates
	if elems[1].Role != "textbox" || !elems[1].Editable || elems[1].Bounds.CX != 450 || elems[1].Bounds.CY != 2170 {
		t.Fatalf("unexpected EditText element: %+v", elems[1])
	}

	compact := FormatCompactElements(elems, true)
	if !strings.Contains(compact, `[a3] button "Send" id=send_btn (click) @[880,2100,160x140]`) {
		t.Fatalf("unexpected compact output:\n%s", compact)
	}

	// InteractiveOnly filter
	inter, _, _, _, err := ParseHierarchy(sampleHierarchyXML, ParseOptions{InteractiveOnly: true})
	if err != nil {
		t.Fatalf("ParseHierarchy interactive error: %v", err)
	}
	if len(inter) != 3 {
		t.Fatalf("expected 3 interactive elements, got %d", len(inter))
	}
}

func TestParsers(t *testing.T) {
	pkg, act := ParseForeground("  mCurrentFocus=Window{1234 u0 com.example.chat/.MainActivity}\n")
	if pkg != "com.example.chat" || act != "com.example.chat.MainActivity" {
		t.Fatalf("ParseForeground got pkg=%q act=%q", pkg, act)
	}
	w, h := ParseScreenSize("Physical size: 1440x3200\nOverride size: 1080x2400\n")
	if w != 1080 || h != 2400 {
		t.Fatalf("ParseScreenSize got %dx%d", w, h)
	}
	ak, a, lk, l := ParsePowerState("mWakefulness=Awake\nmDreamingLockscreen=false\n")
	if !ak || !a || !lk || l {
		t.Fatalf("ParsePowerState unexpected: %v %v %v %v", ak, a, lk, l)
	}
	pkgs := ParsePackages("package:com.whatsapp\npackage:com.android.chrome\n", "whats")
	if len(pkgs) != 1 || pkgs[0] != "com.whatsapp" {
		t.Fatalf("ParsePackages got %v", pkgs)
	}
}

func TestProcessScreenshotAndAnnotation(t *testing.T) {
	elems, _, _, _, err := ParseHierarchy(sampleHierarchyXML, ParseOptions{})
	if err != nil {
		t.Fatal(err)
	}
	// Normal non-black screenshot scaled down to 640 max dim with annotations
	rawPNG := makeTestPNG(t, 1080, 2400, color.RGBA{R: 40, G: 90, B: 180, A: 255})
	b64, meta, err := ProcessScreenshot(rawPNG, 640, elems, true)
	if err != nil {
		t.Fatalf("ProcessScreenshot error: %v", err)
	}
	if meta["height"] != 640 || meta["annotated"] != true || meta["annotated_count"].(int) < 3 {
		t.Fatalf("unexpected screenshot meta: %+v", meta)
	}
	if _, ok := meta["flag_secure_suspected"]; ok {
		t.Fatalf("did not expect flag_secure_suspected on blue image")
	}
	jpgBytes, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		t.Fatalf("base64 decode error: %v", err)
	}
	decoded, err := jpeg.Decode(bytes.NewReader(jpgBytes))
	if err != nil || decoded.Bounds().Dy() != 640 {
		t.Fatalf("invalid jpeg output: err=%v bounds=%v", err, decoded.Bounds())
	}

	// All-black screenshot triggers flag_secure_suspected
	blackPNG := makeTestPNG(t, 100, 200, color.RGBA{R: 0, G: 0, B: 0, A: 255})
	_, meta2, err := ProcessScreenshot(blackPNG, 640, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if meta2["flag_secure_suspected"] != true {
		t.Fatalf("expected flag_secure_suspected on black image, got %+v", meta2)
	}
}

func referenceResizeImageRGBA(src image.Image, dstW, dstH int) *image.RGBA {
	sb := src.Bounds()
	srcW, srcH := sb.Dx(), sb.Dy()
	dst := image.NewRGBA(image.Rect(0, 0, dstW, dstH))
	if srcW <= 0 || srcH <= 0 || dstW <= 0 || dstH <= 0 {
		return dst
	}
	for y := range dstH {
		sy := sb.Min.Y + (y*srcH)/dstH
		for x := range dstW {
			sx := sb.Min.X + (x*srcW)/dstW
			dst.Set(x, y, src.At(sx, sy))
		}
	}
	return dst
}

func TestResizeImageRGBAEquivalence(t *testing.T) {
	// *image.NRGBA with opaque (0xff), transparent (0x00), and translucent (0x01..0xfe) pixels.
	nrgba := image.NewNRGBA(image.Rect(0, 0, 64, 96))
	for y := range 96 {
		for x := range 64 {
			var a uint8
			switch (x + y) % 5 {
			case 0:
				a = 0xff
			case 1:
				a = 0x00
			default:
				a = uint8((x*7+y*13)%254 + 1)
			}
			nrgba.SetNRGBA(x, y, color.NRGBA{
				R: uint8((x*11 + y*3) & 0xff),
				G: uint8((x*5 + y*17) & 0xff),
				B: uint8((x*19 + y*23) & 0xff),
				A: a,
			})
		}
	}

	// *image.RGBA with varied premultiplied pixels.
	rgba := image.NewRGBA(image.Rect(0, 0, 64, 96))
	for y := range 96 {
		for x := range 64 {
			a := uint8((x*9 + y*15) & 0xff)
			rgba.SetRGBA(x, y, color.RGBA{
				R: uint8(uint32((x*13)&0xff) * uint32(a) / 0xff),
				G: uint8(uint32((y*19)&0xff) * uint32(a) / 0xff),
				B: uint8(uint32(((x+y)*7)&0xff) * uint32(a) / 0xff),
				A: a,
			})
		}
	}

	// Non-zero Bounds().Min sub-images.
	nrgbaSub := nrgba.SubImage(image.Rect(11, 17, 57, 83)).(*image.NRGBA)
	rgbaSub := rgba.SubImage(image.Rect(9, 13, 55, 79)).(*image.RGBA)

	// Fallback image.Image type (*image.Gray).
	gray := image.NewGray(image.Rect(5, 7, 53, 71))
	for y := 7; y < 71; y++ {
		for x := 5; x < 53; x++ {
			gray.SetGray(x, y, color.Gray{Y: uint8((x*3 + y*5) & 0xff)})
		}
	}

	cases := []struct {
		name string
		src  image.Image
		dstW int
		dstH int
	}{
		{name: "nrgba_downscale", src: nrgba, dstW: 37, dstH: 53},
		{name: "nrgba_upscale", src: nrgba, dstW: 80, dstH: 110},
		{name: "nrgba_same_size", src: nrgba, dstW: 64, dstH: 96},
		{name: "rgba_downscale", src: rgba, dstW: 37, dstH: 53},
		{name: "rgba_same_size", src: rgba, dstW: 64, dstH: 96},
		{name: "nrgba_subimage", src: nrgbaSub, dstW: 29, dstH: 41},
		{name: "rgba_subimage", src: rgbaSub, dstW: 29, dstH: 41},
		{name: "gray_fallback", src: gray, dstW: 25, dstH: 33},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := resizeImageRGBA(tc.src, tc.dstW, tc.dstH)
			want := referenceResizeImageRGBA(tc.src, tc.dstW, tc.dstH)
			if got.Bounds() != want.Bounds() {
				t.Fatalf("bounds mismatch: got %v want %v", got.Bounds(), want.Bounds())
			}
			if got.Stride != want.Stride {
				t.Fatalf("stride mismatch: got %d want %d", got.Stride, want.Stride)
			}
			if !bytes.Equal(got.Pix, want.Pix) {
				for i := range got.Pix {
					if got.Pix[i] != want.Pix[i] {
						t.Fatalf("pixel byte mismatch at offset %d: got 0x%02x want 0x%02x", i, got.Pix[i], want.Pix[i])
					}
				}
			}
		})
	}
}

func TestResizeImageRGBAAllocs(t *testing.T) {
	nrgba := image.NewNRGBA(image.Rect(0, 0, 1080, 2400))
	for i := 0; i < len(nrgba.Pix); i += 4 {
		nrgba.Pix[i] = 40
		nrgba.Pix[i+1] = 90
		nrgba.Pix[i+2] = 180
		nrgba.Pix[i+3] = 255
	}
	rgba := image.NewRGBA(image.Rect(0, 0, 1080, 2400))
	copy(rgba.Pix, nrgba.Pix)

	if allocs := testing.AllocsPerRun(5, func() {
		_ = resizeImageRGBA(nrgba, 576, 1280)
	}); allocs > 3 {
		t.Fatalf("expected <= 3 allocs/op for NRGBA resize, got %.1f", allocs)
	}
	if allocs := testing.AllocsPerRun(5, func() {
		_ = resizeImageRGBA(rgba, 576, 1280)
	}); allocs > 3 {
		t.Fatalf("expected <= 3 allocs/op for RGBA resize, got %.1f", allocs)
	}
}

func TestControllerActionsAndBatch(t *testing.T) {
	var (
		callsMu sync.Mutex
		calls   [][]string
	)
	pngData := makeTestPNG(t, 540, 1200, color.RGBA{R: 80, G: 120, B: 200, A: 255})

	runner := func(_ context.Context, _ string, args []string) (string, string, error) {
		callsMu.Lock()
		calls = append(calls, append([]string(nil), args...))
		callsMu.Unlock()
		joined := strings.Join(args, " ")
		switch {
		case joined == "devices":
			return "List of devices attached\nSERIAL123\tdevice\n", "", nil
		case strings.Contains(joined, "wm size"):
			return "Physical size: 1080x2400\n", "", nil
		case strings.Contains(joined, "dumpsys window displays"):
			return "mCurrentFocus=Window{abc u0 com.example.chat/.MainActivity}\n", "", nil
		case strings.Contains(joined, "dumpsys power"):
			return "mWakefulness=Awake\n", "", nil
		case strings.Contains(joined, "uiautomator dump /dev/tty"):
			return sampleHierarchyXML, "", nil
		case strings.Contains(joined, "pm list packages"):
			return "package:com.example.chat\npackage:com.whatsapp\n", "", nil
		case strings.Contains(joined, "monkey -p com.example.chat"):
			return "Events injected: 1\n", "", nil
		default:
			return "", "", nil
		}
	}
	bytesRunner := func(ctx context.Context, name string, args []string) ([]byte, string, error) {
		if strings.Contains(strings.Join(args, " "), "screencap -p") {
			callsMu.Lock()
			calls = append(calls, append([]string(nil), args...))
			callsMu.Unlock()
			return pngData, "", nil
		}
		out, stderr, err := runner(ctx, name, args)
		return []byte(out), stderr, err
	}

	cfg, _ := config.ReadConfig(func(string) (string, bool) { return "", false })
	ctrl := NewController(cfg, Options{ADBRunner: runner, ADBBytesRunner: bytesRunner})
	ctx := context.Background()

	// 1. Status
	st, err := ctrl.Status(ctx, StatusOptions{})
	if err != nil {
		t.Fatalf("Status error: %v", err)
	}
	if st["android_serial"] != "SERIAL123" || st["package"] != "com.example.chat" || st["screen_awake"] != true {
		t.Fatalf("unexpected status: %+v", st)
	}

	// 2. Snapshot
	snap, err := ctrl.Snapshot(ctx, SnapshotOptions{})
	if err != nil {
		t.Fatalf("Snapshot error: %v", err)
	}
	if snap["format"] != "compact" || !strings.Contains(snap["elements_text"].(string), `button "Send"`) {
		t.Fatalf("unexpected snapshot: %+v", snap)
	}

	// 3. Batch using pre-snapshot refs a2 (EditText) and a3 (Send button)
	batchRes, err := ctrl.Batch(ctx, BatchOptions{
		Actions: []BatchStep{
			{Action: "type", Ref: "a2", Text: "hello world $1", PressEnter: false},
			{Action: "tap", Ref: "a3"},
			{Action: "key", Key: "back"},
		},
		ObserveOptions: ObserveOptions{IncludeSnapshot: true},
	})
	if err != nil {
		t.Fatalf("Batch error: %v", err)
	}
	if batchRes["completed"] != true {
		t.Fatalf("expected completed batch: %+v", batchRes)
	}

	// Verify shell-safe quoting of "hello world $1"
	foundInputText := false
	foundTapSend := false
	foundBackKey := false
	for _, c := range calls {
		line := strings.Join(c, " ")
		if strings.Contains(line, "input text 'hello%sworld%s$1'") {
			foundInputText = true
		}
		if strings.Contains(line, "input tap 960 2170") {
			foundTapSend = true
		}
		if strings.Contains(line, "input keyevent KEYCODE_BACK") {
			foundBackKey = true
		}
	}
	if !foundInputText || !foundTapSend || !foundBackKey {
		t.Fatalf("expected input text, send tap, and back key in adb calls: %v", calls)
	}

	// 4. Reject non-ASCII cleanly
	if _, err := ctrl.Type(ctx, TypeOptions{Text: "halo 🚀"}); err == nil {
		t.Fatalf("expected error on non-ASCII text")
	}

	// 5. Screenshot with annotate
	b64, meta, err := ctrl.Screenshot(ctx, ScreenshotOptions{MaxDim: 600, Annotate: true})
	if err != nil || b64 == "" || meta["annotated"] != true {
		t.Fatalf("Screenshot failed: err=%v meta=%+v", err, meta)
	}

	// 6. Fallback when /dev/tty fails (single compound shell command)
	ctrl2 := NewController(cfg, Options{ADBRunner: func(_ context.Context, _ string, args []string) (string, string, error) {
		joined := strings.Join(args, " ")
		switch {
		case joined == "devices":
			return "List of devices attached\nSERIAL123\tdevice\n", "", nil
		case strings.Contains(joined, "uiautomator dump /dev/tty"):
			return "", "ERROR: could not get idle state", errors.New("exit status 1")
		case strings.Contains(joined, "uiautomator dump "+dumpTmpPath) &&
			strings.Contains(joined, "cat "+dumpTmpPath) &&
			strings.Contains(joined, "rm -f "+dumpTmpPath):
			return sampleHierarchyXML, "", nil
		default:
			return "", "", nil
		}
	}})
	snap2, err := ctrl2.Snapshot(ctx, SnapshotOptions{})
	if err != nil || snap2["element_count"].(int) != 5 {
		t.Fatalf("expected fallback uiautomator dump to succeed, err=%v snap=%+v", err, snap2)
	}
}

func TestStatusAndManageCurrentConcurrentProbes(t *testing.T) {
	cfg, _ := config.ReadConfig(func(string) (string, bool) { return "", false })
	ctx := context.Background()

	// Barrier verifies all 3 Status probes execute concurrently.
	var statusArrived atomic.Int32
	statusAllStarted := make(chan struct{})
	statusRunner := func(ctx context.Context, _ string, args []string) (string, string, error) {
		joined := strings.Join(args, " ")
		if joined == "devices" {
			return "List of devices attached\nSERIAL123\tdevice\n", "", nil
		}
		if statusArrived.Add(1) == 3 {
			close(statusAllStarted)
		}
		select {
		case <-statusAllStarted:
		case <-time.After(2 * time.Second):
			return "", "timed out waiting for concurrent status probes", errors.New("not concurrent")
		case <-ctx.Done():
			return "", "", ctx.Err()
		}
		switch {
		case strings.Contains(joined, "wm size"):
			return "Physical size: 1080x2400\n", "", nil
		case strings.Contains(joined, "dumpsys window displays"):
			return "mCurrentFocus=Window{abc u0 com.example.chat/.MainActivity}\n", "", nil
		case strings.Contains(joined, "dumpsys power"):
			return "mWakefulness=Awake\nmDreamingLockscreen=false\n", "", nil
		default:
			return "", "", nil
		}
	}

	ctrl := NewController(cfg, Options{ADBRunner: statusRunner})
	st, err := ctrl.Status(ctx, StatusOptions{})
	if err != nil {
		t.Fatalf("Status error: %v", err)
	}
	screen, _ := st["screen"].(map[string]any)
	if st["connected"] != true || st["android_serial"] != "SERIAL123" ||
		st["package"] != "com.example.chat" || st["activity"] != "com.example.chat.MainActivity" ||
		st["screen_awake"] != true || st["locked"] != false ||
		screen["width"] != 1080 || screen["height"] != 2400 {
		t.Fatalf("unexpected Status output: %+v", st)
	}

	// Barrier verifies both Manage("current") probes execute concurrently.
	var manageArrived atomic.Int32
	manageAllStarted := make(chan struct{})
	manageRunner := func(ctx context.Context, _ string, args []string) (string, string, error) {
		joined := strings.Join(args, " ")
		if joined == "devices" {
			return "List of devices attached\nSERIAL123\tdevice\n", "", nil
		}
		if manageArrived.Add(1) == 2 {
			close(manageAllStarted)
		}
		select {
		case <-manageAllStarted:
		case <-time.After(2 * time.Second):
			return "", "timed out waiting for concurrent manage probes", errors.New("not concurrent")
		case <-ctx.Done():
			return "", "", ctx.Err()
		}
		switch {
		case strings.Contains(joined, "wm size"):
			return "Physical size: 1440x3200\n", "", nil
		case strings.Contains(joined, "dumpsys window displays"):
			return "mCurrentFocus=Window{abc u0 com.example.chat/.MainActivity}\n", "", nil
		default:
			return "", "", nil
		}
	}

	ctrl2 := NewController(cfg, Options{ADBRunner: manageRunner})
	cur, err := ctrl2.Manage(ctx, ManageOptions{Operation: "current"})
	if err != nil {
		t.Fatalf("Manage current error: %v", err)
	}
	curScreen, _ := cur["screen"].(map[string]any)
	if cur["operation"] != "current" || cur["android_serial"] != "SERIAL123" ||
		cur["package"] != "com.example.chat" || cur["activity"] != "com.example.chat.MainActivity" ||
		curScreen["width"] != 1440 || curScreen["height"] != 3200 {
		t.Fatalf("unexpected Manage current output: %+v", cur)
	}
}

func TestSnapshotConcurrentProbesFallbackAndCancellation(t *testing.T) {
	cfg, _ := config.ReadConfig(func(string) (string, bool) { return "", false })
	ctx := context.Background()

	// 1. Overlap dumpUIXML, currentForeground, and ensureScreenSize; empty foreground falls back to rootPkg.
	var arrived atomic.Int32
	allStarted := make(chan struct{})
	runner := func(ctx context.Context, _ string, args []string) (string, string, error) {
		joined := strings.Join(args, " ")
		if joined == "devices" {
			return "List of devices attached\nSERIAL123\tdevice\n", "", nil
		}
		if strings.Contains(joined, "uiautomator dump /dev/tty") ||
			strings.Contains(joined, "dumpsys window displays") ||
			strings.Contains(joined, "wm size") {
			if arrived.Add(1) == 3 {
				close(allStarted)
			}
			select {
			case <-allStarted:
			case <-time.After(2 * time.Second):
				return "", "timed out waiting for concurrent snapshot probes", errors.New("not concurrent")
			case <-ctx.Done():
				return "", "", ctx.Err()
			}
		}
		switch {
		case strings.Contains(joined, "uiautomator dump /dev/tty"):
			return sampleHierarchyXML, "", nil
		case strings.Contains(joined, "wm size"):
			return "Physical size: 1080x2400\n", "", nil
		default:
			// Return empty foreground so Snapshot falls back to rootPkg from XML.
			return "", "", nil
		}
	}

	ctrl := NewController(cfg, Options{ADBRunner: runner})
	snap, err := ctrl.Snapshot(ctx, SnapshotOptions{})
	if err != nil {
		t.Fatalf("Snapshot error: %v", err)
	}
	if snap["package"] != "com.example.chat" {
		t.Fatalf("expected rootPkg fallback com.example.chat, got %+v", snap["package"])
	}

	// 2. dumpUIXML failure cancels child probe context and waits for helper goroutines to exit.
	var activeProbes atomic.Int32
	var probesCanceled atomic.Int32
	failRunner := func(ctx context.Context, _ string, args []string) (string, string, error) {
		joined := strings.Join(args, " ")
		switch {
		case joined == "devices":
			return "List of devices attached\nSERIAL123\tdevice\n", "", nil
		case strings.Contains(joined, "uiautomator dump"):
			time.Sleep(30 * time.Millisecond)
			return "", "ERROR: could not get idle state", errors.New("exit status 1")
		case strings.Contains(joined, "dumpsys window displays"), strings.Contains(joined, "wm size"):
			activeProbes.Add(1)
			defer activeProbes.Add(-1)
			<-ctx.Done()
			probesCanceled.Add(1)
			return "", "", ctx.Err()
		default:
			return "", "", nil
		}
	}

	ctrlFail := NewController(cfg, Options{ADBRunner: failRunner})
	_, err = ctrlFail.Snapshot(ctx, SnapshotOptions{})
	if err == nil {
		t.Fatalf("expected UI_DUMP_FAILED error")
	}
	var toolErr *errs.ControlError
	if !errors.As(err, &toolErr) || toolErr.Code != "UI_DUMP_FAILED" {
		t.Fatalf("expected UI_DUMP_FAILED, got %v", err)
	}
	if got := activeProbes.Load(); got != 0 {
		t.Fatalf("expected 0 leaked probe goroutines after Snapshot returned, got %d", got)
	}
	if got := probesCanceled.Load(); got < 2 {
		t.Fatalf("expected both helper probes to observe cancellation, got %d", got)
	}
}

func TestWaitPackageOnlyFastPollAndFallbacks(t *testing.T) {
	cfg, _ := config.ReadConfig(func(string) (string, bool) { return "", false })
	ctx := context.Background()

	// 1. Package wait matches on poll 3 with at most 1 uiautomator dump.
	t.Run("package_match_single_dump", func(t *testing.T) {
		var fgPolls, uiDumps atomic.Int32
		runner := func(_ context.Context, _ string, args []string) (string, string, error) {
			joined := strings.Join(args, " ")
			switch {
			case joined == "devices":
				return "List of devices attached\nSERIAL123\tdevice\n", "", nil
			case strings.Contains(joined, "dumpsys window displays"):
				if fgPolls.Add(1) < 3 {
					return "mCurrentFocus=Window{1 u0 com.android.launcher/.Launcher}\n", "", nil
				}
				return "mCurrentFocus=Window{2 u0 com.example.chat/.MainActivity}\n", "", nil
			case strings.Contains(joined, "uiautomator dump /dev/tty"):
				uiDumps.Add(1)
				return sampleHierarchyXML, "", nil
			case strings.Contains(joined, "wm size"):
				return "Physical size: 1080x2400\n", "", nil
			default:
				return "", "", nil
			}
		}
		ctrl := NewController(cfg, Options{ADBRunner: runner})
		res, err := ctrl.Wait(ctx, WaitOptions{Package: "com.example.chat", TimeoutMS: 4000})
		if err != nil {
			t.Fatalf("Wait error: %v", err)
		}
		if res["matched"] != true {
			t.Fatalf("expected matched=true, got %+v", res)
		}
		snap, ok := res["snapshot"].(map[string]any)
		if !ok || snap["package"] != "com.example.chat" {
			t.Fatalf("expected populated snapshot, got %+v", res["snapshot"])
		}
		if got := uiDumps.Load(); got != 1 {
			t.Fatalf("expected exactly 1 uiautomator dump, got %d", got)
		}
	})

	// 2. PackageAbsent wait matches on poll 3 with at most 1 uiautomator dump.
	t.Run("package_absent_single_dump", func(t *testing.T) {
		var fgPolls, uiDumps atomic.Int32
		runner := func(_ context.Context, _ string, args []string) (string, string, error) {
			joined := strings.Join(args, " ")
			switch {
			case joined == "devices":
				return "List of devices attached\nSERIAL123\tdevice\n", "", nil
			case strings.Contains(joined, "dumpsys window displays"):
				if fgPolls.Add(1) < 3 {
					return "mCurrentFocus=Window{1 u0 com.example.splash/.SplashActivity}\n", "", nil
				}
				return "mCurrentFocus=Window{2 u0 com.example.chat/.MainActivity}\n", "", nil
			case strings.Contains(joined, "uiautomator dump /dev/tty"):
				uiDumps.Add(1)
				return sampleHierarchyXML, "", nil
			case strings.Contains(joined, "wm size"):
				return "Physical size: 1080x2400\n", "", nil
			default:
				return "", "", nil
			}
		}
		ctrl := NewController(cfg, Options{ADBRunner: runner})
		res, err := ctrl.Wait(ctx, WaitOptions{PackageAbsent: "com.example.splash", TimeoutMS: 4000})
		if err != nil {
			t.Fatalf("Wait error: %v", err)
		}
		if res["matched"] != true {
			t.Fatalf("expected matched=true, got %+v", res)
		}
		if _, ok := res["snapshot"].(map[string]any); !ok {
			t.Fatalf("expected populated snapshot, got %+v", res["snapshot"])
		}
		if got := uiDumps.Load(); got != 1 {
			t.Fatalf("expected exactly 1 uiautomator dump, got %d", got)
		}
	})

	// 3. Empty currentForeground falls back to Snapshot so rootPkg matches.
	t.Run("empty_foreground_falls_back_to_snapshot", func(t *testing.T) {
		var uiDumps atomic.Int32
		runner := func(_ context.Context, _ string, args []string) (string, string, error) {
			joined := strings.Join(args, " ")
			switch {
			case joined == "devices":
				return "List of devices attached\nSERIAL123\tdevice\n", "", nil
			case strings.Contains(joined, "uiautomator dump /dev/tty"):
				uiDumps.Add(1)
				return sampleHierarchyXML, "", nil
			case strings.Contains(joined, "wm size"):
				return "Physical size: 1080x2400\n", "", nil
			default:
				return "", "", nil
			}
		}
		ctrl := NewController(cfg, Options{ADBRunner: runner})
		res, err := ctrl.Wait(ctx, WaitOptions{Package: "com.example.chat", TimeoutMS: 2000})
		if err != nil {
			t.Fatalf("Wait error: %v", err)
		}
		snap, ok := res["snapshot"].(map[string]any)
		if !ok || snap["package"] != "com.example.chat" {
			t.Fatalf("expected rootPkg fallback snapshot, got %+v", res)
		}
		if got := uiDumps.Load(); got != 1 {
			t.Fatalf("expected 1 uiautomator dump on fallback match, got %d", got)
		}
	})

	// 4. WAIT_TIMEOUT populates last_snapshot via best-effort Snapshot.
	t.Run("timeout_populates_last_snapshot", func(t *testing.T) {
		var uiDumps atomic.Int32
		runner := func(_ context.Context, _ string, args []string) (string, string, error) {
			joined := strings.Join(args, " ")
			switch {
			case joined == "devices":
				return "List of devices attached\nSERIAL123\tdevice\n", "", nil
			case strings.Contains(joined, "dumpsys window displays"):
				return "mCurrentFocus=Window{1 u0 com.android.launcher/.Launcher}\n", "", nil
			case strings.Contains(joined, "uiautomator dump /dev/tty"):
				uiDumps.Add(1)
				return sampleHierarchyXML, "", nil
			case strings.Contains(joined, "wm size"):
				return "Physical size: 1080x2400\n", "", nil
			default:
				return "", "", nil
			}
		}
		ctrl := NewController(cfg, Options{ADBRunner: runner})
		_, err := ctrl.Wait(ctx, WaitOptions{Package: "com.never.matches", TimeoutMS: 200})
		if err == nil {
			t.Fatalf("expected WAIT_TIMEOUT")
		}
		var toolErr *errs.ControlError
		if !errors.As(err, &toolErr) || toolErr.Code != "WAIT_TIMEOUT" {
			t.Fatalf("expected WAIT_TIMEOUT, got %v", err)
		}
		if toolErr.Details["last_snapshot"] == nil {
			t.Fatalf("expected last_snapshot to be populated on WAIT_TIMEOUT, got %+v", toolErr.Details)
		}
		if got := uiDumps.Load(); got != 1 {
			t.Fatalf("expected 1 best-effort uiautomator dump on timeout, got %d", got)
		}
	})
}

func TestTypeBatchedShellExecutionAndChunking(t *testing.T) {
	cfg, _ := config.ReadConfig(func(string) (string, bool) { return "", false })
	ctx := context.Background()

	// 1. 10-line tabbed message with Clear and PressEnter runs in 1 ADB shell call.
	t.Run("ten_lines_tabbed_single_call", func(t *testing.T) {
		var mu sync.Mutex
		var shellArgs []string
		runner := func(_ context.Context, _ string, args []string) (string, string, error) {
			joined := strings.Join(args, " ")
			if joined == "devices" {
				return "List of devices attached\nSERIAL123\tdevice\n", "", nil
			}
			if len(args) >= 4 && args[2] == "shell" {
				mu.Lock()
				shellArgs = append(shellArgs, args[3])
				mu.Unlock()
			}
			return "", "", nil
		}
		ctrl := NewController(cfg, Options{ADBRunner: runner})
		lines := make([]string, 10)
		for i := range lines {
			lines[i] = "a'b $1 `cmd`\tcol 2"
		}
		text := strings.Join(lines, "\r\n")
		res, err := ctrl.Type(ctx, TypeOptions{Text: text, Clear: true, PressEnter: true})
		if err != nil {
			t.Fatalf("Type error: %v", err)
		}
		if res["executed"] != true || res["press_enter"] != true {
			t.Fatalf("unexpected Type result: %+v", res)
		}
		if len(shellArgs) != 1 {
			t.Fatalf("expected 1 batched ADB shell call, got %d: %v", len(shellArgs), shellArgs)
		}
		script := shellArgs[0]
		if !strings.HasPrefix(script, "(input keycombination 113 29 || true) && (input keyevent KEYCODE_DEL || true) && ") {
			t.Fatalf("unexpected clear prefix in script: %s", script)
		}
		if !strings.Contains(script, `input text 'a'\''b%s$1%s`+"`cmd`"+`'`) {
			t.Fatalf("expected shell-safe quoted segment in script: %s", script)
		}
		if !strings.HasSuffix(script, " && input keyevent KEYCODE_ENTER") {
			t.Fatalf("expected PressEnter suffix in script: %s", script)
		}

		// Execute the generated script in /bin/sh with a fake `input` function where keycombination fails,
		// verifying that Clear errors do not abort typing and shell metacharacters are never expanded.
		if shPath, err := exec.LookPath("sh"); err == nil {
			harness := `input() {
  if [ "$1" = "keycombination" ]; then
    return 1
  fi
  printf '%s\n' "$*"
}
` + script
			out, err := exec.Command(shPath, "-c", harness).CombinedOutput()
			if err != nil {
				t.Fatalf("sh execution failed: %v\noutput: %s", err, string(out))
			}
			outLines := strings.Split(strings.TrimSpace(string(out)), "\n")
			// 1 (KEYCODE_DEL) + 10*(2 text + 1 tab) + 9 (newlines) + 1 (PressEnter) = 41 logged commands
			if len(outLines) != 41 {
				t.Fatalf("expected 41 executed input commands, got %d:\n%s", len(outLines), string(out))
			}
			if outLines[1] != "text a'b%s$1%s`cmd`" {
				t.Fatalf("expected unexpanded literal text, got %q", outLines[1])
			}
		}
	})

	// 2. Empty text with Clear=false and PressEnter=false runs zero extra ADB input commands.
	t.Run("empty_noop", func(t *testing.T) {
		var shellCalls atomic.Int32
		runner := func(_ context.Context, _ string, args []string) (string, string, error) {
			if strings.Join(args, " ") == "devices" {
				return "List of devices attached\nSERIAL123\tdevice\n", "", nil
			}
			shellCalls.Add(1)
			return "", "", nil
		}
		ctrl := NewController(cfg, Options{ADBRunner: runner})
		if _, err := ctrl.Type(ctx, TypeOptions{Text: "", Clear: false, PressEnter: false}); err != nil {
			t.Fatalf("Type empty error: %v", err)
		}
		if got := shellCalls.Load(); got != 0 {
			t.Fatalf("expected 0 extra ADB shell calls for empty no-op Type, got %d", got)
		}
	})

	// 3. 4096-byte chunking for both multi-command and single-long-segment inputs.
	t.Run("chunking_under_4096_bytes", func(t *testing.T) {
		var mu sync.Mutex
		var chunks []string
		runner := func(_ context.Context, _ string, args []string) (string, string, error) {
			if strings.Join(args, " ") == "devices" {
				return "List of devices attached\nSERIAL123\tdevice\n", "", nil
			}
			if len(args) >= 4 && args[2] == "shell" {
				mu.Lock()
				chunks = append(chunks, args[3])
				mu.Unlock()
			}
			return "", "", nil
		}
		ctrl := NewController(cfg, Options{ADBRunner: runner})
		longText := strings.Repeat("word ", 1200) + "\n" + strings.Repeat("x", 5000)
		if _, err := ctrl.Type(ctx, TypeOptions{Text: longText}); err != nil {
			t.Fatalf("Type long text error: %v", err)
		}
		if len(chunks) < 3 {
			t.Fatalf("expected multiple chunks for >10KB text, got %d", len(chunks))
		}
		for i, ch := range chunks {
			if len(ch) > maxTypeShellBytes {
				t.Fatalf("chunk %d exceeded %d bytes: %d", i, maxTypeShellBytes, len(ch))
			}
		}
	})

	// 4. Chunk failure returns ADB_ACTION_FAILED.
	t.Run("chunk_failure_returns_adb_action_failed", func(t *testing.T) {
		runner := func(_ context.Context, _ string, args []string) (string, string, error) {
			if strings.Join(args, " ") == "devices" {
				return "List of devices attached\nSERIAL123\tdevice\n", "", nil
			}
			return "", "input failed", errors.New("exit status 1")
		}
		ctrl := NewController(cfg, Options{ADBRunner: runner})
		_, err := ctrl.Type(ctx, TypeOptions{Text: "hello"})
		var toolErr *errs.ControlError
		if !errors.As(err, &toolErr) || toolErr.Code != "ADB_ACTION_FAILED" {
			t.Fatalf("expected ADB_ACTION_FAILED, got %v", err)
		}
	})
}

func TestScreenshotAnnotatedOverlapsSnapshotAndScreencap(t *testing.T) {
	cfg, _ := config.ReadConfig(func(string) (string, bool) { return "", false })
	ctx := context.Background()
	pngData := makeTestPNG(t, 540, 1200, color.RGBA{R: 50, G: 100, B: 180, A: 255})

	// 1. Barrier + timing regression: after ClearRefs, Screenshot(Annotate: true) must run dump and screencap in parallel.
	t.Run("parallel_overlap_and_metadata", func(t *testing.T) {
		var arrived atomic.Int32
		bothStarted := make(chan struct{})

		runner := func(ctx context.Context, _ string, args []string) (string, string, error) {
			joined := strings.Join(args, " ")
			switch {
			case joined == "devices":
				return "List of devices attached\nSERIAL123\tdevice\n", "", nil
			case strings.Contains(joined, "wm size"):
				return "Physical size: 1080x2400\n", "", nil
			case strings.Contains(joined, "dumpsys window displays"):
				return "mCurrentFocus=Window{abc u0 com.example.chat/.MainActivity}\n", "", nil
			default:
				return "", "", nil
			}
		}
		bytesRunner := func(ctx context.Context, name string, args []string) ([]byte, string, error) {
			joined := strings.Join(args, " ")
			if strings.Contains(joined, "uiautomator dump /dev/tty") {
				if arrived.Add(1) == 2 {
					close(bothStarted)
				}
				select {
				case <-bothStarted:
				case <-time.After(1500 * time.Millisecond):
					return nil, "timed out waiting for screencap to start concurrently", errors.New("not concurrent")
				case <-ctx.Done():
					return nil, "", ctx.Err()
				}
				if err := sleepCtx(ctx, 250*time.Millisecond); err != nil {
					return nil, "", err
				}
				return []byte(sampleHierarchyXML), "", nil
			}
			if strings.Contains(joined, "screencap -p") {
				if arrived.Add(1) == 2 {
					close(bothStarted)
				}
				select {
				case <-bothStarted:
				case <-time.After(1500 * time.Millisecond):
					return nil, "timed out waiting for uiautomator dump to start concurrently", errors.New("not concurrent")
				case <-ctx.Done():
					return nil, "", ctx.Err()
				}
				if err := sleepCtx(ctx, 200*time.Millisecond); err != nil {
					return nil, "", err
				}
				return pngData, "", nil
			}
			out, stderr, err := runner(ctx, name, args)
			return []byte(out), stderr, err
		}

		ctrl := NewController(cfg, Options{ADBRunner: runner, ADBBytesRunner: bytesRunner})
		ctrl.ClearRefs()
		start := time.Now()
		b64, meta, err := ctrl.Screenshot(ctx, ScreenshotOptions{MaxDim: 600, Annotate: true})
		elapsed := time.Since(start)
		if err != nil {
			t.Fatalf("Screenshot failed: %v", err)
		}
		// Sequential would take >= 450ms plus image processing; barrier already proves overlap.
		_ = elapsed
		if b64 == "" || meta["annotated"] != true || meta["annotated_count"].(int) < 3 ||
			meta["snapshot_id"] != "asnap_1" || meta["android_serial"] != "SERIAL123" {
			t.Fatalf("unexpected screenshot metadata: %+v", meta)
		}
	})

	// 2. Screencap failure cancels in-flight snapshot child context and waits for goroutines to exit.
	t.Run("screencap_failure_cancels_snapshot", func(t *testing.T) {
		var activeSnap atomic.Int32
		var snapCanceled atomic.Int32

		runner := func(ctx context.Context, _ string, args []string) (string, string, error) {
			joined := strings.Join(args, " ")
			if joined == "devices" {
				return "List of devices attached\nSERIAL123\tdevice\n", "", nil
			}
			<-ctx.Done()
			return "", "", ctx.Err()
		}
		bytesRunner := func(ctx context.Context, name string, args []string) ([]byte, string, error) {
			joined := strings.Join(args, " ")
			if strings.Contains(joined, "uiautomator dump") {
				activeSnap.Add(1)
				defer activeSnap.Add(-1)
				<-ctx.Done()
				snapCanceled.Add(1)
				return nil, "", ctx.Err()
			}
			if strings.Contains(joined, "screencap -p") {
				time.Sleep(25 * time.Millisecond)
				return nil, "screencap failed", errors.New("exit status 1")
			}
			out, stderr, err := runner(ctx, name, args)
			return []byte(out), stderr, err
		}

		ctrl := NewController(cfg, Options{ADBRunner: runner, ADBBytesRunner: bytesRunner})
		ctrl.ClearRefs()
		_, _, err := ctrl.Screenshot(ctx, ScreenshotOptions{Annotate: true})
		var toolErr *errs.ControlError
		if !errors.As(err, &toolErr) || toolErr.Code != "SCREENSHOT_FAILED" {
			t.Fatalf("expected SCREENSHOT_FAILED, got %v", err)
		}
		if got := activeSnap.Load(); got != 0 {
			t.Fatalf("expected 0 active snapshot goroutines after return, got %d", got)
		}
		if got := snapCanceled.Load(); got != 1 {
			t.Fatalf("expected in-flight snapshot dump to observe cancellation, got %d", got)
		}
	})

	// 3. Snapshot failure while screencap succeeds preserves resilience (empty elements, no snapshot_id).
	t.Run("snapshot_failure_resilience", func(t *testing.T) {
		runner := func(_ context.Context, _ string, args []string) (string, string, error) {
			if strings.Join(args, " ") == "devices" {
				return "List of devices attached\nSERIAL123\tdevice\n", "", nil
			}
			return "", "", nil
		}
		bytesRunner := func(ctx context.Context, name string, args []string) ([]byte, string, error) {
			joined := strings.Join(args, " ")
			if strings.Contains(joined, "uiautomator dump") {
				return nil, "ERROR: could not get idle state", errors.New("exit status 1")
			}
			if strings.Contains(joined, "screencap -p") {
				return pngData, "", nil
			}
			out, stderr, err := runner(ctx, name, args)
			return []byte(out), stderr, err
		}

		ctrl := NewController(cfg, Options{ADBRunner: runner, ADBBytesRunner: bytesRunner})
		ctrl.ClearRefs()
		b64, meta, err := ctrl.Screenshot(ctx, ScreenshotOptions{MaxDim: 600, Annotate: true})
		if err != nil {
			t.Fatalf("expected Screenshot to succeed despite Snapshot failure, got %v", err)
		}
		if b64 == "" || meta["annotated"] != true || meta["annotated_count"] != 0 {
			t.Fatalf("unexpected screenshot meta on snapshot failure: %+v", meta)
		}
		if _, hasSnapID := meta["snapshot_id"]; hasSnapID {
			t.Fatalf("expected snapshot_id to be omitted when Snapshot failed, got %+v", meta)
		}
	})
}

func TestSnapshotWithScreenshotOverlapAndErrors(t *testing.T) {
	cfg, _ := config.ReadConfig(func(string) (string, bool) { return "", false })
	ctx := context.Background()
	pngData := makeTestPNG(t, 540, 1200, color.RGBA{R: 60, G: 110, B: 190, A: 255})

	// 1. Concurrent overlap produces snapshot + annotated JPEG with matching snapshot_id.
	t.Run("concurrent_success", func(t *testing.T) {
		var arrived atomic.Int32
		bothStarted := make(chan struct{})
		runner := func(_ context.Context, _ string, args []string) (string, string, error) {
			joined := strings.Join(args, " ")
			switch {
			case joined == "devices":
				return "List of devices attached\nSERIAL123\tdevice\n", "", nil
			case strings.Contains(joined, "wm size"):
				return "Physical size: 1080x2400\n", "", nil
			case strings.Contains(joined, "dumpsys window displays"):
				return "mCurrentFocus=Window{abc u0 com.example.chat/.MainActivity}\n", "", nil
			default:
				return "", "", nil
			}
		}
		bytesRunner := func(ctx context.Context, name string, args []string) ([]byte, string, error) {
			joined := strings.Join(args, " ")
			if strings.Contains(joined, "uiautomator dump /dev/tty") || strings.Contains(joined, "screencap -p") {
				if arrived.Add(1) == 2 {
					close(bothStarted)
				}
				select {
				case <-bothStarted:
				case <-time.After(1500 * time.Millisecond):
					return nil, "not concurrent", errors.New("not concurrent")
				case <-ctx.Done():
					return nil, "", ctx.Err()
				}
			}
			if strings.Contains(joined, "uiautomator dump /dev/tty") {
				return []byte(sampleHierarchyXML), "", nil
			}
			if strings.Contains(joined, "screencap -p") {
				return pngData, "", nil
			}
			out, stderr, err := runner(ctx, name, args)
			return []byte(out), stderr, err
		}

		ctrl := NewController(cfg, Options{ADBRunner: runner, ADBBytesRunner: bytesRunner})
		snap, cap, err := ctrl.SnapshotWithScreenshot(ctx, SnapshotOptions{}, ScreenshotOptions{Annotate: true})
		if err != nil {
			t.Fatalf("SnapshotWithScreenshot error: %v", err)
		}
		if cap.Err != nil || cap.Data == "" {
			t.Fatalf("expected valid screenshot capture, got %+v", cap)
		}
		if snap["snapshot_id"] != cap.Meta["snapshot_id"] || cap.Meta["annotated_count"].(int) < 3 {
			t.Fatalf("expected matching snapshot_id and annotations: snap=%+v meta=%+v", snap, cap.Meta)
		}
	})

	// 2. Snapshot failure cancels in-flight screencap and returns snapshot error directly.
	t.Run("snapshot_failure_cancels_screencap", func(t *testing.T) {
		var activeCap atomic.Int32
		var capCanceled atomic.Int32
		runner := func(_ context.Context, _ string, args []string) (string, string, error) {
			if strings.Join(args, " ") == "devices" {
				return "List of devices attached\nSERIAL123\tdevice\n", "", nil
			}
			return "", "", nil
		}
		bytesRunner := func(ctx context.Context, name string, args []string) ([]byte, string, error) {
			joined := strings.Join(args, " ")
			if strings.Contains(joined, "uiautomator dump") {
				time.Sleep(20 * time.Millisecond)
				return nil, "ERROR: dump failed", errors.New("exit status 1")
			}
			if strings.Contains(joined, "screencap -p") {
				activeCap.Add(1)
				defer activeCap.Add(-1)
				<-ctx.Done()
				capCanceled.Add(1)
				return nil, "", ctx.Err()
			}
			out, stderr, err := runner(ctx, name, args)
			return []byte(out), stderr, err
		}

		ctrl := NewController(cfg, Options{ADBRunner: runner, ADBBytesRunner: bytesRunner})
		_, _, err := ctrl.SnapshotWithScreenshot(ctx, SnapshotOptions{}, ScreenshotOptions{Annotate: true})
		var toolErr *errs.ControlError
		if !errors.As(err, &toolErr) || toolErr.Code != "UI_DUMP_FAILED" {
			t.Fatalf("expected UI_DUMP_FAILED, got %v", err)
		}
		if got := activeCap.Load(); got != 0 {
			t.Fatalf("expected 0 leaked screencap goroutines, got %d", got)
		}
		if got := capCanceled.Load(); got != 1 {
			t.Fatalf("expected screencap to observe cancellation, got %d", got)
		}
	})

	// 3. Screencap failure returns snapshot with ScreenshotCapture.Err populated.
	t.Run("screencap_failure_preserves_snapshot", func(t *testing.T) {
		runner := func(_ context.Context, _ string, args []string) (string, string, error) {
			if strings.Join(args, " ") == "devices" {
				return "List of devices attached\nSERIAL123\tdevice\n", "", nil
			}
			return "", "", nil
		}
		bytesRunner := func(ctx context.Context, name string, args []string) ([]byte, string, error) {
			joined := strings.Join(args, " ")
			if strings.Contains(joined, "uiautomator dump /dev/tty") {
				return []byte(sampleHierarchyXML), "", nil
			}
			if strings.Contains(joined, "screencap -p") {
				return nil, "device offline", errors.New("exit status 1")
			}
			out, stderr, err := runner(ctx, name, args)
			return []byte(out), stderr, err
		}

		ctrl := NewController(cfg, Options{ADBRunner: runner, ADBBytesRunner: bytesRunner})
		snap, cap, err := ctrl.SnapshotWithScreenshot(ctx, SnapshotOptions{}, ScreenshotOptions{Annotate: true})
		if err != nil {
			t.Fatalf("expected SnapshotWithScreenshot to return snapshot on screencap failure, got err=%v", err)
		}
		if snap["element_count"].(int) != 5 {
			t.Fatalf("expected populated snapshot, got %+v", snap)
		}
		var toolErr *errs.ControlError
		if !errors.As(cap.Err, &toolErr) || toolErr.Code != "SCREENSHOT_FAILED" {
			t.Fatalf("expected SCREENSHOT_FAILED in cap.Err, got %v", cap.Err)
		}
	})
}

func TestObserveAfterActionSnapshotAndScreenshotBestEffort(t *testing.T) {
	cfg, _ := config.ReadConfig(func(string) (string, bool) { return "", false })
	ctx := context.Background()
	pngData := makeTestPNG(t, 540, 1200, color.RGBA{R: 70, G: 120, B: 200, A: 255})

	// 1. Concurrent overlap populates both snapshot and annotated screenshot with matching snapshot_id.
	t.Run("concurrent_success", func(t *testing.T) {
		var arrived atomic.Int32
		bothStarted := make(chan struct{})
		runner := func(_ context.Context, _ string, args []string) (string, string, error) {
			joined := strings.Join(args, " ")
			switch {
			case joined == "devices":
				return "List of devices attached\nSERIAL123\tdevice\n", "", nil
			case strings.Contains(joined, "wm size"):
				return "Physical size: 1080x2400\n", "", nil
			case strings.Contains(joined, "dumpsys window displays"):
				return "mCurrentFocus=Window{abc u0 com.example.chat/.MainActivity}\n", "", nil
			default:
				return "", "", nil
			}
		}
		bytesRunner := func(ctx context.Context, name string, args []string) ([]byte, string, error) {
			joined := strings.Join(args, " ")
			if strings.Contains(joined, "uiautomator dump /dev/tty") || strings.Contains(joined, "screencap -p") {
				if arrived.Add(1) == 2 {
					close(bothStarted)
				}
				select {
				case <-bothStarted:
				case <-time.After(1500 * time.Millisecond):
					return nil, "not concurrent", errors.New("not concurrent")
				case <-ctx.Done():
					return nil, "", ctx.Err()
				}
			}
			if strings.Contains(joined, "uiautomator dump /dev/tty") {
				return []byte(sampleHierarchyXML), "", nil
			}
			if strings.Contains(joined, "screencap -p") {
				return pngData, "", nil
			}
			out, stderr, err := runner(ctx, name, args)
			return []byte(out), stderr, err
		}

		ctrl := NewController(cfg, Options{ADBRunner: runner, ADBBytesRunner: bytesRunner})
		payload := ctrl.observeAfterAction(ctx, map[string]any{"ok": true}, ObserveOptions{
			IncludeSnapshot:    true,
			IncludeScreenshot:  true,
			AnnotateScreenshot: true,
		})
		if _, hasErr := payload["observation_error"]; hasErr {
			t.Fatalf("unexpected observation_error: %+v", payload["observation_error"])
		}
		snap, ok := payload["snapshot"].(map[string]any)
		if !ok {
			t.Fatalf("expected snapshot in payload, got %+v", payload)
		}
		cap, hasShot := ExtractObservedScreenshot(payload)
		if !hasShot || cap.Err != nil || cap.Data == "" {
			t.Fatalf("expected valid observed screenshot, got hasShot=%v cap=%+v", hasShot, cap)
		}
		if snap["snapshot_id"] != cap.Meta["snapshot_id"] || cap.Meta["annotated_count"].(int) < 3 {
			t.Fatalf("expected matching snapshot_id and annotations: snap=%+v meta=%+v", snap, cap.Meta)
		}
	})

	// 2. Snapshot failure does not cancel screencap, records observation_error, and omits stale refs/snapshot_id.
	t.Run("snapshot_failure_preserves_screenshot", func(t *testing.T) {
		var capCtxCanceled atomic.Int32
		runner := func(_ context.Context, _ string, args []string) (string, string, error) {
			if strings.Join(args, " ") == "devices" {
				return "List of devices attached\nSERIAL123\tdevice\n", "", nil
			}
			return "", "", nil
		}
		bytesRunner := func(ctx context.Context, name string, args []string) ([]byte, string, error) {
			joined := strings.Join(args, " ")
			if strings.Contains(joined, "uiautomator dump") {
				return nil, "ERROR: dump failed", errors.New("exit status 1")
			}
			if strings.Contains(joined, "screencap -p") {
				if err := sleepCtx(ctx, 25*time.Millisecond); err != nil {
					capCtxCanceled.Add(1)
					return nil, "", err
				}
				return pngData, "", nil
			}
			out, stderr, err := runner(ctx, name, args)
			return []byte(out), stderr, err
		}

		ctrl := NewController(cfg, Options{ADBRunner: runner, ADBBytesRunner: bytesRunner})
		payload := ctrl.observeAfterAction(ctx, map[string]any{"ok": true}, ObserveOptions{
			IncludeSnapshot:    true,
			IncludeScreenshot:  true,
			AnnotateScreenshot: true,
		})
		if got := capCtxCanceled.Load(); got != 0 {
			t.Fatalf("expected screencap not to be canceled on snapshot failure, got %d", got)
		}
		if _, hasSnap := payload["snapshot"]; hasSnap {
			t.Fatalf("expected snapshot to be omitted on failure, got %+v", payload["snapshot"])
		}
		obsErr, ok := payload["observation_error"].(errs.ErrorDescription)
		if !ok || obsErr.Code != "UI_DUMP_FAILED" {
			t.Fatalf("expected UI_DUMP_FAILED observation_error, got %+v", payload["observation_error"])
		}
		cap, hasShot := ExtractObservedScreenshot(payload)
		if !hasShot || cap.Err != nil || cap.Data == "" {
			t.Fatalf("expected screenshot to succeed despite snapshot failure, got hasShot=%v cap=%+v", hasShot, cap)
		}
		if cap.Meta["annotated"] != true || cap.Meta["annotated_count"] != 0 {
			t.Fatalf("expected unpopulated annotations on snapshot failure, got %+v", cap.Meta)
		}
		if _, hasSnapID := cap.Meta["snapshot_id"]; hasSnapID {
			t.Fatalf("expected snapshot_id to be omitted on snapshot failure, got %+v", cap.Meta)
		}
	})

	// 3. Screencap failure does not cancel snapshot and attaches SCREENSHOT_FAILED while keeping snapshot.
	t.Run("screencap_failure_preserves_snapshot", func(t *testing.T) {
		var snapCtxCanceled atomic.Int32
		runner := func(_ context.Context, _ string, args []string) (string, string, error) {
			if strings.Join(args, " ") == "devices" {
				return "List of devices attached\nSERIAL123\tdevice\n", "", nil
			}
			return "", "", nil
		}
		bytesRunner := func(ctx context.Context, name string, args []string) ([]byte, string, error) {
			joined := strings.Join(args, " ")
			if strings.Contains(joined, "uiautomator dump /dev/tty") {
				if err := sleepCtx(ctx, 25*time.Millisecond); err != nil {
					snapCtxCanceled.Add(1)
					return nil, "", err
				}
				return []byte(sampleHierarchyXML), "", nil
			}
			if strings.Contains(joined, "screencap -p") {
				return nil, "device offline", errors.New("exit status 1")
			}
			out, stderr, err := runner(ctx, name, args)
			return []byte(out), stderr, err
		}

		ctrl := NewController(cfg, Options{ADBRunner: runner, ADBBytesRunner: bytesRunner})
		payload := ctrl.observeAfterAction(ctx, map[string]any{"ok": true}, ObserveOptions{
			IncludeSnapshot:    true,
			IncludeScreenshot:  true,
			AnnotateScreenshot: true,
		})
		if got := snapCtxCanceled.Load(); got != 0 {
			t.Fatalf("expected snapshot not to be canceled on screencap failure, got %d", got)
		}
		if _, hasErr := payload["observation_error"]; hasErr {
			t.Fatalf("unexpected observation_error: %+v", payload["observation_error"])
		}
		snap, ok := payload["snapshot"].(map[string]any)
		if !ok || snap["element_count"].(int) != 5 {
			t.Fatalf("expected populated snapshot on screencap failure, got %+v", payload["snapshot"])
		}
		cap, hasShot := ExtractObservedScreenshot(payload)
		if !hasShot {
			t.Fatalf("expected observed screenshot error to be attached")
		}
		var toolErr *errs.ControlError
		if !errors.As(cap.Err, &toolErr) || toolErr.Code != "SCREENSHOT_FAILED" {
			t.Fatalf("expected SCREENSHOT_FAILED in cap.Err, got %v", cap.Err)
		}
	})
}

func TestDumpUIXMLFallbackSingleCommandAndShellExecution(t *testing.T) {
	cfg, _ := config.ReadConfig(func(string) (string, bool) { return "", false })
	ctx := context.Background()

	// 1. Single compound fallback call via ADBBytesRunner (not ADBRunner).
	t.Run("single_bytes_runner_fallback", func(t *testing.T) {
		var fallbackCmd string
		var bytesCalls, textFallbackCalls atomic.Int32

		runner := func(_ context.Context, _ string, args []string) (string, string, error) {
			joined := strings.Join(args, " ")
			if joined == "devices" {
				return "List of devices attached\nSERIAL123\tdevice\n", "", nil
			}
			if strings.Contains(joined, dumpTmpPath) {
				textFallbackCalls.Add(1)
			}
			return "", "", nil
		}
		bytesRunner := func(_ context.Context, _ string, args []string) ([]byte, string, error) {
			bytesCalls.Add(1)
			joined := strings.Join(args, " ")
			if strings.Contains(joined, "uiautomator dump /dev/tty") {
				return nil, "ERROR: /dev/tty unsupported", errors.New("exit status 1")
			}
			if len(args) >= 4 && args[2] == "shell" {
				fallbackCmd = args[3]
			}
			return []byte(sampleHierarchyXML), "", nil
		}

		ctrl := NewController(cfg, Options{ADBRunner: runner, ADBBytesRunner: bytesRunner})
		xml, err := ctrl.dumpUIXML(ctx, "SERIAL123")
		if err != nil {
			t.Fatalf("dumpUIXML fallback failed: %v", err)
		}
		if !strings.Contains(xml, "</hierarchy>") {
			t.Fatalf("expected valid XML, got %q", xml)
		}
		if got := bytesCalls.Load(); got != 2 {
			t.Fatalf("expected exactly 2 ADBBytesRunner calls (/dev/tty + 1 fallback), got %d", got)
		}
		if got := textFallbackCalls.Load(); got != 0 {
			t.Fatalf("expected 0 ADBRunner calls for fallback path, got %d", got)
		}

		// Execute the generated fallback command in /bin/sh with a stub uiautomator to verify cleanup and exit codes.
		if shPath, err := exec.LookPath("sh"); err == nil {
			tmpFile := t.TempDir() + "/chrome_control_ui.xml"
			script := strings.ReplaceAll(fallbackCmd, dumpTmpPath, tmpFile)

			// Success path: writes XML, streams XML to stdout, removes tmpFile.
			okHarness := `uiautomator() {
  printf '%s' '<hierarchy rotation="0"><node text="OK" bounds="[0,0][10,10]"/></hierarchy>' > "$2"
  echo "UI hierchary dumped to: $2"
}
` + script
			out, err := exec.Command(shPath, "-c", okHarness).CombinedOutput()
			if err != nil {
				t.Fatalf("sh fallback success harness failed: %v\noutput: %s", err, string(out))
			}
			if !strings.Contains(string(out), "</hierarchy>") {
				t.Fatalf("expected XML on stdout, got: %s", string(out))
			}
			if strings.Contains(string(out), "UI hierchary dumped") {
				t.Fatalf("expected dump preamble suppressed from stdout, got: %s", string(out))
			}
			if _, statErr := exec.Command(shPath, "-c", "test ! -e "+tmpFile).CombinedOutput(); statErr != nil {
				t.Fatalf("expected temp file %s to be removed after success", tmpFile)
			}

			// Failure path: dump writes partial file, prints stderr, exits 1 -> script exits 1 and still removes tmpFile.
			failHarness := `uiautomator() {
  printf 'partial' > "$2"
  echo "ERROR: could not get idle state" >&2
  return 1
}
` + script
			cmd := exec.Command(shPath, "-c", failHarness)
			var stdoutBuf, stderrBuf bytes.Buffer
			cmd.Stdout = &stdoutBuf
			cmd.Stderr = &stderrBuf
			if err := cmd.Run(); err == nil {
				t.Fatalf("expected non-zero exit when uiautomator fails")
			}
			if !strings.Contains(stderrBuf.String(), "ERROR: could not get idle state") {
				t.Fatalf("expected stderr preserved, got %q", stderrBuf.String())
			}
			if _, statErr := exec.Command(shPath, "-c", "test ! -e "+tmpFile).CombinedOutput(); statErr != nil {
				t.Fatalf("expected temp file %s to be removed after failure", tmpFile)
			}
		}
	})

	// 2. Fallback error preserves UI_DUMP_FAILED and stderr diagnostics.
	t.Run("fallback_failure_and_incomplete_xml", func(t *testing.T) {
		bytesRunnerFail := func(_ context.Context, _ string, args []string) ([]byte, string, error) {
			joined := strings.Join(args, " ")
			if strings.Contains(joined, "/dev/tty") {
				return nil, "tty failed", errors.New("exit status 1")
			}
			return nil, "ERROR: null root node returned", errors.New("exit status 1")
		}
		ctrl := NewController(cfg, Options{ADBBytesRunner: bytesRunnerFail})
		_, err := ctrl.dumpUIXML(ctx, "SERIAL123")
		var toolErr *errs.ControlError
		if !errors.As(err, &toolErr) || toolErr.Code != "UI_DUMP_FAILED" || !strings.Contains(toolErr.Message, "null root node") {
			t.Fatalf("expected UI_DUMP_FAILED with stderr detail, got %v", err)
		}

		bytesRunnerTrunc := func(_ context.Context, _ string, args []string) ([]byte, string, error) {
			joined := strings.Join(args, " ")
			if strings.Contains(joined, "/dev/tty") {
				return nil, "tty failed", errors.New("exit status 1")
			}
			return []byte("<hierarchy><node/>"), "", nil
		}
		ctrl2 := NewController(cfg, Options{ADBBytesRunner: bytesRunnerTrunc})
		_, err = ctrl2.dumpUIXML(ctx, "SERIAL123")
		if !errors.As(err, &toolErr) || toolErr.Code != "UI_DUMP_FAILED" {
			t.Fatalf("expected UI_DUMP_FAILED on incomplete XML, got %v", err)
		}
	})
}

func TestDumpUIXMLTTYCapabilityCaching(t *testing.T) {
	cfg, _ := config.ReadConfig(func(string) (string, bool) { return "", false })
	ctx := context.Background()

	t.Run("repeated_fallback_caches_per_serial", func(t *testing.T) {
		var ttyCalls, fallbackCalls atomic.Int32
		bytesRunner := func(_ context.Context, _ string, args []string) ([]byte, string, error) {
			joined := strings.Join(args, " ")
			if strings.Contains(joined, "uiautomator dump /dev/tty") {
				ttyCalls.Add(1)
				return nil, "ERROR: /dev/tty unsupported", errors.New("exit status 1")
			}
			fallbackCalls.Add(1)
			return []byte(sampleHierarchyXML), "", nil
		}

		ctrl := NewController(cfg, Options{ADBBytesRunner: bytesRunner})
		const iterations = 5
		for i := 0; i < iterations; i++ {
			xml, err := ctrl.dumpUIXML(ctx, "SERIAL123")
			if err != nil {
				t.Fatalf("dumpUIXML iteration %d failed: %v", i, err)
			}
			if !strings.Contains(xml, "</hierarchy>") {
				t.Fatalf("expected valid XML on iteration %d, got %q", i, xml)
			}
		}
		if got := ttyCalls.Load(); got != 1 {
			t.Fatalf("expected 1 /dev/tty probe across %d dumps, got %d", iterations, got)
		}
		if got := fallbackCalls.Load(); got != iterations {
			t.Fatalf("expected %d fallback calls, got %d", iterations, got)
		}
		if got := ttyCalls.Load() + fallbackCalls.Load(); got != iterations+1 {
			t.Fatalf("expected %d total ADB calls (N+1), got %d", iterations+1, got)
		}
	})

	t.Run("transient_dual_failures_do_not_poison_cache", func(t *testing.T) {
		var stage atomic.Int32
		var ttyCalls, fallbackCalls atomic.Int32
		bytesRunner := func(_ context.Context, _ string, args []string) ([]byte, string, error) {
			joined := strings.Join(args, " ")
			if strings.Contains(joined, "uiautomator dump /dev/tty") {
				ttyCalls.Add(1)
				if stage.Load() < 2 {
					return nil, "transient screen locked", errors.New("exit status 1")
				}
				return []byte(sampleHierarchyXML), "", nil
			}
			fallbackCalls.Add(1)
			if stage.Load() == 0 {
				return nil, "ERROR: null root node returned", errors.New("exit status 1")
			}
			return []byte("<hierarchy><node/>"), "", nil
		}

		ctrl := NewController(cfg, Options{ADBBytesRunner: bytesRunner})

		// First call: both /dev/tty and fallback return errors.
		if _, err := ctrl.dumpUIXML(ctx, "SERIAL123"); err == nil {
			t.Fatalf("expected error on dual failure")
		}
		// Second call: /dev/tty errors and fallback returns incomplete XML.
		stage.Store(1)
		if _, err := ctrl.dumpUIXML(ctx, "SERIAL123"); err == nil {
			t.Fatalf("expected error on incomplete fallback XML")
		}
		// Third call: /dev/tty should still be attempted and succeed on fast path.
		stage.Store(2)
		xml, err := ctrl.dumpUIXML(ctx, "SERIAL123")
		if err != nil {
			t.Fatalf("expected /dev/tty fast path to recover, got err=%v", err)
		}
		if !strings.Contains(xml, "</hierarchy>") {
			t.Fatalf("expected valid XML, got %q", xml)
		}
		if got := ttyCalls.Load(); got != 3 {
			t.Fatalf("expected /dev/tty to be probed all 3 times, got %d", got)
		}
		if got := fallbackCalls.Load(); got != 2 {
			t.Fatalf("expected 2 fallback attempts before recovery, got %d", got)
		}
	})

	t.Run("reset_on_set_serial", func(t *testing.T) {
		var ttyCalls, fallbackCalls atomic.Int32
		bytesRunner := func(_ context.Context, _ string, args []string) ([]byte, string, error) {
			joined := strings.Join(args, " ")
			if strings.Contains(joined, "uiautomator dump /dev/tty") {
				ttyCalls.Add(1)
				return nil, "ERROR: /dev/tty unsupported", errors.New("exit status 1")
			}
			fallbackCalls.Add(1)
			return []byte(sampleHierarchyXML), "", nil
		}

		ctrl := NewController(cfg, Options{ADBBytesRunner: bytesRunner})
		if _, err := ctrl.dumpUIXML(ctx, "SERIAL123"); err != nil {
			t.Fatalf("first dumpUIXML failed: %v", err)
		}
		if _, err := ctrl.dumpUIXML(ctx, "SERIAL123"); err != nil {
			t.Fatalf("second dumpUIXML failed: %v", err)
		}
		if got := ttyCalls.Load(); got != 1 {
			t.Fatalf("expected 1 /dev/tty probe before SetSerial, got %d", got)
		}

		ctrl.SetSerial("SERIAL123")
		if _, err := ctrl.dumpUIXML(ctx, "SERIAL123"); err != nil {
			t.Fatalf("post-SetSerial dumpUIXML failed: %v", err)
		}
		if got := ttyCalls.Load(); got != 2 {
			t.Fatalf("expected /dev/tty to be re-probed after SetSerial, got %d", got)
		}
		if got := fallbackCalls.Load(); got != 3 {
			t.Fatalf("expected 3 fallback calls total, got %d", got)
		}
	})

	t.Run("reset_on_serial_change_and_reconnect", func(t *testing.T) {
		var ttyCalls atomic.Int32
		runner := func(_ context.Context, _ string, args []string) (string, string, error) {
			if strings.Join(args, " ") == "devices" {
				return "List of devices attached\nSERIAL123\tdevice\nSERIAL456\tdevice\n", "", nil
			}
			return "", "", nil
		}
		bytesRunner := func(_ context.Context, _ string, args []string) ([]byte, string, error) {
			joined := strings.Join(args, " ")
			if strings.Contains(joined, "uiautomator dump /dev/tty") {
				ttyCalls.Add(1)
				return nil, "ERROR: /dev/tty unsupported", errors.New("exit status 1")
			}
			return []byte(sampleHierarchyXML), "", nil
		}

		ctrl := NewController(cfg, Options{ADBRunner: runner, ADBBytesRunner: bytesRunner})
		serial, err := ctrl.resolveSerial(ctx, "SERIAL123", false)
		if err != nil || serial != "SERIAL123" {
			t.Fatalf("resolveSerial SERIAL123 failed: serial=%q err=%v", serial, err)
		}
		if _, err := ctrl.dumpUIXML(ctx, serial); err != nil {
			t.Fatalf("dumpUIXML SERIAL123 #1 failed: %v", err)
		}
		if _, err := ctrl.dumpUIXML(ctx, serial); err != nil {
			t.Fatalf("dumpUIXML SERIAL123 #2 failed: %v", err)
		}
		if got := ttyCalls.Load(); got != 1 {
			t.Fatalf("expected 1 /dev/tty probe for SERIAL123, got %d", got)
		}

		// Switch serial -> cache must reset.
		serial2, err := ctrl.resolveSerial(ctx, "SERIAL456", false)
		if err != nil || serial2 != "SERIAL456" {
			t.Fatalf("resolveSerial SERIAL456 failed: serial=%q err=%v", serial2, err)
		}
		if _, err := ctrl.dumpUIXML(ctx, serial2); err != nil {
			t.Fatalf("dumpUIXML SERIAL456 #1 failed: %v", err)
		}
		if _, err := ctrl.dumpUIXML(ctx, serial2); err != nil {
			t.Fatalf("dumpUIXML SERIAL456 #2 failed: %v", err)
		}
		if got := ttyCalls.Load(); got != 2 {
			t.Fatalf("expected 2 /dev/tty probes after switching to SERIAL456, got %d", got)
		}

		// Reconnect on the same serial -> cache must reset.
		serial3, err := ctrl.resolveSerial(ctx, "SERIAL456", true)
		if err != nil || serial3 != "SERIAL456" {
			t.Fatalf("resolveSerial reconnect failed: serial=%q err=%v", serial3, err)
		}
		if _, err := ctrl.dumpUIXML(ctx, serial3); err != nil {
			t.Fatalf("dumpUIXML post-reconnect failed: %v", err)
		}
		if got := ttyCalls.Load(); got != 3 {
			t.Fatalf("expected 3 /dev/tty probes after reconnect, got %d", got)
		}
	})

	t.Run("stale_serial_does_not_pollute_cache", func(t *testing.T) {
		inFallback := make(chan struct{})
		releaseFallback := make(chan struct{})
		runner := func(_ context.Context, _ string, args []string) (string, string, error) {
			if strings.Join(args, " ") == "devices" {
				return "List of devices attached\nSERIAL_OLD\tdevice\nSERIAL_NEW\tdevice\n", "", nil
			}
			return "", "", nil
		}
		bytesRunner := func(_ context.Context, _ string, args []string) ([]byte, string, error) {
			joined := strings.Join(args, " ")
			if strings.Contains(joined, "uiautomator dump /dev/tty") {
				return nil, "ERROR: /dev/tty unsupported", errors.New("exit status 1")
			}
			if strings.Contains(joined, "SERIAL_OLD") {
				close(inFallback)
				<-releaseFallback
			}
			return []byte(sampleHierarchyXML), "", nil
		}

		ctrl := NewController(cfg, Options{ADBRunner: runner, ADBBytesRunner: bytesRunner})
		if _, err := ctrl.resolveSerial(ctx, "SERIAL_OLD", false); err != nil {
			t.Fatalf("resolveSerial SERIAL_OLD failed: %v", err)
		}

		errCh := make(chan error, 1)
		go func() {
			_, err := ctrl.dumpUIXML(ctx, "SERIAL_OLD")
			errCh <- err
		}()

		<-inFallback
		if _, err := ctrl.resolveSerial(ctx, "SERIAL_NEW", false); err != nil {
			t.Fatalf("resolveSerial SERIAL_NEW failed: %v", err)
		}
		close(releaseFallback)
		if err := <-errCh; err != nil {
			t.Fatalf("old dumpUIXML failed: %v", err)
		}

		ctrl.mu.Lock()
		cached := ctrl.dumpTTYUnsupportedSerial
		ctrl.mu.Unlock()
		if cached != "" {
			t.Fatalf("expected stale SERIAL_OLD not to populate cache after switch to SERIAL_NEW, got %q", cached)
		}
	})

	t.Run("concurrent_calls_under_race", func(t *testing.T) {
		bytesRunner := func(_ context.Context, _ string, args []string) ([]byte, string, error) {
			joined := strings.Join(args, " ")
			if strings.Contains(joined, "uiautomator dump /dev/tty") {
				return nil, "ERROR: /dev/tty unsupported", errors.New("exit status 1")
			}
			return []byte(sampleHierarchyXML), "", nil
		}

		ctrl := NewController(cfg, Options{ADBBytesRunner: bytesRunner})
		var wg sync.WaitGroup
		for g := 0; g < 8; g++ {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				for i := 0; i < 10; i++ {
					if id == 0 && i%3 == 0 {
						ctrl.SetSerial("SERIAL123")
					}
					if _, err := ctrl.dumpUIXML(ctx, "SERIAL123"); err != nil {
						t.Errorf("concurrent dumpUIXML failed: %v", err)
						return
					}
				}
			}(g)
		}
		wg.Wait()
	})
}

func TestObserveAfterActionWaitForCompletesBeforeScreencap(t *testing.T) {
	cfg, _ := config.ReadConfig(func(string) (string, bool) { return "", false })
	ctx := context.Background()
	pngData := makeTestPNG(t, 540, 1200, color.RGBA{R: 30, G: 80, B: 160, A: 255})

	var dumpCount atomic.Int32
	var screencapSawPremature atomic.Bool

	runner := func(_ context.Context, _ string, args []string) (string, string, error) {
		joined := strings.Join(args, " ")
		switch {
		case joined == "devices":
			return "List of devices attached\nSERIAL123\tdevice\n", "", nil
		case strings.Contains(joined, "wm size"):
			return "Physical size: 1080x2400\n", "", nil
		case strings.Contains(joined, "dumpsys window displays"):
			return "mCurrentFocus=Window{abc u0 com.example.chat/.MainActivity}\n", "", nil
		default:
			return "", "", nil
		}
	}
	bytesRunner := func(ctx context.Context, name string, args []string) ([]byte, string, error) {
		joined := strings.Join(args, " ")
		if strings.Contains(joined, "uiautomator dump /dev/tty") {
			if dumpCount.Add(1) < 2 {
				// First poll does NOT contain "Send" yet.
				return []byte(`<?xml version='1.0' encoding='UTF-8' standalone='yes' ?><hierarchy rotation="0"><node text="Loading" bounds="[0,0][100,100]" /></hierarchy>`), "", nil
			}
			return []byte(sampleHierarchyXML), "", nil
		}
		if strings.Contains(joined, "screencap -p") {
			if dumpCount.Load() < 2 {
				screencapSawPremature.Store(true)
			}
			return pngData, "", nil
		}
		out, stderr, err := runner(ctx, name, args)
		return []byte(out), stderr, err
	}

	ctrl := NewController(cfg, Options{ADBRunner: runner, ADBBytesRunner: bytesRunner})
	x, y := 100, 200
	res, err := ctrl.Tap(ctx, TapOptions{
		X: &x,
		Y: &y,
		ObserveOptions: ObserveOptions{
			WaitFor:            &WaitOptions{Text: "Send", TimeoutMS: 3000},
			IncludeSnapshot:    true,
			IncludeScreenshot:  true,
			AnnotateScreenshot: true,
		},
	})
	if err != nil {
		t.Fatalf("Tap with wait_for failed: %v", err)
	}
	if screencapSawPremature.Load() {
		t.Fatalf("screencap -p started before wait_for condition was met")
	}
	cap, ok := ExtractObservedScreenshot(res)
	if !ok || cap.Err != nil || cap.Data == "" {
		t.Fatalf("expected attached screenshot capture after wait_for, got ok=%v cap=%+v", ok, cap)
	}
}

func TestWaitLightweightUIPollingAndFinalization(t *testing.T) {
	cfg, _ := config.ReadConfig(func(string) (string, bool) { return "", false })
	ctx := context.Background()

	const initialXML = `<?xml version='1.0' encoding='UTF-8' standalone='yes' ?><hierarchy rotation="0"><node index="0" text="OldItem" resource-id="com.example.chat:id/old_item" class="android.widget.TextView" package="com.example.chat" bounds="[0,0][540,120]" /></hierarchy>`
	const loadingXML = `<?xml version='1.0' encoding='UTF-8' standalone='yes' ?><hierarchy rotation="0"><node index="0" text="Loading" resource-id="com.example.chat:id/loading" class="android.widget.TextView" package="com.example.chat" bounds="[0,0][540,120]" /></hierarchy>`

	t.Run("text_wait_5_polls_minimal_dumpsys_and_preserved_diff", func(t *testing.T) {
		var uiDumps, dumpsysCalls atomic.Int32
		var inWait atomic.Bool

		runner := func(_ context.Context, _ string, args []string) (string, string, error) {
			joined := strings.Join(args, " ")
			switch {
			case joined == "devices":
				return "List of devices attached\nSERIAL123\tdevice\n", "", nil
			case strings.Contains(joined, "wm size"):
				return "Physical size: 1080x2400\n", "", nil
			case strings.Contains(joined, "dumpsys window displays"):
				if inWait.Load() {
					dumpsysCalls.Add(1)
				}
				return "mCurrentFocus=Window{abc u0 com.example.chat/.MainActivity}\n", "", nil
			case strings.Contains(joined, "uiautomator dump /dev/tty"):
				if !inWait.Load() {
					return initialXML, "", nil
				}
				if uiDumps.Add(1) < 5 {
					return loadingXML, "", nil
				}
				return sampleHierarchyXML, "", nil
			default:
				return "", "", nil
			}
		}

		ctrl := NewController(cfg, Options{ADBRunner: runner})
		preSnap, err := ctrl.Snapshot(ctx, SnapshotOptions{})
		if err != nil {
			t.Fatalf("pre-wait Snapshot failed: %v", err)
		}
		if preSnap["snapshot_id"] != "asnap_1" {
			t.Fatalf("expected pre-wait snapshot_id asnap_1, got %v", preSnap["snapshot_id"])
		}

		inWait.Store(true)
		res, err := ctrl.Wait(ctx, WaitOptions{Text: "Send", TimeoutMS: 5000})
		if err != nil {
			t.Fatalf("Wait failed: %v", err)
		}
		if res["matched"] != true {
			t.Fatalf("expected matched=true, got %+v", res)
		}
		if got := uiDumps.Load(); got != 5 {
			t.Fatalf("expected 5 uiautomator dumps, got %d", got)
		}
		if got := dumpsysCalls.Load(); got != 1 {
			t.Fatalf("expected exactly 1 dumpsys call (on match only), got %d", got)
		}
		snap, ok := res["snapshot"].(map[string]any)
		if !ok {
			t.Fatalf("expected snapshot in wait result, got %+v", res)
		}
		if snap["snapshot_id"] != "asnap_2" {
			t.Fatalf("expected single snapSeq increment to asnap_2, got %v", snap["snapshot_id"])
		}
		changes, ok := snap["changes"].(map[string]any)
		if !ok {
			t.Fatalf("expected changes diff against pre-wait snapshot, got %+v", snap["changes"])
		}
		removed, _ := changes["removed"].([]string)
		foundOldItem := false
		for _, r := range removed {
			if strings.Contains(r, "OldItem") {
				foundOldItem = true
			}
			if strings.Contains(r, "Loading") {
				t.Fatalf("diff baseline was polluted by discarded poll: removed=%v", removed)
			}
		}
		if !foundOldItem {
			t.Fatalf("expected pre-wait element OldItem in changes.removed, got %v", removed)
		}
	})

	t.Run("resource_id_wait_5_polls_minimal_dumpsys_and_single_snap_seq", func(t *testing.T) {
		var uiDumps, dumpsysCalls atomic.Int32

		runner := func(_ context.Context, _ string, args []string) (string, string, error) {
			joined := strings.Join(args, " ")
			switch {
			case joined == "devices":
				return "List of devices attached\nSERIAL123\tdevice\n", "", nil
			case strings.Contains(joined, "wm size"):
				return "Physical size: 1080x2400\n", "", nil
			case strings.Contains(joined, "dumpsys window displays"):
				dumpsysCalls.Add(1)
				return "mCurrentFocus=Window{abc u0 com.example.chat/.MainActivity}\n", "", nil
			case strings.Contains(joined, "uiautomator dump /dev/tty"):
				if uiDumps.Add(1) < 5 {
					return loadingXML, "", nil
				}
				return sampleHierarchyXML, "", nil
			default:
				return "", "", nil
			}
		}

		ctrl := NewController(cfg, Options{ADBRunner: runner})
		res, err := ctrl.Wait(ctx, WaitOptions{ResourceID: "send_btn", TimeoutMS: 5000})
		if err != nil {
			t.Fatalf("Wait failed: %v", err)
		}
		if got := uiDumps.Load(); got != 5 {
			t.Fatalf("expected 5 uiautomator dumps, got %d", got)
		}
		if got := dumpsysCalls.Load(); got != 1 {
			t.Fatalf("expected exactly 1 dumpsys call, got %d", got)
		}
		snap, ok := res["snapshot"].(map[string]any)
		if !ok || snap["snapshot_id"] != "asnap_1" {
			t.Fatalf("expected snapshot_id asnap_1, got %+v", res["snapshot"])
		}
	})

	t.Run("text_and_package_wait_cancels_foreground_on_transient_dump_error", func(t *testing.T) {
		var dumpAttempts, dumpsysCalls atomic.Int32
		var fgCanceled atomic.Bool

		runner := func(callCtx context.Context, _ string, args []string) (string, string, error) {
			joined := strings.Join(args, " ")
			switch {
			case joined == "devices":
				return "List of devices attached\nSERIAL123\tdevice\n", "", nil
			case strings.Contains(joined, "wm size"):
				return "Physical size: 1080x2400\n", "", nil
			case strings.Contains(joined, "dumpsys window displays"):
				callNum := dumpsysCalls.Add(1)
				if callNum == 1 {
					// Block until sibling dumpUIXML failure cancels probeCtx.
					select {
					case <-callCtx.Done():
						fgCanceled.Store(true)
						return "", "", callCtx.Err()
					case <-time.After(2 * time.Second):
						return "mCurrentFocus=Window{abc u0 com.example.chat/.MainActivity}\n", "", nil
					}
				}
				return "mCurrentFocus=Window{abc u0 com.example.chat/.MainActivity}\n", "", nil
			case strings.Contains(joined, "uiautomator dump"):
				if dumpAttempts.Add(1) <= 2 {
					// Fail both /dev/tty and fallback file dump on poll 1.
					return "", "transient dump error", errors.New("exit status 1")
				}
				return sampleHierarchyXML, "", nil
			default:
				return "", "", nil
			}
		}

		ctrl := NewController(cfg, Options{ADBRunner: runner})
		res, err := ctrl.Wait(ctx, WaitOptions{
			Text:      "Send",
			Package:   "com.example.chat",
			TimeoutMS: 3000,
		})
		if err != nil {
			t.Fatalf("Wait failed: %v", err)
		}
		if res["matched"] != true {
			t.Fatalf("expected matched=true, got %+v", res)
		}
		if !fgCanceled.Load() {
			t.Fatalf("expected sibling currentForeground probe to be canceled on transient dumpUIXML error")
		}
		if got := dumpsysCalls.Load(); got != 2 {
			t.Fatalf("expected 2 dumpsys calls (1 canceled + 1 matched, none extra on finalize), got %d", got)
		}
	})

	t.Run("match_overlaps_screencap_with_metadata_and_attaches_screenshot", func(t *testing.T) {
		pngData := makeTestPNG(t, 540, 1200, color.RGBA{R: 20, G: 100, B: 180, A: 255})
		var uiDumps atomic.Int32
		var screencapPremature atomic.Bool
		var overlapped atomic.Bool

		fgStarted := make(chan struct{}, 1)
		capStarted := make(chan struct{}, 1)

		runner := func(_ context.Context, _ string, args []string) (string, string, error) {
			joined := strings.Join(args, " ")
			switch {
			case joined == "devices":
				return "List of devices attached\nSERIAL123\tdevice\n", "", nil
			case strings.Contains(joined, "wm size"):
				return "Physical size: 1080x2400\n", "", nil
			case strings.Contains(joined, "dumpsys window displays"):
				select {
				case fgStarted <- struct{}{}:
				default:
				}
				select {
				case <-capStarted:
					overlapped.Store(true)
				case <-time.After(500 * time.Millisecond):
				}
				return "mCurrentFocus=Window{abc u0 com.example.chat/.MainActivity}\n", "", nil
			default:
				return "", "", nil
			}
		}
		bytesRunner := func(callCtx context.Context, name string, args []string) ([]byte, string, error) {
			joined := strings.Join(args, " ")
			if strings.Contains(joined, "uiautomator dump /dev/tty") {
				if uiDumps.Add(1) < 2 {
					return []byte(loadingXML), "", nil
				}
				return []byte(sampleHierarchyXML), "", nil
			}
			if strings.Contains(joined, "screencap -p") {
				if uiDumps.Load() < 2 {
					screencapPremature.Store(true)
				}
				select {
				case capStarted <- struct{}{}:
				default:
				}
				select {
				case <-fgStarted:
					overlapped.Store(true)
				case <-time.After(500 * time.Millisecond):
				}
				return pngData, "", nil
			}
			out, stderr, err := runner(callCtx, name, args)
			return []byte(out), stderr, err
		}

		ctrl := NewController(cfg, Options{ADBRunner: runner, ADBBytesRunner: bytesRunner})
		res, err := ctrl.Wait(ctx, WaitOptions{
			Text:               "Send",
			TimeoutMS:          3000,
			IncludeScreenshot:  true,
			AnnotateScreenshot: true,
		})
		if err != nil {
			t.Fatalf("Wait failed: %v", err)
		}
		if screencapPremature.Load() {
			t.Fatalf("screencap -p started before wait condition matched")
		}
		if !overlapped.Load() {
			t.Fatalf("expected screencap -p and dumpsys window displays to overlap concurrently after match")
		}
		cap, ok := ExtractObservedScreenshot(res)
		if !ok || cap.Err != nil || cap.Data == "" {
			t.Fatalf("expected attached screenshot capture, got ok=%v cap=%+v", ok, cap)
		}
		if cap.Meta["snapshot_id"] != "asnap_1" {
			t.Fatalf("expected annotated screenshot snapshot_id=asnap_1, got %v", cap.Meta["snapshot_id"])
		}
	})

	t.Run("flag_secure_screencap_error_returns_matched_snapshot_with_err", func(t *testing.T) {
		runner := func(_ context.Context, _ string, args []string) (string, string, error) {
			joined := strings.Join(args, " ")
			switch {
			case joined == "devices":
				return "List of devices attached\nSERIAL123\tdevice\n", "", nil
			case strings.Contains(joined, "wm size"):
				return "Physical size: 1080x2400\n", "", nil
			case strings.Contains(joined, "dumpsys window displays"):
				return "mCurrentFocus=Window{abc u0 com.example.chat/.MainActivity}\n", "", nil
			default:
				return "", "", nil
			}
		}
		bytesRunner := func(callCtx context.Context, name string, args []string) ([]byte, string, error) {
			joined := strings.Join(args, " ")
			if strings.Contains(joined, "uiautomator dump /dev/tty") {
				return []byte(sampleHierarchyXML), "", nil
			}
			if strings.Contains(joined, "screencap -p") {
				return nil, "Status: -1 (FLAG_SECURE)", errors.New("exit status 1")
			}
			out, stderr, err := runner(callCtx, name, args)
			return []byte(out), stderr, err
		}

		ctrl := NewController(cfg, Options{ADBRunner: runner, ADBBytesRunner: bytesRunner})
		res, err := ctrl.Wait(ctx, WaitOptions{
			Text:              "Send",
			TimeoutMS:         2000,
			IncludeScreenshot: true,
		})
		if err != nil {
			t.Fatalf("expected matched wait to succeed even when screencap fails, got %v", err)
		}
		if res["matched"] != true {
			t.Fatalf("expected matched=true, got %+v", res)
		}
		if _, ok := res["snapshot"].(map[string]any); !ok {
			t.Fatalf("expected snapshot in result, got %+v", res)
		}
		cap, ok := ExtractObservedScreenshot(res)
		if !ok || cap.Err == nil {
			t.Fatalf("expected attached ScreenshotCapture with Err, got ok=%v cap=%+v", ok, cap)
		}
	})

	t.Run("timeout_finalizes_cached_probe_without_extra_dump", func(t *testing.T) {
		var uiDumps, dumpsysCalls atomic.Int32
		runner := func(_ context.Context, _ string, args []string) (string, string, error) {
			joined := strings.Join(args, " ")
			switch {
			case joined == "devices":
				return "List of devices attached\nSERIAL123\tdevice\n", "", nil
			case strings.Contains(joined, "wm size"):
				return "Physical size: 1080x2400\n", "", nil
			case strings.Contains(joined, "dumpsys window displays"):
				dumpsysCalls.Add(1)
				return "mCurrentFocus=Window{abc u0 com.example.chat/.MainActivity}\n", "", nil
			case strings.Contains(joined, "uiautomator dump /dev/tty"):
				uiDumps.Add(1)
				return loadingXML, "", nil
			default:
				return "", "", nil
			}
		}

		ctrl := NewController(cfg, Options{ADBRunner: runner})
		_, err := ctrl.Wait(ctx, WaitOptions{Text: "NeverAppears", TimeoutMS: 200})
		var toolErr *errs.ControlError
		if !errors.As(err, &toolErr) || toolErr.Code != "WAIT_TIMEOUT" {
			t.Fatalf("expected WAIT_TIMEOUT, got %v", err)
		}
		lastSnap, ok := toolErr.Details["last_snapshot"].(map[string]any)
		if !ok || lastSnap["snapshot_id"] != "asnap_1" {
			t.Fatalf("expected populated last_snapshot with asnap_1, got %+v", toolErr.Details["last_snapshot"])
		}
		if got := uiDumps.Load(); got != 2 {
			// Poll 1 at t=0, sleep 350ms -> poll 2 at t=350ms > 200ms deadline, finalize cached probe without extra dump.
			if got > 2 {
				t.Fatalf("expected no extra uiautomator dump on timeout finalization, got %d dumps", got)
			}
		}
		if got := dumpsysCalls.Load(); got != 1 {
			t.Fatalf("expected exactly 1 dumpsys call on timeout finalization, got %d", got)
		}
	})

	t.Run("timeout_falls_back_to_snapshot_when_no_probe_succeeded", func(t *testing.T) {
		var dumpAttempts atomic.Int32
		runner := func(_ context.Context, _ string, args []string) (string, string, error) {
			joined := strings.Join(args, " ")
			switch {
			case joined == "devices":
				return "List of devices attached\nSERIAL123\tdevice\n", "", nil
			case strings.Contains(joined, "wm size"):
				return "Physical size: 1080x2400\n", "", nil
			case strings.Contains(joined, "dumpsys window displays"):
				return "mCurrentFocus=Window{abc u0 com.example.chat/.MainActivity}\n", "", nil
			case strings.Contains(joined, "uiautomator dump"):
				// Fail all attempts during the first 2 polls (each poll tries /dev/tty + fallback = 2 calls),
				// then succeed on the timeout fallback c.Snapshot call.
				if dumpAttempts.Add(1) <= 4 {
					return "", "temporary error", errors.New("exit status 1")
				}
				return loadingXML, "", nil
			default:
				return "", "", nil
			}
		}

		ctrl := NewController(cfg, Options{ADBRunner: runner})
		_, err := ctrl.Wait(ctx, WaitOptions{Text: "NeverAppears", TimeoutMS: 200})
		var toolErr *errs.ControlError
		if !errors.As(err, &toolErr) || toolErr.Code != "WAIT_TIMEOUT" {
			t.Fatalf("expected WAIT_TIMEOUT, got %v", err)
		}
		lastSnap, ok := toolErr.Details["last_snapshot"].(map[string]any)
		if !ok || lastSnap["snapshot_id"] != "asnap_1" {
			t.Fatalf("expected fallback last_snapshot with asnap_1, got %+v", toolErr.Details["last_snapshot"])
		}
	})
}

func TestBatchCoalescedSingleShellExecution(t *testing.T) {
	cfg, _ := config.ReadConfig(func(string) (string, bool) { return "", false })
	ctx := context.Background()

	t.Run("three_step_ref_batch_regression", func(t *testing.T) {
		var mu sync.Mutex
		var actionShellScripts []string
		recording := false

		runner := func(_ context.Context, _ string, args []string) (string, string, error) {
			joined := strings.Join(args, " ")
			switch {
			case joined == "devices":
				return "List of devices attached\nSERIAL123\tdevice\n", "", nil
			case strings.Contains(joined, "wm size"):
				return "Physical size: 1080x2400\n", "", nil
			case strings.Contains(joined, "dumpsys window displays"):
				return "mCurrentFocus=Window{abc u0 com.example.chat/.MainActivity}\n", "", nil
			case strings.Contains(joined, "uiautomator dump /dev/tty"):
				return sampleHierarchyXML, "", nil
			default:
				if recording && len(args) >= 4 && args[2] == "shell" {
					mu.Lock()
					actionShellScripts = append(actionShellScripts, strings.Join(args[3:], " "))
					mu.Unlock()
				}
				return "", "", nil
			}
		}

		ctrl := NewController(cfg, Options{ADBRunner: runner})
		if _, err := ctrl.Snapshot(ctx, SnapshotOptions{}); err != nil {
			t.Fatalf("Snapshot error: %v", err)
		}
		recording = true
		res, err := ctrl.Batch(ctx, BatchOptions{
			Actions: []BatchStep{
				{Action: "type", Ref: "a2", Text: "hello world $1", PressEnter: false},
				{Action: "tap", Ref: "a3"},
				{Action: "key", Key: "back"},
			},
			ObserveOptions: ObserveOptions{IncludeSnapshot: false},
		})
		if err != nil {
			t.Fatalf("Batch error: %v", err)
		}
		if res["completed"] != true {
			t.Fatalf("expected completed batch: %+v", res)
		}
		if len(actionShellScripts) != 1 {
			t.Fatalf("regression: expected 3-step ref batch to run in 1 adb shell call, got %d: %v", len(actionShellScripts), actionShellScripts)
		}
		if len(actionShellScripts[0]) > maxTypeShellBytes {
			t.Fatalf("script exceeded %d bytes: %d", maxTypeShellBytes, len(actionShellScripts[0]))
		}
	})

	t.Run("all_coalescable_actions_single_shell_and_sh_execution", func(t *testing.T) {
		var mu sync.Mutex
		var actionShellScripts []string
		var observedTimeout time.Duration
		recording := false

		runner := func(callCtx context.Context, _ string, args []string) (string, string, error) {
			joined := strings.Join(args, " ")
			switch {
			case joined == "devices":
				return "List of devices attached\nSERIAL123\tdevice\n", "", nil
			case strings.Contains(joined, "wm size"):
				return "Physical size: 1080x2400\n", "", nil
			case strings.Contains(joined, "dumpsys window displays"):
				return "mCurrentFocus=Window{abc u0 com.example.chat/.MainActivity}\n", "", nil
			case strings.Contains(joined, "uiautomator dump /dev/tty"):
				return sampleHierarchyXML, "", nil
			default:
				if recording && len(args) >= 4 && args[2] == "shell" {
					mu.Lock()
					actionShellScripts = append(actionShellScripts, strings.Join(args[3:], " "))
					if dl, ok := callCtx.Deadline(); ok {
						observedTimeout = time.Until(dl)
					}
					mu.Unlock()
				}
				return "", "", nil
			}
		}

		ctrl := NewController(cfg, Options{ADBRunner: runner})
		if _, err := ctrl.Snapshot(ctx, SnapshotOptions{}); err != nil {
			t.Fatalf("Snapshot error: %v", err)
		}
		recording = true
		res, err := ctrl.Batch(ctx, BatchOptions{
			Actions: []BatchStep{
				{Action: "type", Ref: "a2", Text: "a'b $1", Clear: true, PressEnter: true},
				{Action: "tap", Ref: "a3", TapCount: 3},
				{Action: "swipe", Direction: "up", DurationMS: 300},
				{Action: "key", Key: "back"},
				{Action: "open_uri", URI: "https://example.com/?a=1&b=$2", Package: "com.example.chat"},
				{Action: "stop", Package: "com.example.chat"},
				{Action: "launch", Package: "com.example.chat", Activity: ".MainActivity$Inner"},
				{Action: "wait", Wait: &WaitOptions{MS: 250}},
			},
			ObserveOptions: ObserveOptions{IncludeSnapshot: false},
		})
		if err != nil {
			t.Fatalf("Batch error: %v", err)
		}
		if res["completed"] != true {
			t.Fatalf("expected completed batch: %+v", res)
		}
		results := res["results"].([]map[string]any)
		if len(results) != 8 {
			t.Fatalf("expected 8 results, got %d: %+v", len(results), results)
		}
		if len(actionShellScripts) != 1 {
			t.Fatalf("expected 1 coalesced adb shell call for all 8 actions, got %d: %v", len(actionShellScripts), actionShellScripts)
		}
		script := actionShellScripts[0]
		if len(script) > maxTypeShellBytes {
			t.Fatalf("script exceeded %d bytes: %d", maxTypeShellBytes, len(script))
		}
		// Expected extra timeout: 150ms (pre-type) + 160ms (2x80ms tap) + 300ms (swipe) + 250ms (wait) = 860ms.
		if observedTimeout < ctrl.actionTimeout()+700*time.Millisecond {
			t.Fatalf("expected scaled timeout >= %v, got %v", ctrl.actionTimeout()+700*time.Millisecond, observedTimeout)
		}

		// Execute the generated script in /bin/sh with fake commands to verify quoting, ordering, and markers.
		if shPath, err := exec.LookPath("sh"); err == nil {
			harness := `input() { printf 'INPUT:%s\n' "$*"; }
sleep() { printf 'SLEEP:%s\n' "$*"; }
am() { printf 'AM:%s\n' "$*"; }
cmd() { printf 'CMD:%s\n' "$*"; }
` + script
			out, err := exec.Command(shPath, "-c", harness).CombinedOutput()
			if err != nil {
				t.Fatalf("sh execution failed: %v\noutput: %s", err, string(out))
			}
			outStr := string(out)
			for _, want := range []string{
				"INPUT:tap 450 2170",
				"SLEEP:0.15",
				"INPUT:text a'b%s$1",
				"__cc_step_0__",
				"INPUT:tap 960 2170",
				"SLEEP:0.08",
				"__cc_step_1__",
				"INPUT:swipe 540 1860 540 540 300",
				"__cc_step_2__",
				"INPUT:keyevent KEYCODE_BACK",
				"__cc_step_3__",
				"AM:start -a android.intent.action.VIEW -d https://example.com/?a=1&b=$2 -p com.example.chat",
				"__cc_step_4__",
				"AM:force-stop com.example.chat",
				"__cc_step_5__",
				"AM:start -n com.example.chat/.MainActivity$Inner",
				"__cc_step_6__",
				"SLEEP:0.25",
			} {
				if !strings.Contains(outStr, want) {
					t.Fatalf("expected %q in sh output:\n%s", want, outStr)
				}
			}
		}
	})

	t.Run("ten_step_form_batch_single_call", func(t *testing.T) {
		var actionCalls atomic.Int32
		recording := false
		runner := func(_ context.Context, _ string, args []string) (string, string, error) {
			joined := strings.Join(args, " ")
			switch {
			case joined == "devices":
				return "List of devices attached\nSERIAL123\tdevice\n", "", nil
			case strings.Contains(joined, "wm size"):
				return "Physical size: 1080x2400\n", "", nil
			case strings.Contains(joined, "dumpsys window displays"):
				return "mCurrentFocus=Window{abc u0 com.example.chat/.MainActivity}\n", "", nil
			case strings.Contains(joined, "uiautomator dump /dev/tty"):
				return sampleHierarchyXML, "", nil
			default:
				if recording && len(args) >= 4 && args[2] == "shell" {
					actionCalls.Add(1)
				}
				return "", "", nil
			}
		}
		ctrl := NewController(cfg, Options{ADBRunner: runner})
		if _, err := ctrl.Snapshot(ctx, SnapshotOptions{}); err != nil {
			t.Fatalf("Snapshot error: %v", err)
		}
		recording = true
		x, y := 200, 300
		res, err := ctrl.Batch(ctx, BatchOptions{
			Actions: []BatchStep{
				{Action: "tap", Ref: "a2"},
				{Action: "type", Text: "alice@example.com"},
				{Action: "key", Key: "tab"},
				{Action: "type", Text: "secret123"},
				{Action: "wait", Wait: &WaitOptions{MS: 100}},
				{Action: "tap", X: &x, Y: &y, TapCount: 2},
				{Action: "swipe", Direction: "up"},
				{Action: "tap", Ref: "a3"},
				{Action: "wait", Wait: &WaitOptions{MS: 200}},
				{Action: "key", Key: "enter"},
			},
			ObserveOptions: ObserveOptions{IncludeSnapshot: false},
		})
		if err != nil {
			t.Fatalf("Batch error: %v", err)
		}
		if res["completed"] != true || len(res["results"].([]map[string]any)) != 10 {
			t.Fatalf("unexpected 10-step batch result: %+v", res)
		}
		if got := actionCalls.Load(); got != 1 {
			t.Fatalf("expected 10-step form batch to run in 1 adb shell call, got %d", got)
		}
	})
}

func TestBatchDynamicBarriersFlushBeforeInspection(t *testing.T) {
	cfg, _ := config.ReadConfig(func(string) (string, bool) { return "", false })
	ctx := context.Background()

	var mu sync.Mutex
	var trace []string
	recording := false

	runner := func(_ context.Context, _ string, args []string) (string, string, error) {
		joined := strings.Join(args, " ")
		switch {
		case joined == "devices":
			return "List of devices attached\nSERIAL123\tdevice\n", "", nil
		case strings.Contains(joined, "wm size"):
			return "Physical size: 1080x2400\n", "", nil
		case strings.Contains(joined, "dumpsys window displays"):
			return "mCurrentFocus=Window{abc u0 com.example.chat/.MainActivity}\n", "", nil
		case strings.Contains(joined, "uiautomator dump /dev/tty"):
			if recording {
				mu.Lock()
				trace = append(trace, "dump")
				mu.Unlock()
			}
			return sampleHierarchyXML, "", nil
		case strings.Contains(joined, "monkey -p com.example.chat"):
			if recording {
				mu.Lock()
				trace = append(trace, "monkey")
				mu.Unlock()
			}
			return "Events injected: 1\n", "", nil
		default:
			if recording && len(args) >= 4 && args[2] == "shell" {
				mu.Lock()
				trace = append(trace, "shell:"+strings.Join(args[3:], " "))
				mu.Unlock()
			}
			return "", "", nil
		}
	}

	ctrl := NewController(cfg, Options{ADBRunner: runner})
	if _, err := ctrl.Snapshot(ctx, SnapshotOptions{}); err != nil {
		t.Fatalf("Snapshot error: %v", err)
	}
	recording = true

	res, err := ctrl.Batch(ctx, BatchOptions{
		Actions: []BatchStep{
			{Action: "tap", Ref: "a2"},
			{Action: "type", Text: "hello"},
			{Action: "wait", Wait: &WaitOptions{Text: "Send", TimeoutMS: 1000}},
			{Action: "tap", Text: "Send"},
			{Action: "launch", Package: "com.example.chat"},
			{Action: "key", Key: "home"},
			{Action: "wait", Wait: &WaitOptions{MS: 100}},
		},
		ObserveOptions: ObserveOptions{IncludeSnapshot: false},
	})
	if err != nil {
		t.Fatalf("Batch error: %v", err)
	}
	if res["completed"] != true {
		t.Fatalf("expected completed batch: %+v", res)
	}
	if len(res["results"].([]map[string]any)) != 7 {
		t.Fatalf("expected 7 results, got %d", len(res["results"].([]map[string]any)))
	}

	// Verify exact barrier ordering:
	// 0: coalesced shell(tap a2 + type hello)
	// 1: dump (conditional wait for "Send")
	// 2: shell(input tap 960 2170) (text-targeted tap "Send" resolved from wait's refreshed snapshot)
	// 3: monkey (default-launcher launch)
	// 4: coalesced shell(key home + sleep 0.1)
	if len(trace) < 5 {
		t.Fatalf("unexpected trace: %v", trace)
	}
	if !strings.HasPrefix(trace[0], "shell:") || !strings.Contains(trace[0], "input tap 450 2170") || !strings.Contains(trace[0], "input text 'hello'") {
		t.Fatalf("expected coalesced pre-barrier chunk first, got %q (trace=%v)", trace[0], trace)
	}
	if trace[1] != "dump" {
		t.Fatalf("expected live UI dump after pre-barrier flush, got %q (trace=%v)", trace[1], trace)
	}
	last := trace[len(trace)-1]
	if !strings.HasPrefix(last, "shell:") || !strings.Contains(last, "input keyevent KEYCODE_HOME") || !strings.Contains(last, "sleep 0.1") {
		t.Fatalf("expected trailing deterministic steps coalesced into 1 shell call, got %q (trace=%v)", last, trace)
	}
	foundMonkey := false
	for _, entry := range trace {
		if entry == "monkey" {
			foundMonkey = true
			break
		}
	}
	if !foundMonkey {
		t.Fatalf("expected default-launcher launch to execute monkey barrier, trace=%v", trace)
	}
}

func TestBatchMidBatchFailureAndValidationAttribution(t *testing.T) {
	cfg, _ := config.ReadConfig(func(string) (string, bool) { return "", false })
	ctx := context.Background()

	t.Run("mid_chunk_command_failure_attributes_exact_step", func(t *testing.T) {
		shPath, err := exec.LookPath("sh")
		if err != nil {
			t.Skip("sh not available")
		}
		var stopCalled atomic.Bool
		runner := func(_ context.Context, _ string, args []string) (string, string, error) {
			joined := strings.Join(args, " ")
			if joined == "devices" {
				return "List of devices attached\nSERIAL123\tdevice\n", "", nil
			}
			if len(args) >= 4 && args[2] == "shell" {
				script := strings.Join(args[3:], " ")
				harness := `input() {
  if [ "$1" = "keyevent" ] && [ "$2" = "KEYCODE_BACK" ]; then
    echo "simulated key failure" >&2
    return 1
  fi
  return 0
}
am() {
  echo "AM_CALLED:$*"
  return 0
}
` + script
				cmd := exec.Command(shPath, "-c", harness)
				var stdout, stderr bytes.Buffer
				cmd.Stdout = &stdout
				cmd.Stderr = &stderr
				runErr := cmd.Run()
				if strings.Contains(stdout.String(), "AM_CALLED:") {
					stopCalled.Store(true)
				}
				return stdout.String(), stderr.String(), runErr
			}
			return "", "", nil
		}

		ctrl := NewController(cfg, Options{ADBRunner: runner})
		x, y := 100, 200
		res, err := ctrl.Batch(ctx, BatchOptions{
			Actions: []BatchStep{
				{Action: "tap", X: &x, Y: &y},
				{Action: "type", Text: "hello"},
				{Action: "key", Key: "back"},
				{Action: "stop", Package: "com.example.chat"},
			},
			ObserveOptions: ObserveOptions{IncludeSnapshot: false},
		})
		if err != nil {
			t.Fatalf("Batch returned unexpected top-level error: %v", err)
		}
		if res["completed"] != false || res["executed"] != true {
			t.Fatalf("expected partial batch completion, got %+v", res)
		}
		results := res["results"].([]map[string]any)
		if len(results) != 2 || results[0]["index"] != 0 || results[1]["index"] != 1 {
			t.Fatalf("expected exactly steps 0 and 1 in results, got %+v", results)
		}
		stopped, ok := res["stopped"].(map[string]any)
		if !ok {
			t.Fatalf("expected stopped map in response: %+v", res)
		}
		if stopped["index"] != 2 || stopped["action"] != "key" {
			t.Fatalf("expected stopped at index 2 (key), got %+v", stopped)
		}
		errInfo, _ := stopped["error"].(errs.ErrorDescription)
		if errInfo.Code != "ADB_ACTION_FAILED" {
			t.Fatalf("expected ADB_ACTION_FAILED, got %+v", stopped["error"])
		}
		if stopCalled.Load() {
			t.Fatalf("step 3 (stop) should never execute after step 2 fails")
		}
	})

	t.Run("mid_batch_validation_error_flushes_prior_and_stops", func(t *testing.T) {
		var shellCalls []string
		runner := func(_ context.Context, _ string, args []string) (string, string, error) {
			joined := strings.Join(args, " ")
			if joined == "devices" {
				return "List of devices attached\nSERIAL123\tdevice\n", "", nil
			}
			if len(args) >= 4 && args[2] == "shell" {
				shellCalls = append(shellCalls, strings.Join(args[3:], " "))
			}
			return "", "", nil
		}

		ctrl := NewController(cfg, Options{ADBRunner: runner})
		x, y := 100, 200
		res, err := ctrl.Batch(ctx, BatchOptions{
			Actions: []BatchStep{
				{Action: "tap", X: &x, Y: &y},
				{Action: "type", Text: "hello 🚀"},
				{Action: "key", Key: "back"},
			},
			ObserveOptions: ObserveOptions{IncludeSnapshot: false},
		})
		if err != nil {
			t.Fatalf("Batch returned unexpected top-level error: %v", err)
		}
		if res["completed"] != false {
			t.Fatalf("expected incomplete batch: %+v", res)
		}
		results := res["results"].([]map[string]any)
		if len(results) != 1 || results[0]["index"] != 0 {
			t.Fatalf("expected only step 0 in results, got %+v", results)
		}
		stopped := res["stopped"].(map[string]any)
		if stopped["index"] != 1 || stopped["action"] != "type" {
			t.Fatalf("expected stopped at index 1 (type), got %+v", stopped)
		}
		errInfo, _ := stopped["error"].(errs.ErrorDescription)
		if errInfo.Code != "UNSUPPORTED_CHARACTERS" {
			t.Fatalf("expected UNSUPPORTED_CHARACTERS, got %+v", stopped["error"])
		}
		if len(shellCalls) != 1 || strings.Contains(shellCalls[0], "KEYCODE_BACK") {
			t.Fatalf("expected only step 0 flushed and step 2 never executed, got %v", shellCalls)
		}
	})
}

func TestBatchLargeChunkingAndStandaloneTapTypeCoalescing(t *testing.T) {
	cfg, _ := config.ReadConfig(func(string) (string, bool) { return "", false })
	ctx := context.Background()

	t.Run("large_batch_chunks_strictly_under_4096_bytes", func(t *testing.T) {
		var chunks []string
		runner := func(_ context.Context, _ string, args []string) (string, string, error) {
			if strings.Join(args, " ") == "devices" {
				return "List of devices attached\nSERIAL123\tdevice\n", "", nil
			}
			if len(args) >= 4 && args[2] == "shell" {
				chunks = append(chunks, strings.Join(args[3:], " "))
			}
			return "", "", nil
		}

		ctrl := NewController(cfg, Options{ADBRunner: runner})
		x, y := 100, 200
		res, err := ctrl.Batch(ctx, BatchOptions{
			Actions: []BatchStep{
				{Action: "tap", X: &x, Y: &y},
				{Action: "type", Text: strings.Repeat("abcde ", 1000)},
				{Action: "key", Key: "enter"},
			},
			ObserveOptions: ObserveOptions{IncludeSnapshot: false},
		})
		if err != nil {
			t.Fatalf("Batch error: %v", err)
		}
		if res["completed"] != true || len(res["results"].([]map[string]any)) != 3 {
			t.Fatalf("unexpected batch result: %+v", res)
		}
		if len(chunks) < 2 {
			t.Fatalf("expected multiple chunks for >6KB batch, got %d", len(chunks))
		}
		for i, ch := range chunks {
			if len(ch) > maxTypeShellBytes {
				t.Fatalf("chunk %d exceeded %d bytes: %d", i, maxTypeShellBytes, len(ch))
			}
		}
	})

	t.Run("standalone_tap_count_3_single_shell_call", func(t *testing.T) {
		var shellCalls []string
		runner := func(_ context.Context, _ string, args []string) (string, string, error) {
			if strings.Join(args, " ") == "devices" {
				return "List of devices attached\nSERIAL123\tdevice\n", "", nil
			}
			if len(args) >= 4 && args[2] == "shell" {
				shellCalls = append(shellCalls, strings.Join(args[3:], " "))
			}
			return "", "", nil
		}

		ctrl := NewController(cfg, Options{ADBRunner: runner})
		x, y := 150, 250
		res, err := ctrl.Tap(ctx, TapOptions{X: &x, Y: &y, TapCount: 3})
		if err != nil {
			t.Fatalf("Tap error: %v", err)
		}
		if res["executed"] != true {
			t.Fatalf("unexpected Tap result: %+v", res)
		}
		if len(shellCalls) != 1 {
			t.Fatalf("expected TapCount=3 to run in 1 adb shell call, got %d: %v", len(shellCalls), shellCalls)
		}
		want := "input tap 150 250 && sleep 0.08 && input tap 150 250 && sleep 0.08 && input tap 150 250"
		if shellCalls[0] != want {
			t.Fatalf("unexpected TapCount=3 script:\ngot:  %q\nwant: %q", shellCalls[0], want)
		}
	})

	t.Run("standalone_type_with_ref_single_shell_call", func(t *testing.T) {
		var shellCalls []string
		recording := false
		runner := func(_ context.Context, _ string, args []string) (string, string, error) {
			joined := strings.Join(args, " ")
			switch {
			case joined == "devices":
				return "List of devices attached\nSERIAL123\tdevice\n", "", nil
			case strings.Contains(joined, "wm size"):
				return "Physical size: 1080x2400\n", "", nil
			case strings.Contains(joined, "dumpsys window displays"):
				return "mCurrentFocus=Window{abc u0 com.example.chat/.MainActivity}\n", "", nil
			case strings.Contains(joined, "uiautomator dump /dev/tty"):
				return sampleHierarchyXML, "", nil
			default:
				if recording && len(args) >= 4 && args[2] == "shell" {
					shellCalls = append(shellCalls, strings.Join(args[3:], " "))
				}
				return "", "", nil
			}
		}

		ctrl := NewController(cfg, Options{ADBRunner: runner})
		if _, err := ctrl.Snapshot(ctx, SnapshotOptions{}); err != nil {
			t.Fatalf("Snapshot error: %v", err)
		}
		recording = true
		res, err := ctrl.Type(ctx, TypeOptions{Ref: "a2", Text: "hello world", Clear: true, PressEnter: true})
		if err != nil {
			t.Fatalf("Type error: %v", err)
		}
		if res["executed"] != true || res["ref"] != "a2" {
			t.Fatalf("unexpected Type result: %+v", res)
		}
		if len(shellCalls) != 1 {
			t.Fatalf("expected Type with Ref to run in 1 adb shell call, got %d: %v", len(shellCalls), shellCalls)
		}
		if !strings.HasPrefix(shellCalls[0], "input tap 450 2170 && sleep 0.15 && (input keycombination 113 29 || true) && ") {
			t.Fatalf("unexpected Type with Ref script: %q", shellCalls[0])
		}
		if !strings.Contains(shellCalls[0], "input text 'hello%sworld'") || !strings.HasSuffix(shellCalls[0], " && input keyevent KEYCODE_ENTER") {
			t.Fatalf("expected text and enter in Type with Ref script: %q", shellCalls[0])
		}
	})
}

func BenchmarkControllerBatchSimulatedLatency(b *testing.B) {
	const simulatedADBLatency = 5 * time.Millisecond
	cfg, _ := config.ReadConfig(func(string) (string, bool) { return "", false })
	ctx := context.Background()

	newBenchCtrl := func() (*Controller, *atomic.Int64) {
		var shellCalls atomic.Int64
		runner := func(_ context.Context, _ string, args []string) (string, string, error) {
			joined := strings.Join(args, " ")
			switch {
			case joined == "devices":
				return "List of devices attached\nSERIAL123\tdevice\n", "", nil
			case strings.Contains(joined, "wm size"):
				return "Physical size: 1080x2400\n", "", nil
			case strings.Contains(joined, "dumpsys window displays"):
				return "mCurrentFocus=Window{abc u0 com.example.chat/.MainActivity}\n", "", nil
			case strings.Contains(joined, "uiautomator dump /dev/tty"):
				return sampleHierarchyXML, "", nil
			default:
				if len(args) >= 4 && args[2] == "shell" {
					shellCalls.Add(1)
					time.Sleep(simulatedADBLatency)
				}
				return "", "", nil
			}
		}
		ctrl := NewController(cfg, Options{ADBRunner: runner})
		if _, err := ctrl.Snapshot(ctx, SnapshotOptions{}); err != nil {
			b.Fatalf("Snapshot error: %v", err)
		}
		shellCalls.Store(0)
		return ctrl, &shellCalls
	}

	x, y := 200, 300
	steps := []BatchStep{
		{Action: "tap", X: &x, Y: &y},
		{Action: "type", Text: "alice@example.com"},
		{Action: "key", Key: "tab"},
		{Action: "type", Text: "secret123"},
		{Action: "wait", Wait: &WaitOptions{MS: 100}},
		{Action: "tap", X: &x, Y: &y, TapCount: 2},
		{Action: "swipe", Direction: "up"},
		{Action: "tap", X: &x, Y: &y},
		{Action: "open_uri", URI: "https://example.com"},
		{Action: "key", Key: "enter"},
	}

	b.Run("coalesced_10_step_batch", func(b *testing.B) {
		ctrl, shellCalls := newBenchCtrl()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			res, err := ctrl.Batch(ctx, BatchOptions{Actions: steps})
			if err != nil || res["completed"] != true {
				b.Fatalf("Batch failed: err=%v res=%+v", err, res)
			}
		}
		b.StopTimer()
		b.ReportMetric(float64(shellCalls.Load())/float64(b.N), "adb_calls/op")
	})

	b.Run("unbatched_10_step_sequential", func(b *testing.B) {
		ctrl, shellCalls := newBenchCtrl()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if _, err := ctrl.Tap(ctx, TapOptions{X: &x, Y: &y}); err != nil {
				b.Fatal(err)
			}
			if _, err := ctrl.Type(ctx, TypeOptions{Text: "alice@example.com"}); err != nil {
				b.Fatal(err)
			}
			if _, err := ctrl.Key(ctx, KeyOptions{Key: "tab"}); err != nil {
				b.Fatal(err)
			}
			if _, err := ctrl.Type(ctx, TypeOptions{Text: "secret123"}); err != nil {
				b.Fatal(err)
			}
			if _, err := ctrl.Tap(ctx, TapOptions{X: &x, Y: &y, TapCount: 2}); err != nil {
				b.Fatal(err)
			}
			if _, err := ctrl.Swipe(ctx, SwipeOptions{Direction: "up"}); err != nil {
				b.Fatal(err)
			}
			if _, err := ctrl.Tap(ctx, TapOptions{X: &x, Y: &y}); err != nil {
				b.Fatal(err)
			}
			if _, err := ctrl.Manage(ctx, ManageOptions{Operation: "open_uri", URI: "https://example.com"}); err != nil {
				b.Fatal(err)
			}
			if _, err := ctrl.Key(ctx, KeyOptions{Key: "enter"}); err != nil {
				b.Fatal(err)
			}
		}
		b.StopTimer()
		b.ReportMetric(float64(shellCalls.Load())/float64(b.N), "adb_calls/op")
	})
}

func TestStandaloneAndBatchActionParity(t *testing.T) {
	cfg, _ := config.ReadConfig(func(string) (string, bool) { return "", false })
	ctx := context.Background()

	newCtrl := func(onShell func(args []string) (string, string, error)) (*Controller, *[][]string) {
		var mu sync.Mutex
		var shellCalls [][]string
		runner := func(_ context.Context, _ string, args []string) (string, string, error) {
			joined := strings.Join(args, " ")
			switch {
			case joined == "devices":
				return "List of devices attached\nSERIAL123\tdevice\n", "", nil
			case strings.Contains(joined, "wm size"):
				mu.Lock()
				shellCalls = append(shellCalls, append([]string(nil), args...))
				mu.Unlock()
				return "Physical size: 1080x2400\n", "", nil
			case strings.Contains(joined, "monkey -p com.example.chat"):
				mu.Lock()
				shellCalls = append(shellCalls, append([]string(nil), args...))
				mu.Unlock()
				return "Events injected: 1\n", "", nil
			default:
				if len(args) >= 4 && args[2] == "shell" {
					mu.Lock()
					shellCalls = append(shellCalls, append([]string(nil), args...))
					mu.Unlock()
					if onShell != nil {
						return onShell(args)
					}
				}
				return "", "", nil
			}
		}
		return NewController(cfg, Options{ADBRunner: runner}), &shellCalls
	}

	assertErrParity := func(t *testing.T, standaloneErr error, batchRes map[string]any, batchErr error, wantCode, wantSubstr string) {
		t.Helper()
		if standaloneErr == nil {
			t.Fatalf("expected standalone error containing %q, got nil", wantSubstr)
		}
		if batchErr != nil {
			t.Fatalf("expected batch error in stopped map, got top-level err: %v", batchErr)
		}
		var toolErr *errs.ControlError
		if !errors.As(standaloneErr, &toolErr) {
			t.Fatalf("expected *errs.ControlError, got %T: %v", standaloneErr, standaloneErr)
		}
		if toolErr.Code != wantCode || !strings.Contains(toolErr.Message, wantSubstr) {
			t.Fatalf("standalone error mismatch: code=%q msg=%q wantCode=%q wantSubstr=%q", toolErr.Code, toolErr.Message, wantCode, wantSubstr)
		}
		stopped, ok := batchRes["stopped"].(map[string]any)
		if !ok {
			t.Fatalf("expected batch stopped entry, got %+v", batchRes)
		}
		errDesc, ok := stopped["error"].(errs.ErrorDescription)
		if !ok {
			t.Fatalf("expected stopped.error errs.ErrorDescription, got %T: %+v", stopped["error"], stopped)
		}
		if errDesc.Code != toolErr.Code || errDesc.Message != toolErr.Message || errDesc.Recovery != toolErr.Recovery {
			t.Fatalf("batch vs standalone error mismatch:\n  standalone: code=%q msg=%q recovery=%q\n  batch:      code=%q msg=%q recovery=%q",
				toolErr.Code, toolErr.Message, toolErr.Recovery, errDesc.Code, errDesc.Message, errDesc.Recovery)
		}
	}

	t.Run("swipe_clamping_and_directions", func(t *testing.T) {
		cases := []struct {
			name     string
			dir      string
			dist     float64
			dur      int
			wantCmd  string
			wantFrom map[string]int
			wantTo   map[string]int
			wantDur  int
		}{
			{
				name:     "default_distance_and_duration_up",
				dir:      "up",
				dist:     0,
				dur:      0,
				wantCmd:  "input swipe 540 1860 540 540 300",
				wantFrom: map[string]int{"x": 540, "y": 1860},
				wantTo:   map[string]int{"x": 540, "y": 540},
				wantDur:  300,
			},
			{
				name:     "min_clamped_distance_and_duration_down",
				dir:      "down",
				dist:     0.01,
				dur:      10,
				wantCmd:  "input swipe 540 1080 540 1320 50",
				wantFrom: map[string]int{"x": 540, "y": 1080},
				wantTo:   map[string]int{"x": 540, "y": 1320},
				wantDur:  50,
			},
			{
				name:     "max_clamped_distance_and_duration_left",
				dir:      "left",
				dist:     1.5,
				dur:      9999,
				wantCmd:  "input swipe 1026 1200 54 1200 5000",
				wantFrom: map[string]int{"x": 1026, "y": 1200},
				wantTo:   map[string]int{"x": 54, "y": 1200},
				wantDur:  5000,
			},
			{
				name:     "right_custom",
				dir:      "right",
				dist:     0.5,
				dur:      400,
				wantCmd:  "input swipe 270 1200 810 1200 400",
				wantFrom: map[string]int{"x": 270, "y": 1200},
				wantTo:   map[string]int{"x": 810, "y": 1200},
				wantDur:  400,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				ctrl1, calls1 := newCtrl(nil)
				sRes, err := ctrl1.Swipe(ctx, SwipeOptions{Direction: tc.dir, Distance: tc.dist, DurationMS: tc.dur})
				if err != nil {
					t.Fatalf("Swipe error: %v", err)
				}
				ctrl2, calls2 := newCtrl(nil)
				bRes, err := ctrl2.Batch(ctx, BatchOptions{
					Actions: []BatchStep{{Action: "swipe", Direction: tc.dir, Distance: tc.dist, DurationMS: tc.dur}},
				})
				if err != nil || bRes["completed"] != true {
					t.Fatalf("Batch swipe failed: err=%v res=%+v", err, bRes)
				}
				bEntry := bRes["results"].([]map[string]any)[0]
				if sRes["duration_ms"] != tc.wantDur || bEntry["duration_ms"] != tc.wantDur {
					t.Fatalf("duration mismatch: standalone=%v batch=%v want=%d", sRes["duration_ms"], bEntry["duration_ms"], tc.wantDur)
				}
				sFrom := sRes["from"].(map[string]any)
				bFrom := bEntry["from"].(map[string]any)
				sTo := sRes["to"].(map[string]any)
				bTo := bEntry["to"].(map[string]any)
				if sFrom["x"] != tc.wantFrom["x"] || sFrom["y"] != tc.wantFrom["y"] ||
					bFrom["x"] != tc.wantFrom["x"] || bFrom["y"] != tc.wantFrom["y"] ||
					sTo["x"] != tc.wantTo["x"] || sTo["y"] != tc.wantTo["y"] ||
					bTo["x"] != tc.wantTo["x"] || bTo["y"] != tc.wantTo["y"] {
					t.Fatalf("coords mismatch: standalone=(%v->%v) batch=(%v->%v)", sFrom, sTo, bFrom, bTo)
				}
				last1 := strings.Join((*calls1)[len(*calls1)-1][3:], " ")
				last2 := strings.Join((*calls2)[len(*calls2)-1][3:], " ")
				if last1 != tc.wantCmd || last2 != tc.wantCmd {
					t.Fatalf("adb command mismatch: standalone=%q batch=%q want=%q", last1, last2, tc.wantCmd)
				}
			})
		}

		// Invalid direction must match error and must not invoke wm size in batch mode.
		ctrl1, _ := newCtrl(nil)
		_, sErr := ctrl1.Swipe(ctx, SwipeOptions{Direction: "diagonal"})
		ctrl2, calls2 := newCtrl(nil)
		bRes, bErr := ctrl2.Batch(ctx, BatchOptions{Actions: []BatchStep{{Action: "swipe", Direction: "diagonal"}}})
		assertErrParity(t, sErr, bRes, bErr, "INVALID_ARGUMENTS", "direction must be up, down, left, or right.")
		if len(*calls2) != 0 {
			t.Fatalf("expected no shell/wm size calls on invalid batch swipe direction, got %v", *calls2)
		}

		// Missing direction and coordinates.
		_, sErr = ctrl1.Swipe(ctx, SwipeOptions{})
		bRes, bErr = ctrl2.Batch(ctx, BatchOptions{Actions: []BatchStep{{Action: "swipe"}}})
		assertErrParity(t, sErr, bRes, bErr, "INVALID_ARGUMENTS", "Provide direction or explicit x1, y1, x2, y2 coordinates.")
	})

	t.Run("key_dispatch_statusbar_and_errors", func(t *testing.T) {
		cases := []struct {
			name        string
			key         string
			longPress   bool
			wantKeycode string
			wantCmd     string
			wantErrAct  string
		}{
			{
				name:        "statusbar_notifications",
				key:         "notifications",
				wantKeycode: "STATUSBAR_NOTIFICATIONS",
				wantCmd:     "cmd statusbar expand-notifications",
				wantErrAct:  "notifications",
			},
			{
				name:        "statusbar_quick_settings",
				key:         "quick_settings",
				wantKeycode: "STATUSBAR_SETTINGS",
				wantCmd:     "cmd statusbar expand-settings",
				wantErrAct:  "quick_settings",
			},
			{
				name:        "longpress_keycode_fallback",
				key:         " keycode_menu ",
				longPress:   true,
				wantKeycode: "KEYCODE_MENU",
				wantCmd:     "input keyevent --longpress KEYCODE_MENU",
				wantErrAct:  "keyevent",
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				ctrl1, calls1 := newCtrl(nil)
				sRes, err := ctrl1.Key(ctx, KeyOptions{Key: tc.key, LongPress: tc.longPress})
				if err != nil {
					t.Fatalf("Key error: %v", err)
				}
				ctrl2, calls2 := newCtrl(nil)
				bRes, err := ctrl2.Batch(ctx, BatchOptions{
					Actions: []BatchStep{{Action: "key", Key: tc.key, LongPress: tc.longPress}},
				})
				if err != nil || bRes["completed"] != true {
					t.Fatalf("Batch key failed: err=%v res=%+v", err, bRes)
				}
				bEntry := bRes["results"].([]map[string]any)[0]
				if sRes["keycode"] != tc.wantKeycode || bEntry["keycode"] != tc.wantKeycode {
					t.Fatalf("keycode mismatch: standalone=%v batch=%v want=%q", sRes["keycode"], bEntry["keycode"], tc.wantKeycode)
				}
				cmd1 := strings.Join((*calls1)[0][3:], " ")
				cmd2 := strings.Join((*calls2)[0][3:], " ")
				if cmd1 != tc.wantCmd || cmd2 != tc.wantCmd {
					t.Fatalf("key command mismatch: standalone=%q batch=%q want=%q", cmd1, cmd2, tc.wantCmd)
				}

				// Verify identical wrapInputErr action name when ADB fails.
				failShell := func([]string) (string, string, error) {
					return "", "boom", errors.New("exit status 1")
				}
				fCtrl1, _ := newCtrl(failShell)
				_, sFailErr := fCtrl1.Key(ctx, KeyOptions{Key: tc.key, LongPress: tc.longPress})
				fCtrl2, _ := newCtrl(failShell)
				bFailRes, bFailErr := fCtrl2.Batch(ctx, BatchOptions{
					Actions: []BatchStep{{Action: "key", Key: tc.key, LongPress: tc.longPress}},
				})
				assertErrParity(t, sFailErr, bFailRes, bFailErr, "ADB_ACTION_FAILED", "Android "+tc.wantErrAct+" failed: boom")
			})
		}

		ctrl1, _ := newCtrl(nil)
		ctrl2, _ := newCtrl(nil)
		_, sErr := ctrl1.Key(ctx, KeyOptions{Key: "   "})
		bRes, bErr := ctrl2.Batch(ctx, BatchOptions{Actions: []BatchStep{{Action: "key", Key: "   "}}})
		assertErrParity(t, sErr, bRes, bErr, "INVALID_ARGUMENTS", "key is required.")

		_, sErr = ctrl1.Key(ctx, KeyOptions{Key: "not_a_key"})
		bRes, bErr = ctrl2.Batch(ctx, BatchOptions{Actions: []BatchStep{{Action: "key", Key: "not_a_key"}}})
		assertErrParity(t, sErr, bRes, bErr, "INVALID_ARGUMENTS", `Unsupported Android key "not_a_key".`)
	})

	t.Run("manage_launch_open_uri_stop_quoting_and_errors", func(t *testing.T) {
		// Launch with inner-class activity: standalone passes unquoted argv, batch quotes component.
		ctrl1, calls1 := newCtrl(nil)
		if _, err := ctrl1.Manage(ctx, ManageOptions{Operation: "launch", Package: "com.example.chat", Activity: ".MainActivity$Inner"}); err != nil {
			t.Fatalf("Manage launch error: %v", err)
		}
		ctrl2, calls2 := newCtrl(nil)
		bRes, err := ctrl2.Batch(ctx, BatchOptions{
			Actions: []BatchStep{{Action: "launch", Package: "com.example.chat", Activity: ".MainActivity$Inner"}},
		})
		if err != nil || bRes["completed"] != true {
			t.Fatalf("Batch launch failed: err=%v res=%+v", err, bRes)
		}
		if got := (*calls1)[0][len((*calls1)[0])-1]; got != "com.example.chat/.MainActivity$Inner" {
			t.Fatalf("expected unquoted standalone launch component arg, got %q", got)
		}
		if got := (*calls2)[0][3]; got != "am start -n 'com.example.chat/.MainActivity$Inner'" {
			t.Fatalf("expected shell-quoted batch launch script, got %q", got)
		}

		// Activity-less launch stays a batch barrier invoking monkey.
		ctrlBarrier, callsBarrier := newCtrl(nil)
		bRes, err = ctrlBarrier.Batch(ctx, BatchOptions{
			Actions: []BatchStep{{Action: "launch", Package: "com.example.chat"}},
		})
		if err != nil || bRes["completed"] != true {
			t.Fatalf("Batch activity-less launch failed: err=%v res=%+v", err, bRes)
		}
		if len(*callsBarrier) != 1 || !strings.Contains(strings.Join((*callsBarrier)[0], " "), "monkey -p com.example.chat") {
			t.Fatalf("expected monkey barrier call for activity-less launch, got %v", *callsBarrier)
		}

		// open_uri quotes URI in both standalone and batch.
		uri := "https://example.com/?a=1&b=$2"
		ctrl1, calls1 = newCtrl(nil)
		if _, err := ctrl1.Manage(ctx, ManageOptions{Operation: "open_uri", URI: uri, Package: "com.example.chat"}); err != nil {
			t.Fatalf("Manage open_uri error: %v", err)
		}
		ctrl2, calls2 = newCtrl(nil)
		bRes, err = ctrl2.Batch(ctx, BatchOptions{
			Actions: []BatchStep{{Action: "open_uri", URI: uri, Package: "com.example.chat"}},
		})
		if err != nil || bRes["completed"] != true {
			t.Fatalf("Batch open_uri failed: err=%v res=%+v", err, bRes)
		}
		wantURI := "am start -a android.intent.action.VIEW -d 'https://example.com/?a=1&b=$2' -p com.example.chat"
		if got1, got2 := strings.Join((*calls1)[0][3:], " "), strings.Join((*calls2)[0][3:], " "); got1 != wantURI || got2 != wantURI {
			t.Fatalf("open_uri command mismatch:\n  standalone: %q\n  batch:      %q\n  want:       %q", got1, got2, wantURI)
		}

		// stop command parity.
		ctrl1, calls1 = newCtrl(nil)
		if _, err := ctrl1.Manage(ctx, ManageOptions{Operation: "stop", Package: "com.example.chat"}); err != nil {
			t.Fatalf("Manage stop error: %v", err)
		}
		ctrl2, calls2 = newCtrl(nil)
		bRes, err = ctrl2.Batch(ctx, BatchOptions{
			Actions: []BatchStep{{Action: "stop", Package: "com.example.chat"}},
		})
		if err != nil || bRes["completed"] != true {
			t.Fatalf("Batch stop failed: err=%v res=%+v", err, bRes)
		}
		if got1, got2 := strings.Join((*calls1)[0][3:], " "), strings.Join((*calls2)[0][3:], " "); got1 != "am force-stop com.example.chat" || got2 != "am force-stop com.example.chat" {
			t.Fatalf("stop command mismatch: standalone=%q batch=%q", got1, got2)
		}

		// Validation error parity across launch, open_uri, and stop.
		errCases := []struct {
			name   string
			manage ManageOptions
			step   BatchStep
			substr string
		}{
			{
				name:   "launch_invalid_package",
				manage: ManageOptions{Operation: "launch", Package: "bad pkg"},
				step:   BatchStep{Action: "launch", Package: "bad pkg"},
				substr: "Valid Android package name is required for launch.",
			},
			{
				name:   "launch_invalid_activity",
				manage: ManageOptions{Operation: "launch", Package: "com.example.chat", Activity: "bad;act"},
				step:   BatchStep{Action: "launch", Package: "com.example.chat", Activity: "bad;act"},
				substr: "Invalid Android activity name.",
			},
			{
				name:   "open_uri_missing_scheme",
				manage: ManageOptions{Operation: "open_uri", URI: "example.com/no-scheme"},
				step:   BatchStep{Action: "open_uri", URI: "example.com/no-scheme"},
				substr: "Valid URI with scheme is required for open_uri.",
			},
			{
				name:   "open_uri_too_long",
				manage: ManageOptions{Operation: "open_uri", URI: "https://example.com/" + strings.Repeat("a", 2040)},
				step:   BatchStep{Action: "open_uri", URI: "https://example.com/" + strings.Repeat("a", 2040)},
				substr: "Valid URI with scheme is required for open_uri.",
			},
			{
				name:   "open_uri_invalid_package",
				manage: ManageOptions{Operation: "open_uri", URI: "https://example.com", Package: "bad pkg"},
				step:   BatchStep{Action: "open_uri", URI: "https://example.com", Package: "bad pkg"},
				substr: "Invalid Android package name.",
			},
			{
				name:   "stop_invalid_package",
				manage: ManageOptions{Operation: "stop", Package: "bad pkg"},
				step:   BatchStep{Action: "stop", Package: "bad pkg"},
				substr: "Valid Android package name is required for stop.",
			},
		}
		for _, tc := range errCases {
			t.Run(tc.name, func(t *testing.T) {
				c1, _ := newCtrl(nil)
				_, sErr := c1.Manage(ctx, tc.manage)
				c2, _ := newCtrl(nil)
				bRes, bErr := c2.Batch(ctx, BatchOptions{Actions: []BatchStep{tc.step}})
				assertErrParity(t, sErr, bRes, bErr, "INVALID_ARGUMENTS", tc.substr)
			})
		}
	})
}

func TestParseBoundsASCIIAndAllocs(t *testing.T) {
	cases := []struct {
		name   string
		raw    string
		want   Rect
		wantOK bool
	}{
		{
			name:   "standard_positive",
			raw:    "[0,120][1080,240]",
			want:   Rect{X: 0, Y: 120, Width: 1080, Height: 120, CX: 540, CY: 180},
			wantOK: true,
		},
		{
			name:   "negative_origin",
			raw:    "[-100,-50][200,300]",
			want:   Rect{X: -100, Y: -50, Width: 300, Height: 350, CX: 50, CY: 125},
			wantOK: true,
		},
		{
			name:   "all_negative_valid_dimensions",
			raw:    "[-500,-200][-100,-50]",
			want:   Rect{X: -500, Y: -200, Width: 400, Height: 150, CX: -300, CY: -125},
			wantOK: true,
		},
		{
			name:   "trimmed_whitespace",
			raw:    "  [40,2100][860,2240]\t\n",
			want:   Rect{X: 40, Y: 2100, Width: 820, Height: 140, CX: 450, CY: 2170},
			wantOK: true,
		},
		{name: "zero_dimensions", raw: "[0,0][0,0]", wantOK: false},
		{name: "zero_width", raw: "[100,100][100,200]", wantOK: false},
		{name: "inverted_height", raw: "[0,200][100,100]", wantOK: false},
		{name: "empty", raw: "", wantOK: false},
		{name: "malformed_text", raw: "invalid", wantOK: false},
		{name: "trailing_junk", raw: "[0,0][10,10]x", wantOK: false},
		{name: "leading_plus", raw: "[+0,0][10,10]", wantOK: false},
		{name: "bare_minus", raw: "[-,0][10,10]", wantOK: false},
		{name: "missing_second_y", raw: "[0,0][10,]", wantOK: false},
		{name: "missing_closing_bracket", raw: "[0,0][10,10", wantOK: false},
		{name: "space_inside_coords", raw: "[0, 0][10,10]", wantOK: false},
		{name: "space_between_pairs", raw: "[0,0] [10,10]", wantOK: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := ParseBounds(tc.raw)
			if ok != tc.wantOK {
				t.Fatalf("ParseBounds(%q) ok=%v, want %v (rect=%+v)", tc.raw, ok, tc.wantOK, got)
			}
			if ok && got != tc.want {
				t.Fatalf("ParseBounds(%q) = %+v, want %+v", tc.raw, got, tc.want)
			}
		})
	}

	if allocs := testing.AllocsPerRun(100, func() {
		_, _ = ParseBounds("[-100,-50][200,300]")
	}); allocs != 0 {
		t.Fatalf("expected 0 allocs/op for ParseBounds, got %.1f", allocs)
	}
}

func TestParseHierarchyParity(t *testing.T) {
	t.Run("exact_max_elements_boundary", func(t *testing.T) {
		xmlDoc := `<hierarchy rotation="90">
			<node text="One" class="android.widget.TextView" package="com.example.app" bounds="[0,0][100,50]" />
			<node text="Two" class="android.widget.TextView" package="com.example.app" bounds="[0,50][100,100]" />
			<node text="Three" class="android.widget.TextView" package="com.example.app" bounds="[0,100][100,150]" />
		</hierarchy>`

		elems, pkg, rot, trunc, err := ParseHierarchy(xmlDoc, ParseOptions{MaxElements: 3})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(elems) != 3 || pkg != "com.example.app" || rot != 90 || trunc {
			t.Fatalf("exact boundary mismatch: len=%d pkg=%q rot=%d trunc=%v", len(elems), pkg, rot, trunc)
		}

		elems2, pkg2, rot2, trunc2, err := ParseHierarchy(xmlDoc, ParseOptions{MaxElements: 2})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(elems2) != 2 || pkg2 != "com.example.app" || rot2 != 90 || !trunc2 {
			t.Fatalf("exceeded boundary mismatch: len=%d pkg=%q rot=%d trunc=%v", len(elems2), pkg2, rot2, trunc2)
		}
		if elems2[0].Ref != "a1" || elems2[1].Ref != "a2" {
			t.Fatalf("unexpected refs: %+v", elems2)
		}
	})

	t.Run("root_package_discovered_after_truncation", func(t *testing.T) {
		xmlDoc := `<hierarchy rotation="0">
			<node text="One" class="android.widget.TextView" package="" bounds="[0,0][100,50]" />
			<node text="Two" class="android.widget.TextView" package="" bounds="[0,50][100,100]" />
			<node text="Three" class="android.widget.TextView" package="" bounds="[0,100][100,150]" />
			<node text="Four" class="android.widget.TextView" package="com.late.pkg" bounds="[0,150][100,200]" />
		</hierarchy>`

		elems, pkg, _, trunc, err := ParseHierarchy(xmlDoc, ParseOptions{MaxElements: 2})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(elems) != 2 || !trunc || pkg != "com.late.pkg" {
			t.Fatalf("got len=%d trunc=%v pkg=%q, want len=2 trunc=true pkg=com.late.pkg", len(elems), trunc, pkg)
		}
	})

	t.Run("clickable_container_synthesis_across_truncation_boundary", func(t *testing.T) {
		xmlDoc := `<hierarchy rotation="0">
			<node text="Header" class="android.widget.TextView" package="com.example.app" bounds="[0,0][100,50]" />
			<node text="" content-desc="" clickable="true" class="android.widget.LinearLayout" package="com.example.app" bounds="[0,50][500,250]">
				<node text="First &amp; Title" class="android.widget.TextView" package="com.example.app" bounds="[0,50][200,100]" />
				<node text="" content-desc="Second Desc" class="android.widget.ImageView" package="com.example.app" bounds="[0,0][0,0]" />
				<node text="Third Line" class="android.widget.TextView" package="com.example.app" bounds="[0,100][200,150]" />
				<node text="Fourth Ignored" class="android.widget.TextView" package="com.example.app" bounds="[0,150][200,200]" />
			</node>
		</hierarchy>`

		elems, pkg, _, trunc, err := ParseHierarchy(xmlDoc, ParseOptions{MaxElements: 2})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(elems) != 2 || !trunc || pkg != "com.example.app" {
			t.Fatalf("got len=%d trunc=%v pkg=%q", len(elems), trunc, pkg)
		}
		wantDesc := "First & Title · Second Desc · Third Line"
		if elems[1].Ref != "a2" || elems[1].ContentDesc != wantDesc {
			t.Fatalf("got container %+v, want Ref=a2 ContentDesc=%q", elems[1], wantDesc)
		}
	})

	t.Run("filter_matches_synthesized_labels_with_preorder_refs", func(t *testing.T) {
		xmlDoc := `<hierarchy rotation="0">
			<node text="" content-desc="" clickable="true" resource-id="com.example.app:id/outer_no_match" class="android.widget.LinearLayout" package="com.example.app" bounds="[0,0][1080,400]">
				<node text="One" class="android.widget.TextView" package="com.example.app" bounds="[0,0][200,50]" />
				<node text="Two" class="android.widget.TextView" package="com.example.app" bounds="[0,50][200,100]" />
				<node text="Three" class="android.widget.TextView" package="com.example.app" bounds="[0,100][200,150]" />
				<node text="Target Fourth" class="android.widget.TextView" package="com.example.app" bounds="[0,150][200,200]" />
			</node>
			<node text="" content-desc="" clickable="true" resource-id="com.example.app:id/row_match" class="android.widget.LinearLayout" package="com.example.app" bounds="[0,400][1080,600]">
				<node text="Alice" class="android.widget.TextView" package="com.example.app" bounds="[0,400][200,450]" />
				<node text="Target Inside" class="android.widget.TextView" package="com.example.app" bounds="[0,450][200,500]" />
			</node>
		</hierarchy>`

		elems, _, _, trunc, err := ParseHierarchy(xmlDoc, ParseOptions{Filter: "target", MaxElements: 10})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if trunc || len(elems) != 3 {
			t.Fatalf("got len=%d trunc=%v elems=%+v, want 3 elements without truncation", len(elems), trunc, elems)
		}
		if elems[0].Ref != "a1" || elems[0].Text != "Target Fourth" {
			t.Fatalf("elems[0] = %+v, want a1 Target Fourth", elems[0])
		}
		if elems[1].Ref != "a2" || elems[1].ShortID != "row_match" || elems[1].ContentDesc != "Alice · Target Inside" {
			t.Fatalf("elems[1] = %+v, want a2 row_match with synthesized desc", elems[1])
		}
		if elems[2].Ref != "a3" || elems[2].Text != "Target Inside" {
			t.Fatalf("elems[2] = %+v, want a3 Target Inside", elems[2])
		}

		// Filter with MaxElements=2 must truncate after emitting a1 and a2.
		elemsCap, _, _, truncCap, err := ParseHierarchy(xmlDoc, ParseOptions{Filter: "target", MaxElements: 2})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !truncCap || len(elemsCap) != 2 || elemsCap[0].Ref != "a1" || elemsCap[1].Ref != "a2" || elemsCap[1].ShortID != "row_match" {
			t.Fatalf("filtered cap mismatch: trunc=%v elems=%+v", truncCap, elemsCap)
		}
	})

	t.Run("framing_errors_and_max_clamping", func(t *testing.T) {
		if _, _, _, _, err := ParseHierarchy("no hierarchy here", ParseOptions{}); err == nil {
			t.Fatalf("expected error for missing <hierarchy>")
		}
		if _, _, _, _, err := ParseHierarchy("<hierarchy rotation=\"0\"><node />", ParseOptions{}); err == nil {
			t.Fatalf("expected error for missing </hierarchy>")
		}

		// >400 MaxElements clamps to 400.
		var sb strings.Builder
		sb.WriteString(`<hierarchy rotation="0">`)
		for i := range 450 {
			fmt.Fprintf(&sb, `<node text="Item %d" class="android.widget.TextView" package="com.example.app" bounds="[0,%d][100,%d]" />`, i, i*10, i*10+10)
		}
		sb.WriteString(`</hierarchy>`)
		elems, _, _, trunc, err := ParseHierarchy(sb.String(), ParseOptions{MaxElements: 999})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(elems) != 400 || !trunc {
			t.Fatalf("expected clamping to 400 with trunc=true, got len=%d trunc=%v", len(elems), trunc)
		}
	})
}

func TestParseHierarchyEarlyExitRegression(t *testing.T) {
	// 1. Verify malformed XML beyond the truncation point is not decoded.
	var sb strings.Builder
	sb.WriteString(`<hierarchy rotation="0">`)
	for i := range 20 {
		fmt.Fprintf(&sb, `<node text="Item %d" class="android.widget.TextView" package="com.example.app" bounds="[0,%d][100,%d]" />`, i, i*10, i*10+10)
	}
	sb.WriteString(`<node broken="<<<`) // malformed tail far after MaxElements=5
	sb.WriteString(`</hierarchy>`)

	elems, pkg, _, trunc, err := ParseHierarchy(sb.String(), ParseOptions{MaxElements: 5})
	if err != nil {
		t.Fatalf("expected early exit before malformed tail, got error: %v", err)
	}
	if len(elems) != 5 || !trunc || pkg != "com.example.app" {
		t.Fatalf("unexpected result: len=%d trunc=%v pkg=%q", len(elems), trunc, pkg)
	}

	// 2. Verify allocations stay near-constant between 500 and 3,000 nodes at MaxElements=150.
	xml500 := makeBenchHierarchyXML(500)
	xml3000 := makeBenchHierarchyXML(3000)

	allocs500 := testing.AllocsPerRun(5, func() {
		elems, _, _, trunc, err := ParseHierarchy(xml500, ParseOptions{MaxElements: 150})
		if err != nil || len(elems) != 150 || !trunc {
			t.Fatalf("unexpected 500-node parse result: len=%d trunc=%v err=%v", len(elems), trunc, err)
		}
	})
	allocs3000 := testing.AllocsPerRun(5, func() {
		elems, _, _, trunc, err := ParseHierarchy(xml3000, ParseOptions{MaxElements: 150})
		if err != nil || len(elems) != 150 || !trunc {
			t.Fatalf("unexpected 3000-node parse result: len=%d trunc=%v err=%v", len(elems), trunc, err)
		}
	})
	if allocs3000 > allocs500*1.25 {
		t.Fatalf("expected near-constant allocations across 500 vs 3,000 nodes, got %.0f vs %.0f", allocs500, allocs3000)
	}
}
