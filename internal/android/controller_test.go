package android

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"strings"
	"testing"

	"github.com/rendoarsandi/chrome-control/internal/config"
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

func TestControllerActionsAndBatch(t *testing.T) {
	var calls [][]string
	pngData := makeTestPNG(t, 540, 1200, color.RGBA{R: 80, G: 120, B: 200, A: 255})

	runner := func(_ context.Context, _ string, args []string) (string, string, error) {
		calls = append(calls, append([]string(nil), args...))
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
			calls = append(calls, append([]string(nil), args...))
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
		IncludeSnapshot: true,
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
	if _, err := ctrl.Type(ctx, TypeOptions{Text: "halo 🚀", IncludeSnapshot: false}); err == nil {
		t.Fatalf("expected error on non-ASCII text")
	}

	// 5. Screenshot with annotate
	b64, meta, err := ctrl.Screenshot(ctx, ScreenshotOptions{MaxDim: 600, Annotate: true})
	if err != nil || b64 == "" || meta["annotated"] != true {
		t.Fatalf("Screenshot failed: err=%v meta=%+v", err, meta)
	}

	// 6. Fallback when /dev/tty fails
	ctrl2 := NewController(cfg, Options{ADBRunner: func(_ context.Context, _ string, args []string) (string, string, error) {
		joined := strings.Join(args, " ")
		switch {
		case joined == "devices":
			return "List of devices attached\nSERIAL123\tdevice\n", "", nil
		case strings.Contains(joined, "uiautomator dump /dev/tty"):
			return "", "ERROR: could not get idle state", errors.New("exit status 1")
		case strings.Contains(joined, "uiautomator dump "+dumpTmpPath):
			return "UI hierchary dumped to: " + dumpTmpPath, "", nil
		case strings.Contains(joined, "cat "+dumpTmpPath):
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
