package media_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dop251/goja"
	"github.com/rendoarsandi/chrome-control/internal/errs"
	"github.com/rendoarsandi/chrome-control/internal/media"
	"github.com/rendoarsandi/chrome-control/internal/safehttp"
)

func TestCountAndFindFrameMediaElementAt(t *testing.T) {
	vm := goja.New()
	setup := `
		function makeNode(id, tag, shadowRoot) {
			return { id, tag, shadowRoot: shadowRoot || null };
		}
		function makeRoot(nodes) {
			return {
				querySelectorAll(sel) {
					if (sel === '*') return nodes;
					const tags = sel.split(',').map(s => s.trim());
					return nodes.filter(n => tags.includes(n.tag));
				}
			};
		}
		const nestedShadow = makeRoot([
			makeNode('a2', 'audio'),
			makeNode('v3', 'video'),
		]);
		const hostShadow = makeRoot([
			makeNode('v2', 'video'),
			makeNode('nestedHost', 'div', nestedShadow),
		]);
		var document = makeRoot([
			makeNode('v1', 'video'),
			makeNode('a1', 'audio'),
			makeNode('host', 'div', hostShadow),
		]);
		const countAll = ` + media.CountFrameMediaElementsJS + `;
		const findAt = ` + media.FindFrameMediaElementAtJS + `;
	`
	if _, err := vm.RunString(setup); err != nil {
		t.Fatalf("failed to compile media JS helpers: %v", err)
	}

	cases := []struct {
		mediaType string
		wantIDs   []string
	}{
		{mediaType: "any", wantIDs: []string{"v1", "a1", "v2", "a2", "v3"}},
		{mediaType: "video", wantIDs: []string{"v1", "v2", "v3"}},
		{mediaType: "audio", wantIDs: []string{"a1", "a2"}},
	}

	for _, tc := range cases {
		t.Run("mediaType="+tc.mediaType, func(t *testing.T) {
			cntVal, err := vm.RunString(`countAll({mediaType: '` + tc.mediaType + `'})`)
			if err != nil {
				t.Fatalf("countAll failed: %v", err)
			}
			if got := cntVal.ToInteger(); got != int64(len(tc.wantIDs)) {
				t.Fatalf("countAll = %d, want %d", got, len(tc.wantIDs))
			}

			for i, wantID := range tc.wantIDs {
				elVal, err := vm.RunString(`(() => { const el = findAt({mediaType: '` + tc.mediaType + `', index: ` + strconv.Itoa(i) + `}); return el ? el.id : null; })()`)
				if err != nil {
					t.Fatalf("findAt(%d) failed: %v", i, err)
				}
				if got := elVal.Export(); got != wantID {
					t.Fatalf("findAt(%d) = %v, want %v", i, got, wantID)
				}
			}

			// Out-of-bounds and negative index return null.
			for _, idx := range []int{len(tc.wantIDs), 99, -1} {
				nullVal, err := vm.RunString(`findAt({mediaType: '` + tc.mediaType + `', index: ` + strconv.Itoa(idx) + `}) === null`)
				if err != nil || !nullVal.ToBoolean() {
					t.Fatalf("expected findAt(%d) === null, got %v err=%v", idx, nullVal, err)
				}
			}
		})
	}
}

func TestCollectFrameMediaJS(t *testing.T) {
	vm := goja.New()
	setup := `
		function makeSource(props) {
			const attrs = props.attrs || {};
			return {
				src: props.src || '',
				type: props.type || '',
				getAttribute(name) { return Object.prototype.hasOwnProperty.call(attrs, name) ? attrs[name] : null; },
			};
		}
		function makeMediaElement(opts) {
			const tag = opts.tag.toLowerCase();
			const attrs = opts.attrs || {};
			const sources = (opts.sources || []).map(makeSource);
			const tracks = opts.tracks || [];
			return {
				tag,
				tagName: tag.toUpperCase(),
				currentSrc: opts.currentSrc || '',
				poster: opts.poster || '',
				duration: opts.duration,
				currentTime: opts.currentTime,
				paused: opts.paused,
				muted: opts.muted,
				ended: opts.ended,
				playbackRate: opts.playbackRate,
				readyState: opts.readyState,
				videoWidth: opts.videoWidth,
				videoHeight: opts.videoHeight,
				textTracks: opts.textTracks || [],
				shadowRoot: opts.shadowRoot || null,
				getAttribute(name) { return Object.prototype.hasOwnProperty.call(attrs, name) ? attrs[name] : null; },
				querySelectorAll(sel) {
					if (sel === 'source') return sources;
					if (sel === 'track') return tracks;
					return [];
				},
			};
		}
		function makeRoot(nodes) {
			return {
				querySelectorAll(sel) {
					if (sel === '*') return nodes;
					const tags = sel.split(',').map(s => s.trim());
					return nodes.filter(n => tags.includes(n.tag));
				}
			};
		}

		const longCueText = 'x'.repeat(1200);
		const manyCues = [];
		for (let i = 0; i < 205; i++) {
			manyCues.push({
				startTime: i === 0 ? 1.23456 : i,
				endTime: i === 0 ? NaN : i + 0.5,
				text: i === 0 ? longCueText : 'cue-' + i,
			});
		}

		// Nested shadow DOM: audio with <source> fallback and non-finite duration/currentTime.
		const nestedShadow = makeRoot([
			makeMediaElement({
				tag: 'audio',
				sources: [
					{ src: '', type: 'audio/ogg' },
					{ attrs: { src: 'blob:https://example.test/nested-audio' }, type: 'audio/webm' },
				],
				tracks: [{ kind: 'captions', label: 'English', srclang: 'en', src: 'https://example.test/en.vtt' }],
				poster: 'https://example.test/ignored-for-audio.jpg',
				duration: Infinity,
				currentTime: NaN,
				paused: 0,
				muted: 1,
				ended: 0,
				playbackRate: 1.5,
				readyState: 3,
				videoWidth: 640,
				videoHeight: 480,
			}),
		]);

		// First-level shadow DOM: video using attribute src fallback and 205 cues (capped at 200).
		const hostShadow = makeRoot([
			makeMediaElement({
				tag: 'video',
				attrs: { src: 'https://example.test/shadow-video.mp4' },
				poster: 'https://example.test/poster.jpg',
				duration: 98.7654,
				currentTime: 12.3456,
				paused: true,
				muted: false,
				ended: true,
				playbackRate: 2,
				readyState: 4,
				videoWidth: 1920,
				videoHeight: 1080,
				textTracks: [
					{ kind: 'subtitles', language: 'en', label: 'EN', cues: manyCues },
					{ kind: 'chapters', language: 'en', label: 'Empty', cues: null },
				],
			}),
			{ tag: 'div', shadowRoot: nestedShadow },
		]);

		// Main document: video with currentSrc taking precedence over attribute/source.
		var document = makeRoot([
			makeMediaElement({
				tag: 'video',
				currentSrc: 'https://example.test/main-current.mp4',
				attrs: { src: 'https://example.test/main-attr.mp4' },
				sources: [{ src: 'https://example.test/main-source.mp4', type: 'video/mp4' }],
				duration: 10.0004,
				currentTime: 2.5555,
				paused: false,
				muted: true,
				ended: false,
				playbackRate: 1,
				readyState: 4,
				videoWidth: 1280,
				videoHeight: 720,
			}),
			{ tag: 'div', shadowRoot: hostShadow },
		]);

		const collect = ` + media.CollectFrameMediaJS + `;
	`
	if _, err := vm.RunString(setup); err != nil {
		t.Fatalf("failed to compile CollectFrameMediaJS: %v", err)
	}

	type sourceDesc struct {
		Src  string `json:"src"`
		Type string `json:"type"`
	}
	type trackDesc struct {
		Kind    string `json:"kind"`
		Label   string `json:"label"`
		Srclang string `json:"srclang"`
		Src     string `json:"src"`
	}
	type cueDesc struct {
		Kind     string   `json:"kind"`
		Language string   `json:"language"`
		Label    string   `json:"label"`
		Start    *float64 `json:"start"`
		End      *float64 `json:"end"`
		Text     string   `json:"text"`
	}
	type mediaItem struct {
		Index        int          `json:"index"`
		Tag          string       `json:"tag"`
		Src          string       `json:"src"`
		Sources      []sourceDesc `json:"sources"`
		Poster       string       `json:"poster"`
		Duration     *float64     `json:"duration"`
		CurrentTime  float64      `json:"current_time"`
		Paused       bool         `json:"paused"`
		Muted        bool         `json:"muted"`
		Ended        bool         `json:"ended"`
		PlaybackRate float64      `json:"playback_rate"`
		ReadyState   int          `json:"ready_state"`
		Width        int          `json:"width"`
		Height       int          `json:"height"`
		IsBlob       bool         `json:"is_blob"`
		Tracks       []trackDesc  `json:"tracks"`
		Cues         []cueDesc    `json:"cues"`
	}

	rawVal, err := vm.RunString(`JSON.stringify(collect({mediaType: 'any'}))`)
	if err != nil {
		t.Fatalf("collect(any) failed: %v", err)
	}
	var rawMaps []map[string]any
	if err := json.Unmarshal([]byte(rawVal.String()), &rawMaps); err != nil {
		t.Fatalf("failed to unmarshal raw maps: %v", err)
	}
	var items []mediaItem
	if err := json.Unmarshal([]byte(rawVal.String()), &items); err != nil {
		t.Fatalf("failed to unmarshal media items: %v", err)
	}

	if len(items) != 3 {
		t.Fatalf("len(items) = %d, want 3", len(items))
	}

	// Item 0: main document video (currentSrc wins, no cues key emitted).
	if items[0].Index != 0 || items[0].Tag != "video" || items[0].Src != "https://example.test/main-current.mp4" {
		t.Fatalf("unexpected item[0] identity: %+v", items[0])
	}
	if items[0].Duration == nil || *items[0].Duration != 10.0 || items[0].CurrentTime != 2.556 {
		t.Fatalf("unexpected item[0] timing: duration=%v current_time=%v", items[0].Duration, items[0].CurrentTime)
	}
	if items[0].Width != 1280 || items[0].Height != 720 || items[0].IsBlob {
		t.Fatalf("unexpected item[0] dimensions/blob: %+v", items[0])
	}
	if _, hasCues := rawMaps[0]["cues"]; hasCues {
		t.Fatalf("expected item[0] to omit cues key when empty")
	}

	// Item 1: shadow DOM video (attribute src fallback, rounded times, cues capped at 200 and truncated to 1000).
	if items[1].Index != 1 || items[1].Tag != "video" || items[1].Src != "https://example.test/shadow-video.mp4" {
		t.Fatalf("unexpected item[1] identity: %+v", items[1])
	}
	if items[1].Poster != "https://example.test/poster.jpg" || items[1].Width != 1920 || items[1].Height != 1080 {
		t.Fatalf("unexpected item[1] video fields: %+v", items[1])
	}
	if items[1].Duration == nil || *items[1].Duration != 98.765 || items[1].CurrentTime != 12.346 {
		t.Fatalf("unexpected item[1] timing: duration=%v current_time=%v", items[1].Duration, items[1].CurrentTime)
	}
	if !items[1].Paused || items[1].Muted || !items[1].Ended || items[1].PlaybackRate != 2 || items[1].ReadyState != 4 {
		t.Fatalf("unexpected item[1] playback state: %+v", items[1])
	}
	if len(items[1].Cues) != 200 {
		t.Fatalf("len(item[1].Cues) = %d, want 200", len(items[1].Cues))
	}
	firstCue := items[1].Cues[0]
	if firstCue.Kind != "subtitles" || firstCue.Language != "en" || firstCue.Label != "EN" {
		t.Fatalf("unexpected first cue metadata: %+v", firstCue)
	}
	if firstCue.Start == nil || *firstCue.Start != 1.235 || firstCue.End != nil {
		t.Fatalf("unexpected first cue times: start=%v end=%v", firstCue.Start, firstCue.End)
	}
	if len(firstCue.Text) != 1000 || firstCue.Text != strings.Repeat("x", 1000) {
		t.Fatalf("expected first cue text truncated to 1000 chars, got len=%d", len(firstCue.Text))
	}

	// Item 2: nested shadow DOM audio (<source> fallback, blob detection, tracks, non-finite times, audio-zeroed video fields).
	if items[2].Index != 2 || items[2].Tag != "audio" || items[2].Src != "blob:https://example.test/nested-audio" {
		t.Fatalf("unexpected item[2] identity: %+v", items[2])
	}
	if !items[2].IsBlob || items[2].Poster != "" || items[2].Width != 0 || items[2].Height != 0 {
		t.Fatalf("unexpected item[2] audio/blob fields: %+v", items[2])
	}
	if items[2].Duration != nil || items[2].CurrentTime != 0 {
		t.Fatalf("expected non-finite duration=nil and current_time=0, got duration=%v current_time=%v", items[2].Duration, items[2].CurrentTime)
	}
	if items[2].Paused || !items[2].Muted || items[2].Ended {
		t.Fatalf("unexpected item[2] playback flags: %+v", items[2])
	}
	if len(items[2].Sources) != 1 || items[2].Sources[0].Src != "blob:https://example.test/nested-audio" || items[2].Sources[0].Type != "audio/webm" {
		t.Fatalf("unexpected item[2] sources: %+v", items[2].Sources)
	}
	if len(items[2].Tracks) != 1 || items[2].Tracks[0].Kind != "captions" || items[2].Tracks[0].Label != "English" || items[2].Tracks[0].Srclang != "en" || items[2].Tracks[0].Src != "https://example.test/en.vtt" {
		t.Fatalf("unexpected item[2] tracks: %+v", items[2].Tracks)
	}

	// Filter by mediaType='audio' returns only the nested shadow audio element with index 0.
	audioRaw, err := vm.RunString(`JSON.stringify(collect({mediaType: 'audio'}))`)
	if err != nil {
		t.Fatalf("collect(audio) failed: %v", err)
	}
	var audioItems []mediaItem
	if err := json.Unmarshal([]byte(audioRaw.String()), &audioItems); err != nil {
		t.Fatalf("failed to unmarshal audio items: %v", err)
	}
	if len(audioItems) != 1 || audioItems[0].Index != 0 || audioItems[0].Tag != "audio" {
		t.Fatalf("unexpected collect(audio) items: %+v", audioItems)
	}
}

func TestInspectElementMediaJS(t *testing.T) {
	vm := goja.New()
	setup := `
		const inspect = ` + media.InspectElementMediaJS + `;
		function makeElement(opts) {
			const attrs = opts.attrs || {};
			const sources = (opts.sources || []).map(s => ({
				src: s.src || '',
				type: s.type || '',
				getAttribute(name) { return s.attrs && Object.prototype.hasOwnProperty.call(s.attrs, name) ? s.attrs[name] : null; },
			}));
			const tracks = opts.tracks || [];
			return {
				tagName: opts.tagName,
				currentSrc: opts.currentSrc || '',
				duration: opts.duration,
				currentTime: opts.currentTime,
				paused: opts.paused,
				muted: opts.muted,
				ended: opts.ended,
				getAttribute(name) { return Object.prototype.hasOwnProperty.call(attrs, name) ? attrs[name] : null; },
				querySelectorAll(sel) {
					if (sel === 'source') return sources;
					if (sel === 'track') return tracks;
					return [];
				},
			};
		}
	`
	if _, err := vm.RunString(setup); err != nil {
		t.Fatalf("failed to compile InspectElementMediaJS: %v", err)
	}

	type inspectResult struct {
		Tag         string              `json:"tag"`
		Src         string              `json:"src"`
		Sources     []map[string]string `json:"sources"`
		Tracks      []map[string]string `json:"tracks"`
		Duration    *float64            `json:"duration"`
		CurrentTime float64             `json:"current_time"`
		Paused      bool                `json:"paused"`
		Muted       bool                `json:"muted"`
		Ended       bool                `json:"ended"`
	}

	t.Run("finite_values_and_source_fallback", func(t *testing.T) {
		raw, err := vm.RunString(`JSON.stringify(inspect.call(makeElement({
			tagName: 'VIDEO',
			sources: [
				{ src: '', type: 'video/ogg' },
				{ attrs: { src: 'https://example.test/fallback.mp4' }, type: 'video/mp4' },
			],
			tracks: [{ kind: 'subtitles', label: 'FR', srclang: 'fr', src: 'https://example.test/fr.vtt' }],
			duration: 42.1236,
			currentTime: 5.6784,
			paused: true,
			muted: false,
			ended: false,
		})))`)
		if err != nil {
			t.Fatalf("inspect.call failed: %v", err)
		}
		var got inspectResult
		if err := json.Unmarshal([]byte(raw.String()), &got); err != nil {
			t.Fatalf("unmarshal failed: %v", err)
		}
		if got.Tag != "video" || got.Src != "https://example.test/fallback.mp4" {
			t.Fatalf("unexpected tag/src: %+v", got)
		}
		if got.Duration == nil || *got.Duration != 42.124 || got.CurrentTime != 5.678 {
			t.Fatalf("unexpected timing: duration=%v current_time=%v", got.Duration, got.CurrentTime)
		}
		if !got.Paused || got.Muted || got.Ended {
			t.Fatalf("unexpected playback flags: %+v", got)
		}
		if len(got.Sources) != 1 || got.Sources[0]["src"] != "https://example.test/fallback.mp4" || got.Sources[0]["type"] != "video/mp4" {
			t.Fatalf("unexpected sources: %+v", got.Sources)
		}
		if len(got.Tracks) != 1 || got.Tracks[0]["kind"] != "subtitles" || got.Tracks[0]["srclang"] != "fr" {
			t.Fatalf("unexpected tracks: %+v", got.Tracks)
		}
	})

	t.Run("non_finite_duration_and_current_time", func(t *testing.T) {
		raw, err := vm.RunString(`JSON.stringify(inspect.call(makeElement({
			tagName: 'AUDIO',
			attrs: { src: 'https://example.test/live.mp3' },
			duration: NaN,
			currentTime: Infinity,
			paused: 0,
			muted: 1,
			ended: 1,
		})))`)
		if err != nil {
			t.Fatalf("inspect.call failed: %v", err)
		}
		var rawMap map[string]any
		if err := json.Unmarshal([]byte(raw.String()), &rawMap); err != nil {
			t.Fatalf("unmarshal map failed: %v", err)
		}
		if val, ok := rawMap["duration"]; !ok || val != nil {
			t.Fatalf("expected duration=null, got ok=%v val=%v", ok, val)
		}
		var got inspectResult
		if err := json.Unmarshal([]byte(raw.String()), &got); err != nil {
			t.Fatalf("unmarshal failed: %v", err)
		}
		if got.Tag != "audio" || got.Src != "https://example.test/live.mp3" {
			t.Fatalf("unexpected tag/src: %+v", got)
		}
		if got.Duration != nil || got.CurrentTime != 0 {
			t.Fatalf("expected duration=nil and current_time=0, got duration=%v current_time=%v", got.Duration, got.CurrentTime)
		}
		if got.Paused || !got.Muted || !got.Ended {
			t.Fatalf("unexpected playback flags: %+v", got)
		}
	})
}

func TestFetchMediaHTTPBlocksSSRFByDefault(t *testing.T) {
	var internalHits atomic.Int32
	var redirectHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/internal-probe":
			internalHits.Add(1)
			w.Header().Set("Content-Type", "audio/mpeg")
			_, _ = w.Write([]byte("internal-secret-bytes"))
		case "/redirect-probe":
			redirectHits.Add(1)
			http.Redirect(w, r, "/internal-probe", http.StatusFound)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	for _, path := range []string{"/internal-probe", "/redirect-probe"} {
		t.Run(path, func(t *testing.T) {
			_, _, err := media.FetchMediaHTTPWithOptions(context.Background(), srv.URL+path, "", 5*time.Second, media.MaxMediaBytes, media.FetchOptions{})
			if err == nil {
				t.Fatalf("expected %s to be blocked by SSRF filter", path)
			}
			var ce *errs.ControlError
			if !errors.As(err, &ce) || ce.Code != safehttp.ErrCodeTargetBlocked {
				t.Fatalf("expected ControlError %s, got %v", safehttp.ErrCodeTargetBlocked, err)
			}
		})
	}
	if internalHits.Load() != 0 || redirectHits.Load() != 0 {
		t.Fatalf("expected 0 hits on loopback server, got internal=%d redirect=%d", internalHits.Load(), redirectHits.Load())
	}

	// Explicit AllowLocalHTTP opt-in permits local fetches (including redirects within local server).
	data, mimeType, err := media.FetchMediaHTTPWithOptions(context.Background(), srv.URL+"/redirect-probe", "", 5*time.Second, media.MaxMediaBytes, media.FetchOptions{
		AllowLocalHTTP: true,
	})
	if err != nil {
		t.Fatalf("expected AllowLocalHTTP fetch to succeed, got %v", err)
	}
	if string(data) != "internal-secret-bytes" || mimeType != "audio/mpeg" {
		t.Fatalf("unexpected response: data=%q mime=%q", string(data), mimeType)
	}
}
