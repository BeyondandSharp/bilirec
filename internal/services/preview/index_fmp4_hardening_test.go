package preview

import (
	"encoding/binary"
	"runtime"
	"testing"
	"time"
)

func fmp4RunWithin(t *testing.T, timeout time.Duration, fn func()) {
	t.Helper()
	done := make(chan any, 1)
	go func() {
		defer func() {
			if r := recover(); r != nil {
				done <- r
				return
			}
			done <- nil
		}()
		fn()
	}()
	select {
	case r := <-done:
		if r != nil {
			t.Fatalf("fmp4 parse panicked: %v", r)
		}
	case <-time.After(timeout):
		t.Fatalf("fmp4 parse did not return within %v", timeout)
	}
}

func TestFMP4IndexRejectsHugeTrunSampleCount(t *testing.T) {
	const hugeCount = uint32(0xFFFFFFFF)
	// flags 0x4 = first_sample_flags only, so there are no per-sample fields.
	// Duration comes from the tfhd default; before the sample_count bound this
	// looped hugeCount times without advancing off.
	trunBox := fmp4TestTrunCount(hugeCount)
	info := fmp4TrafInfo{
		haveTrun:            true,
		trunStart:           8,
		trunEnd:             len(trunBox),
		haveDefaultDuration: true,
		defaultDuration:     100,
	}
	var before, after runtime.MemStats
	var total uint64
	var ok bool
	var flags uint32
	var haveFlags bool
	runtime.ReadMemStats(&before)
	fmp4RunWithin(t, 5*time.Second, func() {
		total, ok = fmp4SamplesDurationTicks(trunBox, info, 0, false)
		flags, haveFlags = fmp4FirstSampleFlags(trunBox, info, 0, false)
	})
	runtime.ReadMemStats(&after)
	if ok || total != 0 {
		t.Fatalf("duration=(%d,%v), want (0,false) for over-limit sample_count", total, ok)
	}
	if haveFlags {
		t.Fatalf("first sample flags=(0x%x,%v), want (0,false) for over-limit sample_count", flags, haveFlags)
	}
	if delta := after.TotalAlloc - before.TotalAlloc; delta > 4<<20 {
		t.Fatalf("over-limit trun allocated %d bytes, want <=4MiB", delta)
	}

	// The same malformed trun inside a full moof must not hang the indexer and
	// must not advance the live edge from a bogus duration.
	init := fmp4TestInit([]fmp4TestTrack{{id: 1, timescale: 1000, handler: "vide"}}, nil)
	moof := fmp4TestMoof(fmp4TestBox("traf", fmp4TestCat(
		fmp4TestTfhdWithDur(1, 100, true, nil),
		fmp4TestTfdt(5000),
		trunBox,
	)))
	idx := NewIndex(FormatFMP4, IndexOptions{})
	var edge float64
	fmp4RunWithin(t, 5*time.Second, func() {
		idx.Feed(fmp4TestCat(init, moof))
		edge = idx.EdgeSec()
	})
	if edge != 0 {
		t.Fatalf("EdgeSec=%v want 0 for malformed trun", edge)
	}
}

func TestFMP4TrunSampleTableValidation(t *testing.T) {
	// count=4 but only two per-sample durations present: the table runs past
	// the trun box and must be rejected before reading elements.
	trun := fmp4TestTrunWithDurations([]uint32{100, 100})
	binary.BigEndian.PutUint32(trun[8+4:8+8], 4)
	info := fmp4TrafInfo{
		haveTrun:            true,
		trunStart:           8,
		trunEnd:             len(trun),
		haveDefaultDuration: true,
		defaultDuration:     100,
	}
	if total, ok := fmp4SamplesDurationTicks(trun, info, 0, false); ok || total != 0 {
		t.Fatalf("short table duration=(%d,%v), want (0,false)", total, ok)
	}
	if flags, ok := fmp4FirstSampleFlags(trun, info, 0, false); ok {
		t.Fatalf("short table flags=(0x%x,%v), want (0,false)", flags, ok)
	}

	// sample_count=0xFFFFFFFF with every per-sample field and no table bytes:
	// count * entry size must be checked in uint64 without overflow or looping.
	p := make([]byte, 8)
	binary.BigEndian.PutUint32(p[0:4], 0xF00)
	binary.BigEndian.PutUint32(p[4:8], 0xFFFFFFFF)
	overflow := fmp4TestBox("trun", p)
	overflowInfo := fmp4TrafInfo{
		haveTrun:            true,
		trunStart:           8,
		trunEnd:             len(overflow),
		haveDefaultDuration: true,
		defaultDuration:     100,
	}
	if total, ok := fmp4SamplesDurationTicks(overflow, overflowInfo, 0, false); ok || total != 0 {
		t.Fatalf("overflow table duration=(%d,%v), want (0,false)", total, ok)
	}
	if flags, ok := fmp4FirstSampleFlags(overflow, overflowInfo, 0, false); ok {
		t.Fatalf("overflow table flags=(0x%x,%v), want (0,false)", flags, ok)
	}

	// Header fields declared but missing from the box.
	shortHeader := fmp4TestBox("trun", []byte{0, 0, 0, 0x05, 0, 0, 0, 1})
	shortInfo := fmp4TrafInfo{
		haveTrun:            true,
		trunStart:           8,
		trunEnd:             len(shortHeader),
		haveDefaultDuration: true,
		defaultDuration:     100,
	}
	if total, ok := fmp4SamplesDurationTicks(shortHeader, shortInfo, 0, false); ok || total != 0 {
		t.Fatalf("short header duration=(%d,%v), want (0,false)", total, ok)
	}
	if flags, ok := fmp4FirstSampleFlags(shortHeader, shortInfo, 0, false); ok {
		t.Fatalf("short header flags=(0x%x,%v), want (0,false)", flags, ok)
	}

	// sample_count=0 keeps the existing "cannot determine" result.
	zero := fmp4TestTrunCount(0)
	zeroInfo := fmp4TrafInfo{
		haveTrun:            true,
		trunStart:           8,
		trunEnd:             len(zero),
		haveDefaultDuration: true,
		defaultDuration:     100,
	}
	if total, ok := fmp4SamplesDurationTicks(zero, zeroInfo, 0, false); ok || total != 0 {
		t.Fatalf("zero count duration=(%d,%v), want (0,false)", total, ok)
	}
	if flags, ok := fmp4FirstSampleFlags(zero, zeroInfo, 0, false); ok {
		t.Fatalf("zero count flags=(0x%x,%v), want (0,false)", flags, ok)
	}
}
