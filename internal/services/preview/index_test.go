package preview

import (
	"bytes"
	"math"
	"testing"
)

type stubFeedCall struct {
	offset int64
	n      int
}

type stubIndexParser struct {
	feeds      []stubFeedCall
	boot       []byte
	bootArg    int64
	bootCalled bool
}

func (s *stubIndexParser) feed(chunk []byte, offset int64) {
	s.feeds = append(s.feeds, stubFeedCall{offset: offset, n: len(chunk)})
}

func (s *stubIndexParser) bootstrap(startOffset int64) []byte {
	s.bootArg = startOffset
	s.bootCalled = true
	return s.boot
}

func indexAddKeyframeForTest(idx *Index, mediaSec float64, offset int64) {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	idx.addKeyframeLocked(mediaSec, offset)
}

func indexObserveForTest(idx *Index, mediaSec float64) {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	idx.observeMediaLocked(mediaSec)
}

func TestFormatFromExt(t *testing.T) {
	cases := map[string]Format{
		".flv":   FormatFLV,
		".FLV":   FormatFLV,
		".ts":    FormatTS,
		".TS":    FormatTS,
		".fmp4":  FormatFMP4,
		".mp4":   FormatUnknown,
		"":       FormatUnknown,
		".other": FormatUnknown,
	}
	for ext, want := range cases {
		if got := FormatFromExt(ext); got != want {
			t.Errorf("FormatFromExt(%q)=%v want %v", ext, got, want)
		}
	}
}

func TestIndexResolveBoundariesAndStability(t *testing.T) {
	idx := NewIndex(FormatUnknown, IndexOptions{OriginSec: 5})
	indexAddKeyframeForTest(idx, 0, 0)
	indexAddKeyframeForTest(idx, 10, 100)
	indexAddKeyframeForTest(idx, 20, 200)
	indexObserveForTest(idx, 25)

	if got, ok := idx.StartSec(); !ok || math.Abs(got-5) > 1e-9 {
		t.Fatalf("StartSec=%v ok=%v want 5", got, ok)
	}
	if got := idx.EdgeSec(); math.Abs(got-30) > 1e-9 {
		t.Fatalf("EdgeSec=%v want 30", got)
	}

	cases := []struct {
		name       string
		from       float64
		wantSec    float64
		wantOffset int64
	}{
		{"before earliest clamps to earliest", 4.5, 5, 0},
		{"at earliest", 5, 5, 0},
		{"between first and second", 14.5, 5, 0},
		{"exactly at second", 15, 15, 100},
		{"just after second", 15.001, 15, 100},
		{"between second and third", 20, 15, 100},
		{"exactly at third", 25, 25, 200},
		{"at edge between keyframes", 27, 25, 200},
		{"beyond edge clamps to latest", 1000, 25, 200},
	}
	for _, tc := range cases {
		got, ok := idx.Resolve(tc.from)
		if !ok {
			t.Fatalf("%s: Resolve(%v) not ok", tc.name, tc.from)
		}
		if math.Abs(got.Sec-tc.wantSec) > 1e-9 || got.Offset != tc.wantOffset {
			t.Fatalf("%s: Resolve(%v)=%+v want sec=%v offset=%d", tc.name, tc.from, got, tc.wantSec, tc.wantOffset)
		}
	}

	// Same from resolves identically when new keyframes are appended at the edge.
	before, _ := idx.Resolve(14.5)
	indexAddKeyframeForTest(idx, 30, 300)
	indexObserveForTest(idx, 35)
	after, _ := idx.Resolve(14.5)
	if before != after {
		t.Fatalf("Resolve(14.5) changed after append: %+v -> %+v", before, after)
	}
	if got, _ := idx.Resolve(35); got.Offset != 300 || math.Abs(got.Sec-35) > 1e-9 {
		t.Fatalf("new keyframe not resolvable: %+v", got)
	}

	// Out-of-order / duplicate keyframes are ignored to preserve stability.
	indexAddKeyframeForTest(idx, 15, 150)
	indexAddKeyframeForTest(idx, 27, 270)
	indexAddKeyframeForTest(idx, 30, 301)
	kfs := idx.Keyframes()
	if len(kfs) != 4 {
		t.Fatalf("keyframes=%+v want 4 entries", kfs)
	}
	if got, _ := idx.Resolve(16); got.Offset != 100 {
		t.Fatalf("non-monotonic keyframe leaked into Resolve: %+v", got)
	}

	// Keyframes returns a copy.
	kfs[0].Offset = -1
	if idx.Keyframes()[0].Offset != 0 {
		t.Fatal("Keyframes exposed internal slice")
	}
}

func TestIndexEmptyAndOrigin(t *testing.T) {
	idx := NewIndex(FormatUnknown, IndexOptions{OriginSec: 3.5})
	if idx.HasMedia() {
		t.Fatal("empty index reports HasMedia")
	}
	if _, ok := idx.Resolve(0); ok {
		t.Fatal("empty index resolved a keyframe")
	}
	if _, ok := idx.StartSec(); ok {
		t.Fatal("empty index has a start")
	}
	if got := idx.EdgeSec(); math.Abs(got-3.5) > 1e-9 {
		t.Fatalf("empty EdgeSec=%v want origin 3.5", got)
	}
	if got := idx.OriginSec(); math.Abs(got-3.5) > 1e-9 {
		t.Fatalf("OriginSec=%v", got)
	}
	indexAddKeyframeForTest(idx, 2, 50)
	if idx.HasMedia() {
		t.Fatal("adding a keyframe without observing media must not report HasMedia")
	}
	indexObserveForTest(idx, 4)
	if !idx.HasMedia() {
		t.Fatal("HasMedia should be true after observing a media unit")
	}
	idx.SetOrigin(1)
	if got, _ := idx.StartSec(); math.Abs(got-3) > 1e-9 {
		t.Fatalf("StartSec after SetOrigin=%v want 3", got)
	}
	if got := idx.EdgeSec(); math.Abs(got-5) > 1e-9 {
		t.Fatalf("EdgeSec after SetOrigin=%v want 5", got)
	}
	if got, _ := idx.Resolve(3); math.Abs(got.Sec-3) > 1e-9 || got.Offset != 50 {
		t.Fatalf("Resolve after SetOrigin=%+v", got)
	}
}

func TestIndexPruneMovesStartToOldestRetainedKeyframe(t *testing.T) {
	idx := NewIndex(FormatUnknown, IndexOptions{OriginSec: 1})
	indexAddKeyframeForTest(idx, 0, 0)
	indexAddKeyframeForTest(idx, 5, 100)
	indexAddKeyframeForTest(idx, 10, 200)
	indexObserveForTest(idx, 12)

	// Offsets < 100 are dropped; the keyframe exactly at 100 is retained.
	idx.Prune(100)
	if got, ok := idx.StartSec(); !ok || math.Abs(got-6) > 1e-9 {
		t.Fatalf("StartSec after prune=%v ok=%v want 6", got, ok)
	}
	if got, _ := idx.Resolve(1); got.Offset != 100 || math.Abs(got.Sec-6) > 1e-9 {
		t.Fatalf("Resolve before start after prune=%+v", got)
	}
	if got, _ := idx.Resolve(11); got.Offset != 200 {
		t.Fatalf("Resolve mid after prune=%+v", got)
	}
	// Pruning past every keyframe leaves none; edge is unchanged.
	idx.Prune(201)
	if _, ok := idx.Resolve(11); ok {
		t.Fatal("Resolve should fail with no retained keyframes")
	}
	if _, ok := idx.StartSec(); ok {
		t.Fatal("StartSec should fail with no retained keyframes")
	}
	if got := idx.EdgeSec(); math.Abs(got-13) > 1e-9 {
		t.Fatalf("EdgeSec after prune=%v want 13", got)
	}
}

func TestIndexFeedTracksOffsetsAndBootstrap(t *testing.T) {
	idx := NewIndex(FormatUnknown, IndexOptions{})
	stub := &stubIndexParser{boot: []byte("prefix")}
	idx.parser = stub
	idx.Feed([]byte("abc"))
	idx.Feed(nil)
	idx.Feed([]byte("defgh"))
	idx.Feed([]byte("ij"))
	want := []stubFeedCall{{offset: 0, n: 3}, {offset: 3, n: 5}, {offset: 8, n: 2}}
	if len(stub.feeds) != len(want) {
		t.Fatalf("feeds=%+v want %+v", stub.feeds, want)
	}
	for i := range want {
		if stub.feeds[i] != want[i] {
			t.Fatalf("feeds=%+v want %+v", stub.feeds, want)
		}
	}
	got := idx.Bootstrap(42)
	if !bytes.Equal(got, []byte("prefix")) || !stub.bootCalled || stub.bootArg != 42 {
		t.Fatalf("Bootstrap=%q called=%v arg=%d", got, stub.bootCalled, stub.bootArg)
	}
}

func TestIndexUnknownFormatIsSafe(t *testing.T) {
	idx := NewIndex(FormatUnknown, IndexOptions{OriginSec: 1})
	idx.Feed([]byte("whatever"))
	if _, ok := idx.Resolve(1); ok {
		t.Fatal("unknown format resolved keyframe")
	}
	if got := idx.Bootstrap(0); got != nil {
		t.Fatalf("unknown format bootstrap=%v want nil", got)
	}
	if idx.Format() != FormatUnknown {
		t.Fatalf("Format=%v", idx.Format())
	}
}
