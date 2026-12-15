package preview

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/bilirec/bilirec/internal/modules/config"
	"github.com/bilirec/bilirec/internal/processors"
	pvs "github.com/bilirec/bilirec/internal/services/preview"
	"github.com/bilirec/bilirec/pkg/flv"
	"github.com/bilirec/bilirec/pkg/pipeline"
	"github.com/bilirec/bilirec/pkg/tailwindow"
	"github.com/gofiber/fiber/v3"
	"go.uber.org/fx"
)

func withPreviewTestConfig(t *testing.T) {
	bootConfigReadOnly(t)
}

func newControllerTestService(t *testing.T) *pvs.Service {
	t.Helper()
	return pvs.NewService(&config.Config{})
}

func ctrlFLVTag(tagType byte, ts uint32, data []byte) []byte {
	tag := flv.NewTagBytes(tagType, data)
	flv.SetTagTimestamp(tag, ts)
	return tag
}

func ctrlKey(ts uint32, marker byte) []byte {
	return ctrlFLVTag(flv.TagTypeVideo, ts, []byte{0x17, 0x01, 0x00, 0x00, 0x00, marker})
}

func ctrlVideoSeq() []byte {
	return ctrlFLVTag(flv.TagTypeVideo, 0, []byte{0x17, 0x00, 0x00, 0x00, 0x00, 0x01})
}

func ctrlAudioSeq() []byte {
	return ctrlFLVTag(flv.TagTypeAudio, 0, []byte{0xaf, 0x00, 0x12, 0x10})
}

func ctrlAudioRaw(ts uint32, marker byte) []byte {
	return ctrlFLVTag(flv.TagTypeAudio, ts, []byte{0xaf, 0x01, 0x11, marker})
}

func ctrlRebasedTag(tag []byte, ts uint32) []byte {
	cp := append([]byte(nil), tag...)
	flv.SetTagTimestamp(cp, ts)
	return cp
}

func ctrlJoin(parts ...[]byte) []byte {
	var out []byte
	for _, p := range parts {
		out = append(out, p...)
	}
	return out
}

func openCtrlTap(t *testing.T, svc *pvs.Service, roomID int, path, ext string, audioOnly bool) *pipeline.Pipe[[]byte] {
	t.Helper()
	if !filepath.IsAbs(path) {
		path = filepath.Join(t.TempDir(), path)
	}
	tail := tailwindow.New(tailwindow.DefaultMaxBytes)
	// A real writer + tap pipeline over a temporary file: the writer records
	// bytes and owns the shared tail window the preview reads from.
	writer := processors.NewBufferedStreamWriter(path,
		processors.WithTail(tail),
		processors.WithBufferSize(64*1024),
		processors.WithSkipSmallFlushThreshold(0),
		processors.WithFlushPeriod(time.Hour),
		processors.WithSyncPeriod(0),
		processors.WithColdCacheReleasePeriod(0),
		processors.WithDropFilePageCache(false),
		processors.WithSequentialWrite(false),
	)
	pipe := pipeline.New(writer)
	pipe.AddProcessors(svc.Tap(roomID, path, ext, audioOnly, tail))
	if err := pipe.Open(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pipe.Close)
	return pipe
}

func processCtrl(t *testing.T, pipe *pipeline.Pipe[[]byte], data []byte) {
	t.Helper()
	if _, err := pipe.Process(context.Background(), data); err != nil {
		t.Fatal(err)
	}
}

func waitInfoKeyframe(t *testing.T, svc *pvs.Service, roomID int) pvs.Info {
	t.Helper()
	from := 0.0
	deadline := time.Now().Add(3 * time.Second)
	for {
		info, err := svc.Info(roomID, &from)
		if err == nil && info.ResolvedStartSec != nil {
			full, err := svc.Info(roomID, nil)
			if err != nil {
				t.Fatal(err)
			}
			return full
		}
		if time.Now().After(deadline) {
			t.Fatalf("keyframe not indexed: info=%+v err=%v", info, err)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func startPreviewTestServer(t *testing.T, svc *pvs.Service) string {
	t.Helper()
	app := fiber.New()
	NewController(app, svc)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	go func() {
		_ = app.Listener(ln, fiber.ListenConfig{DisableStartupMessage: true})
	}()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		defer cancel()
		_ = app.ShutdownWithContext(ctx)
	})
	return "http://" + ln.Addr().String()
}

func readHTTPExact(t *testing.T, r io.Reader, n int) []byte {
	t.Helper()
	type result struct {
		data []byte
		err  error
	}
	ch := make(chan result, 1)
	go func() {
		buf := make([]byte, n)
		_, err := io.ReadFull(r, buf)
		ch <- result{data: buf, err: err}
	}()
	select {
	case x := <-ch:
		if x.err != nil {
			t.Fatalf("read %d body bytes: %v", n, x.err)
		}
		return x.data
	case <-time.After(5 * time.Second):
		t.Fatalf("timeout reading %d body bytes", n)
		return nil
	}
}

func TestMediaStreamsFromResolvedKeyframeHTTP(t *testing.T) {
	withPreviewTestConfig(t)
	svc := newControllerTestService(t)
	pipe := openCtrlTap(t, svc, 1, "a.flv", ".flv", false)
	seq := ctrlVideoSeq()
	keyA := ctrlKey(0, 'A')
	keyB := ctrlKey(1_000, 'B')
	keyC := ctrlKey(2_000, 'C')
	processCtrl(t, pipe, ctrlJoin(flv.NewFileHeaderBytes(), seq, keyA, keyB, keyC))
	info := waitInfoKeyframe(t, svc, 1)
	origin := info.OriginSec
	bootstrap := ctrlJoin(flv.NewFileHeaderBytes(), ctrlRebasedTag(seq, 0))

	baseURL := startPreviewTestServer(t, svc)
	from := origin + 1.5
	mediaURL := fmt.Sprintf("%s/preview/rooms/1/media?from=%s", baseURL, strconv.FormatFloat(from, 'f', -1, 64))
	resp, err := http.Get(mediaURL)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 256))
		resp.Body.Close()
		t.Fatalf("status=%d body=%s", resp.StatusCode, body)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "video/x-flv" {
		t.Fatalf("content-type=%s", ct)
	}
	if got := resp.Header.Get("X-Preview-Format"); got != "flv" {
		t.Fatalf("X-Preview-Format=%q", got)
	}
	startSec, err := strconv.ParseFloat(resp.Header.Get("X-Preview-Start"), 64)
	if err != nil || math.Abs(startSec-(origin+1.0)) > 1e-6 {
		t.Fatalf("X-Preview-Start=%q want %v", resp.Header.Get("X-Preview-Start"), origin+1.0)
	}
	edgeSec, err := strconv.ParseFloat(resp.Header.Get("X-Preview-Edge"), 64)
	if err != nil || math.Abs(edgeSec-(origin+2.0)) > 1e-6 {
		t.Fatalf("X-Preview-Edge=%q want %v", resp.Header.Get("X-Preview-Edge"), origin+2.0)
	}
	if cc := resp.Header.Get(fiber.HeaderCacheControl); cc != "no-store, no-cache, must-revalidate" {
		t.Fatalf("cache-control=%s", cc)
	}
	if resp.Header.Get("X-Accel-Buffering") != "no" {
		t.Fatal("expected X-Accel-Buffering: no")
	}
	want := ctrlJoin(bootstrap, ctrlRebasedTag(keyB, 0), ctrlRebasedTag(keyC, 1_000))
	got := readHTTPExact(t, resp.Body, len(want))
	if !bytes.Equal(got, want) {
		t.Fatalf("from stream mismatch: got %d want %d bytes", len(got), len(want))
	}

	// Without from: live edge resolves the latest keyframe (C).
	resp2, err := http.Get(baseURL + "/preview/rooms/1/media")
	if err != nil {
		t.Fatal(err)
	}
	if resp2.StatusCode != http.StatusOK {
		resp2.Body.Close()
		t.Fatalf("live media status=%d", resp2.StatusCode)
	}
	startLive, _ := strconv.ParseFloat(resp2.Header.Get("X-Preview-Start"), 64)
	if math.Abs(startLive-(origin+2.0)) > 1e-6 {
		t.Fatalf("live X-Preview-Start=%v want %v", startLive, origin+2.0)
	}
	wantLive := ctrlJoin(bootstrap, ctrlRebasedTag(keyC, 0))
	gotLive := readHTTPExact(t, resp2.Body, len(wantLive))
	if !bytes.Equal(gotLive, wantLive) {
		t.Fatalf("live stream mismatch: got %d want %d bytes", len(gotLive), len(wantLive))
	}
	// End the segment so the streaming handlers finish before server shutdown.
	pipe.Close()
	resp.Body.Close()
	resp2.Body.Close()
}

func TestMediaAudioOnlyBootstrapUsedInHTTP(t *testing.T) {
	withPreviewTestConfig(t)
	svc := newControllerTestService(t)
	pipe := openCtrlTap(t, svc, 3, "a.flv", ".flv", true)
	aSeq := ctrlAudioSeq()
	aRaw := ctrlAudioRaw(3_000, '4')
	processCtrl(t, pipe, ctrlJoin(flv.NewFileHeaderBytes(), aSeq, aRaw))
	waitInfoKeyframe(t, svc, 3)

	baseURL := startPreviewTestServer(t, svc)
	resp, err := http.Get(baseURL + "/preview/rooms/3/media")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status=%d", resp.StatusCode)
	}
	want := ctrlJoin(
		flv.NewFileHeaderBytesWithFlags(flv.TypeFlagAudio),
		ctrlRebasedTag(aSeq, 0),
		ctrlRebasedTag(aRaw, 0),
	)
	got := readHTTPExact(t, resp.Body, len(want))
	if !bytes.Equal(got, want) {
		t.Fatalf("audio-only body mismatch: got %d want %d", len(got), len(want))
	}
	pipe.Close()
}

func TestMediaRequiresRecording(t *testing.T) {
	withPreviewTestConfig(t)
	app := fiber.New()
	NewController(app, newControllerTestService(t))
	for _, path := range []string{
		"/preview/rooms/1/media",
		"/preview/rooms/1/info",
		"/preview/rooms/1/events",
		"/preview/rooms/1/info?from=-5",
	} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		resp, err := app.Test(req)
		if err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		if resp.StatusCode != http.StatusConflict {
			t.Fatalf("%s status=%d want 409", path, resp.StatusCode)
		}
		resp.Body.Close()
	}
}

func TestBadFromAndRoomIDReturn400(t *testing.T) {
	withPreviewTestConfig(t)
	app := fiber.New()
	NewController(app, newControllerTestService(t))
	for _, path := range []string{
		"/preview/rooms/abc/info",
		"/preview/rooms/0/info",
		"/preview/rooms/1/info?from=abc",
		"/preview/rooms/1/info?from=",
		"/preview/rooms/1/info?from=NaN",
		"/preview/rooms/1/info?from=Inf",
		"/preview/rooms/1/media?from=abc",
		"/preview/rooms/1/media?from=",
		"/preview/rooms/1/media?from=NaN",
		"/preview/rooms/1/events?from=abc",
	} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		resp, err := app.Test(req)
		if err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("%s status=%d want 400", path, resp.StatusCode)
		}
		resp.Body.Close()
	}
}

func TestInfoFieldsAndResolvedStartHTTP(t *testing.T) {
	withPreviewTestConfig(t)
	svc := newControllerTestService(t)
	pipe := openCtrlTap(t, svc, 2, "a.flv", ".flv", false)
	processCtrl(t, pipe, ctrlJoin(flv.NewFileHeaderBytes(), ctrlVideoSeq(), ctrlKey(0, 'A'), ctrlKey(2_000, 'B')))
	info := waitInfoKeyframe(t, svc, 2)

	app := fiber.New()
	NewController(app, svc)

	type infoResponse struct {
		Format           string   `json:"format"`
		AudioOnly        bool     `json:"audioOnly"`
		StartSec         float64  `json:"startSec"`
		EdgeSec          float64  `json:"edgeSec"`
		OriginSec        float64  `json:"originSec"`
		SegmentStart     string   `json:"segmentStart"`
		ResolvedStartSec *float64 `json:"resolvedStartSec"`
	}

	from := info.OriginSec + 2.5
	req := httptest.NewRequest(http.MethodGet, "/preview/rooms/2/info?from="+url.QueryEscape(strconv.FormatFloat(from, 'f', -1, 64)), nil)
	resp, err := app.Test(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status=%d", resp.StatusCode)
	}
	if cc := resp.Header.Get(fiber.HeaderCacheControl); cc != "no-store, no-cache, must-revalidate" {
		t.Fatalf("cache-control=%s", cc)
	}
	var got infoResponse
	if err := json.NewDecoder(resp.Body).Decode(&got); err != nil {
		t.Fatal(err)
	}
	if got.Format != "flv" || got.AudioOnly {
		t.Fatalf("format=%q audioOnly=%v", got.Format, got.AudioOnly)
	}
	if math.Abs(got.OriginSec-info.OriginSec) > 1e-9 || math.Abs(got.StartSec-info.StartSec) > 1e-9 || math.Abs(got.EdgeSec-info.EdgeSec) > 1e-9 {
		t.Fatalf("info fields mismatch: %+v vs %+v", got, info)
	}
	if got.SegmentStart == "" {
		t.Fatal("missing segmentStart")
	}
	if got.ResolvedStartSec == nil || math.Abs(*got.ResolvedStartSec-(info.OriginSec+2.0)) > 1e-6 {
		t.Fatalf("resolvedStartSec=%v want %v", got.ResolvedStartSec, info.OriginSec+2.0)
	}

	// Without from, resolvedStartSec must be absent.
	resp2, err := app.Test(httptest.NewRequest(http.MethodGet, "/preview/rooms/2/info", nil))
	if err != nil {
		t.Fatal(err)
	}
	defer resp2.Body.Close()
	var raw map[string]json.RawMessage
	if err := json.NewDecoder(resp2.Body).Decode(&raw); err != nil {
		t.Fatal(err)
	}
	if _, ok := raw["resolvedStartSec"]; ok {
		t.Fatal("resolvedStartSec must be omitted without from")
	}
}

func TestMediaUnknownFormatReturns409(t *testing.T) {
	withPreviewTestConfig(t)
	svc := newControllerTestService(t)
	openCtrlTap(t, svc, 4, "a.mp4", ".mp4", false)
	app := fiber.New()
	NewController(app, svc)
	for _, path := range []string{"/preview/rooms/4/media", "/preview/rooms/4/info"} {
		resp, err := app.Test(httptest.NewRequest(http.MethodGet, path, nil))
		if err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		if resp.StatusCode != http.StatusConflict {
			t.Fatalf("%s status=%d want 409", path, resp.StatusCode)
		}
		resp.Body.Close()
	}
}

func TestEventsFromReplayAndDedupHTTP(t *testing.T) {
	withPreviewTestConfig(t)
	dir := t.TempDir()
	videoPath := filepath.Join(dir, "a.flv")
	dupLine := `{"type":"gift","ts":5,"user":"u"}`
	sidecarBody := "" +
		`{"type":"danmaku","ts":1,"text":"old"}` + "\n" +
		dupLine + "\n" +
		`{"type":"danmaku","ts":10,"text":"kept"}` + "\n"
	if err := os.WriteFile(strings.TrimSuffix(videoPath, ".flv")+".jsonl", []byte(sidecarBody), 0o644); err != nil {
		t.Fatal(err)
	}
	svc := newControllerTestService(t)
	pipe := openCtrlTap(t, svc, 5, videoPath, ".flv", false)
	defer pipe.Close()
	baseURL := startPreviewTestServer(t, svc)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/preview/rooms/5/events?from=5", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("events status=%d", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("content-type=%q", ct)
	}
	// The SSE middleware sets Cache-Control: no-cache after the controller's
	// no-store headers; both prevent caching of the live event stream.
	if cc := resp.Header.Get(fiber.HeaderCacheControl); !strings.Contains(cc, "no-cache") {
		t.Fatalf("cache-control=%q", cc)
	}
	if resp.Header.Get("X-Accel-Buffering") != "no" {
		t.Fatal("expected X-Accel-Buffering: no")
	}
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 0, 16*1024), 256*1024)
	nextData := func() string {
		for sc.Scan() {
			line := sc.Text()
			if strings.HasPrefix(line, "data: ") {
				return strings.TrimPrefix(line, "data: ")
			}
		}
		t.Fatalf("SSE stream ended before expected event: %v", sc.Err())
		return ""
	}
	// Replayed lines ts >= from in file order, absolute timestamps (no rebase).
	if got := nextData(); got != dupLine {
		t.Fatalf("replayed[0]=%q want %q", got, dupLine)
	}
	if got := nextData(); got != `{"type":"danmaku","ts":10,"text":"kept"}` {
		t.Fatalf("replayed[1]=%q", got)
	}
	// Live event after replay.
	live := `{"type":"danmaku","ts":20,"text":"live"}`
	svc.PublishEvent(5, []byte(live))
	if got := nextData(); got != live {
		t.Fatalf("live=%q want %q", got, live)
	}
	// A live duplicate of a replayed line is dropped at the boundary; the next
	// distinct live line must be the one delivered.
	svc.PublishEvent(5, []byte(dupLine))
	next := `{"type":"gift","ts":21,"user":"v"}`
	svc.PublishEvent(5, []byte(next))
	if got := nextData(); got != next {
		t.Fatalf("boundary dedup failed: got %q want %q", got, next)
	}
	// Segment rotation still delivers the unchanged segment event.
	pipe.Close()
	if got := nextData(); got != `{"type":"segment"}` {
		t.Fatalf("segment event=%q", got)
	}
}

func bootConfigReadOnly(tb testing.TB) {
	tb.Helper()
	old := config.ReadOnly
	app := fx.New(config.Module, fx.NopLogger, fx.Invoke(func(*config.Config) {}))
	ctx := context.Background()
	if err := app.Start(ctx); err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() {
		_ = app.Stop(ctx)
		config.ReadOnly = old
	})
}
