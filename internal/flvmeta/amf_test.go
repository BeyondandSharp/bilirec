// SPDX-License-Identifier: GPL-3.0-only

package flvmeta

import (
	"encoding/binary"
	"errors"
	"runtime"
	"testing"
)

func TestAMFStrictArrayEmptyKeepsFollowingFields(t *testing.T) {
	source := appendString(nil, "onMetaData")
	source = append(source, amfECMAArray)
	source = binary.BigEndian.AppendUint32(source, 2)
	source = appendTestProperty(source, "times", newStrictArrayValue(nil))
	source = appendTestProperty(source, "duration", newNumberValue(12.5))
	source = append(source, 0x00, 0x00, 0x09)

	props, err := parseScriptData(source)
	if err != nil {
		t.Fatalf("parseScriptData: %v", err)
	}
	if len(props) != 2 {
		t.Fatalf("props=%d want 2", len(props))
	}
	if props[0].key != "times" || props[0].value.kind != amfStrictArray || len(props[0].value.values) != 0 {
		t.Fatalf("times=%+v want empty strict array", props[0])
	}
	if props[1].key != "duration" || props[1].value.kind != amfNumber || props[1].value.num != 12.5 {
		t.Fatalf("duration=%+v want 12.5", props[1])
	}
}

func TestAMFStrictArrayParsesValuesInOrder(t *testing.T) {
	source := appendString(nil, "onMetaData")
	source = append(source, amfECMAArray)
	source = binary.BigEndian.AppendUint32(source, 2)
	source = appendTestProperty(source, "values", newStrictArrayValue([]amfValue{
		newNumberValue(1.5),
		newNumberValue(2.5),
	}))
	source = appendTestProperty(source, "duration", newNumberValue(6))
	source = append(source, 0x00, 0x00, 0x09)

	props, err := parseScriptData(source)
	if err != nil {
		t.Fatalf("parseScriptData: %v", err)
	}
	if len(props) != 2 {
		t.Fatalf("props=%d want 2", len(props))
	}
	values := props[0].value.values
	if len(values) != 2 || values[0].num != 1.5 || values[1].num != 2.5 {
		t.Fatalf("values=%+v want [1.5 2.5]", values)
	}
	if props[1].value.num != 6 {
		t.Fatalf("duration=%v want 6", props[1].value.num)
	}
}

func TestAMFStrictArrayRejectsHugeCountWithoutLargeAllocation(t *testing.T) {
	// count=0xFFFFFFFF with a single trailing byte: the parser must reject it
	// before preallocating, otherwise a hostile onMetaData tag could exhaust
	// memory.
	payload := []byte{amfStrictArray, 0xFF, 0xFF, 0xFF, 0xFF, amfNull}
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	r := &amfReader{b: payload}
	value, err := r.readValue()
	runtime.ReadMemStats(&after)
	if !errors.Is(err, errShortAMF) {
		t.Fatalf("err=%v want errShortAMF", err)
	}
	if value.kind != 0 || len(value.values) != 0 {
		t.Fatalf("value=%+v want empty result", value)
	}
	if delta := after.TotalAlloc - before.TotalAlloc; delta > 1<<20 {
		t.Fatalf("huge strict array allocated %d bytes, want <=1MiB", delta)
	}

	// count barely larger than the remaining input is rejected too.
	short := &amfReader{b: []byte{amfStrictArray, 0, 0, 0, 3, amfNull}}
	if _, err := short.readValue(); !errors.Is(err, errShortAMF) {
		t.Fatalf("count>remaining err=%v want errShortAMF", err)
	}

	// The same header nested in onMetaData must fail the whole script tag.
	nested := appendString(nil, "onMetaData")
	nested = append(nested, amfECMAArray)
	nested = binary.BigEndian.AppendUint32(nested, 1)
	nested = appendPropertyKey(nested, "arr")
	nested = append(nested, amfStrictArray, 0xFF, 0xFF, 0xFF, 0xFF, amfNull)
	nested = append(nested, 0x00, 0x00, 0x09)
	props, err := parseScriptData(nested)
	if !errors.Is(err, errShortAMF) {
		t.Fatalf("nested err=%v want errShortAMF", err)
	}
	if props != nil {
		t.Fatalf("nested props=%+v want nil", props)
	}
}

func TestAMFStrictArrayMalformedElementFailsWholeValue(t *testing.T) {
	// count=2, first element is a complete Number, then the input ends.
	truncated := []byte{amfStrictArray, 0, 0, 0, 2, amfNumber, 0x3F, 0xF8, 0, 0, 0, 0, 0, 0}
	r := &amfReader{b: truncated}
	value, err := r.readValue()
	if !errors.Is(err, errShortAMF) {
		t.Fatalf("truncated err=%v want errShortAMF", err)
	}
	if value.kind != 0 || len(value.values) != 0 {
		t.Fatalf("truncated value=%+v want empty result (no partial array)", value)
	}

	// count=2, first element valid, second has an unsupported type marker even
	// though valid bytes follow it.
	badMarker := []byte{amfStrictArray, 0, 0, 0, 2, amfNumber, 0x3F, 0xF8, 0, 0, 0, 0, 0, 0, 0xFF, amfNull}
	r = &amfReader{b: badMarker}
	value, err = r.readValue()
	if !errors.Is(err, errAMFType) {
		t.Fatalf("bad marker err=%v want errAMFType", err)
	}
	if value.kind != 0 || len(value.values) != 0 {
		t.Fatalf("bad marker value=%+v want empty result (no partial array)", value)
	}

	// Nested in onMetaData: the malformed trailing element must fail the whole
	// parse instead of returning the already-decoded first property.
	source := appendString(nil, "onMetaData")
	source = append(source, amfECMAArray)
	source = binary.BigEndian.AppendUint32(source, 1)
	source = appendPropertyKey(source, "values")
	source = append(source, badMarker...)
	source = append(source, 0x00, 0x00, 0x09)
	props, err := parseScriptData(source)
	if !errors.Is(err, errAMFType) {
		t.Fatalf("nested err=%v want errAMFType", err)
	}
	if props != nil {
		t.Fatalf("nested props=%+v want nil", props)
	}
}

func TestAMFStrictArrayParsesCountAbovePreallocCap(t *testing.T) {
	const count = maxStrictArrayPrealloc + 32
	payload := make([]byte, 5+count)
	payload[0] = amfStrictArray
	binary.BigEndian.PutUint32(payload[1:5], count)
	for i := 5; i < len(payload); i++ {
		payload[i] = amfUndefined
	}
	r := &amfReader{b: payload}
	value, err := r.readValue()
	if err != nil {
		t.Fatalf("readValue: %v", err)
	}
	if len(value.values) != count {
		t.Fatalf("values=%d want %d", len(value.values), count)
	}
	if r.i != len(payload) {
		t.Fatalf("consumed %d bytes, want %d", r.i, len(payload))
	}
}
