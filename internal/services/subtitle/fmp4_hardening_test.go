package subtitle

import (
	"bytes"
	"encoding/binary"
	"testing"
	"time"
)

func subtitleRunWithin(t *testing.T, timeout time.Duration, fn func()) {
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

func tfhdBody(trackID, flags uint32, fields ...uint32) []byte {
	b := make([]byte, 8+4*len(fields))
	binary.BigEndian.PutUint32(b[0:4], flags)
	binary.BigEndian.PutUint32(b[4:8], trackID)
	for i, v := range fields {
		binary.BigEndian.PutUint32(b[8+4*i:12+4*i], v)
	}
	return b
}

func trunBody(flags, count uint32, fields ...uint32) []byte {
	b := make([]byte, 8+4*len(fields))
	binary.BigEndian.PutUint32(b[0:4], flags)
	binary.BigEndian.PutUint32(b[4:8], count)
	for i, v := range fields {
		binary.BigEndian.PutUint32(b[8+4*i:12+4*i], v)
	}
	return b
}

// fmp4HardeningSegment builds moof(traf(tfhd,tfdt,trun))+mdat. When the trun
// carries data_offset, the placeholder at trunBody[8:12] is filled with the
// absolute mdat payload start.
func fmp4HardeningSegment(tfhdPayload, trunPayload, mdatPayload []byte) []byte {
	tfhd := appendISOBox("tfhd", tfhdPayload)
	tfdt := appendISOBox("tfdt", []byte{0, 0, 0, 0, 0, 0, 0, 0})
	build := func(trun []byte) []byte {
		traf := appendISOBox("traf", append(append(append([]byte{}, tfhd...), tfdt...), trun...))
		return appendISOBox("moof", traf)
	}
	trun := appendISOBox("trun", trunPayload)
	moof := build(trun)
	if binary.BigEndian.Uint32(trunPayload[0:4])&0x1 != 0 {
		binary.BigEndian.PutUint32(trunPayload[8:12], uint32(len(moof)+8))
		trun = appendISOBox("trun", trunPayload)
		moof = build(trun)
	}
	mdat := appendISOBox("mdat", mdatPayload)
	return append(moof, mdat...)
}

func TestFMP4ParseTrunHugeSampleCountDoesNotSpin(t *testing.T) {
	// flags=0x1 (data_offset only), count=0xFFFFFFFF, no per-sample fields.
	// The mdat starts with a zero AVCC length, so no sample size can be
	// inferred and the old loop kept off and cursor fixed while iterating
	// ~2^32 times.
	sample := []byte{0, 0, 0, 0}
	segment := fmp4HardeningSegment(tfhdBody(1, 0), trunBody(0x1, 0xFFFFFFFF, 0), sample)
	st := &fmp4State{VideoTrackID: 1, Timescale: 1000}
	var aus []accessUnit
	subtitleRunWithin(t, 5*time.Second, func() {
		aus = accessUnitsFromFMP4Chunk(segment, st)
	})
	if len(aus) != 0 {
		t.Fatalf("huge sample_count produced %d access units, want 0", len(aus))
	}
}

func TestFMP4ParseTrunRejectsMismatchedSampleTable(t *testing.T) {
	sample := []byte{0, 0, 0, 2, 0x65, 0x88}
	// flags=0x201 (data_offset + per-sample sample_size), count=4, but the
	// table only holds one entry. The whole trun is malformed and must not
	// return the partial first sample.
	segment := fmp4HardeningSegment(
		tfhdBody(1, 0),
		trunBody(0x201, 4, 0, uint32(len(sample))),
		sample,
	)
	st := &fmp4State{VideoTrackID: 1, Timescale: 1000}
	aus := accessUnitsFromFMP4Chunk(segment, st)
	if len(aus) != 0 {
		t.Fatalf("mismatched table produced %d access units, want 0", len(aus))
	}

	// sample_count=0 keeps returning no access units.
	segment = fmp4HardeningSegment(tfhdBody(1, 0), trunBody(0x1, 0, 0), sample)
	aus = accessUnitsFromFMP4Chunk(segment, st)
	if len(aus) != 0 {
		t.Fatalf("zero sample_count produced %d access units, want 0", len(aus))
	}
}

func TestFMP4ParseTrunRejectsHugePerSampleTable(t *testing.T) {
	// flags=0xF01 (data_offset + all per-sample fields) with count=0xFFFFFFFF
	// and no table bytes: count * 16 must not overflow the length check.
	segment := fmp4HardeningSegment(
		tfhdBody(1, 0),
		trunBody(0xF01, 0xFFFFFFFF, 0),
		[]byte{0, 0, 0, 0},
	)
	st := &fmp4State{VideoTrackID: 1, Timescale: 1000}
	var aus []accessUnit
	subtitleRunWithin(t, 5*time.Second, func() {
		aus = accessUnitsFromFMP4Chunk(segment, st)
	})
	if len(aus) != 0 {
		t.Fatalf("huge per-sample table produced %d access units, want 0", len(aus))
	}
}

func TestFMP4ParseTrunDefaultDurationAndSizeUnchanged(t *testing.T) {
	sample := []byte{0, 0, 0, 2, 0x65, 0x88}

	// tfhd default_sample_duration + default_sample_size, trun has only data_offset.
	segment := fmp4HardeningSegment(
		tfhdBody(1, 0x18, 100, uint32(len(sample))),
		trunBody(0x1, 1, 0),
		sample,
	)
	st := &fmp4State{VideoTrackID: 1, Timescale: 1000}
	aus := accessUnitsFromFMP4Chunk(segment, st)
	if len(aus) != 1 {
		t.Fatalf("tfhd defaults produced %d access units, want 1", len(aus))
	}
	if !bytes.Equal(aus[0].NALs, sample) || aus[0].PTSMs != 0 {
		t.Fatalf("tfhd default access unit = %+v, want sample at PTS 0", aus[0])
	}

	// trex defaults when the tfhd carries no default fields.
	segment = fmp4HardeningSegment(tfhdBody(1, 0), trunBody(0x1, 1, 0), sample)
	st = &fmp4State{
		VideoTrackID: 1,
		Timescale:    1000,
		trexDur:      map[uint32]uint32{1: 100},
		trexSize:     map[uint32]uint32{1: uint32(len(sample))},
	}
	aus = accessUnitsFromFMP4Chunk(segment, st)
	if len(aus) != 1 {
		t.Fatalf("trex defaults produced %d access units, want 1", len(aus))
	}
	if !bytes.Equal(aus[0].NALs, sample) || aus[0].PTSMs != 0 {
		t.Fatalf("trex default access unit = %+v, want sample at PTS 0", aus[0])
	}
}
