package preview

import (
	"errors"
	"math"
	"testing"
	"time"

	"github.com/bilirec/bilirec/pkg/flv"
)

func TestInfoFieldsAndFixedOrigin(t *testing.T) {
	h := newTestService(t)
	pipe := mustTap(t, h, 1, "a.flv", ".flv", false)

	// Give the segment some wall-clock runtime before the first media unit so
	// originSec is measurably positive.
	time.Sleep(25 * time.Millisecond)
	seq := flvTestVideoSeq1
	keyA := flvKeyTag(0, 'A')
	mustProcess(t, pipe, mustJoin(flv.NewFileHeaderBytes(), seq, keyA))
	waitForKeyframe(t, h, 1)

	info, err := h.Info(1, nil)
	if err != nil {
		t.Fatal(err)
	}
	if info.Format != "flv" || info.AudioOnly {
		t.Fatalf("format=%q audioOnly=%v", info.Format, info.AudioOnly)
	}
	if info.OriginSec <= 0 {
		t.Fatalf("originSec=%v want > 0", info.OriginSec)
	}
	if math.Abs(info.StartSec-info.OriginSec) > 1e-9 {
		t.Fatalf("startSec=%v want originSec=%v (first keyframe at media 0)", info.StartSec, info.OriginSec)
	}
	if math.Abs(info.EdgeSec-info.OriginSec) > 1e-9 {
		t.Fatalf("edgeSec=%v want originSec=%v", info.EdgeSec, info.OriginSec)
	}
	if info.ResolvedStartSec != nil {
		t.Fatalf("resolvedStartSec must be omitted without from: %v", *info.ResolvedStartSec)
	}
	segStart, err := time.Parse(time.RFC3339, info.SegmentStart)
	if err != nil {
		t.Fatalf("segmentStart %q is not RFC3339: %v", info.SegmentStart, err)
	}
	if d := time.Since(segStart); d < 0 || d > 5*time.Second {
		t.Fatalf("segmentStart %v is not near now (delta %v)", segStart, d)
	}

	// Feed another keyframe later; originSec must stay fixed while edge moves.
	time.Sleep(25 * time.Millisecond)
	keyB := flvKeyTag(2_000, 'B')
	mustProcess(t, pipe, keyB)
	deadline := time.Now().Add(2 * time.Second)
	var updated Info
	for {
		updated, err = h.Info(1, nil)
		if err == nil && updated.EdgeSec >= info.OriginSec+2.0-1e-9 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("edge did not advance: %+v", updated)
		}
		time.Sleep(2 * time.Millisecond)
	}
	if math.Abs(updated.OriginSec-info.OriginSec) > 1e-9 {
		t.Fatalf("originSec changed: %v -> %v", info.OriginSec, updated.OriginSec)
	}
	if math.Abs(updated.StartSec-info.OriginSec) > 1e-9 {
		t.Fatalf("startSec changed: %v", updated.StartSec)
	}
	if math.Abs(updated.EdgeSec-(info.OriginSec+2.0)) > 1e-6 {
		t.Fatalf("edgeSec=%v want %v", updated.EdgeSec, info.OriginSec+2.0)
	}

	// resolvedStartSec is only returned with from, and resolves to the latest
	// keyframe at or before from.
	from := info.OriginSec + 0.5
	resolved, err := h.Info(1, &from)
	if err != nil {
		t.Fatal(err)
	}
	if resolved.ResolvedStartSec == nil || math.Abs(*resolved.ResolvedStartSec-info.OriginSec) > 1e-9 {
		t.Fatalf("resolvedStartSec=%v want %v", resolved.ResolvedStartSec, info.OriginSec)
	}
	from = info.OriginSec + 2.5
	resolved, err = h.Info(1, &from)
	if err != nil {
		t.Fatal(err)
	}
	if resolved.ResolvedStartSec == nil || math.Abs(*resolved.ResolvedStartSec-(info.OriginSec+2.0)) > 1e-6 {
		t.Fatalf("resolvedStartSec=%v want %v", resolved.ResolvedStartSec, info.OriginSec+2.0)
	}
}

func TestInfoBeforeMediaAndAudioOnly(t *testing.T) {
	h := newTestService(t)
	mustTap(t, h, 2, "a.flv", ".flv", true)
	from := 0.0
	info, err := h.Info(2, &from)
	if err != nil {
		t.Fatal(err)
	}
	if info.Format != "flv" || !info.AudioOnly {
		t.Fatalf("format=%q audioOnly=%v", info.Format, info.AudioOnly)
	}
	if info.OriginSec != 0 || info.EdgeSec != 0 || info.StartSec != 0 {
		t.Fatalf("empty timeline info=%+v", info)
	}
	if info.ResolvedStartSec != nil {
		t.Fatal("resolvedStartSec must be omitted without keyframes")
	}
	if info.SegmentStart == "" {
		t.Fatal("missing segmentStart")
	}
}

func TestInfoNoRecordingAndUnknownFormat(t *testing.T) {
	h := newTestService(t)
	if _, err := h.Info(1, nil); !errors.Is(err, ErrNotRecording) {
		t.Fatalf("err=%v want ErrNotRecording", err)
	}
	mustTap(t, h, 3, "a.mp4", ".mp4", false)
	if _, err := h.Info(3, nil); !errors.Is(err, ErrUnsupportedFormat) {
		t.Fatalf("err=%v want ErrUnsupportedFormat", err)
	}
}
