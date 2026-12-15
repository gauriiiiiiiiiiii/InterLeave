package protocol

import (
	"bytes"
	"encoding/binary"
	"reflect"
	"testing"
)

// wire builds one typed Postgres message: type byte, 4-byte length, body.
func wire(typ byte, body string) []byte {
	b := []byte{typ, 0, 0, 0, 0}
	binary.BigEndian.PutUint32(b[1:], uint32(len(body)+4))
	return append(b, body...)
}

func frameAll(maxBody int, skip func(byte) bool, chunks ...[]byte) ([]Message, *Framer) {
	var got []Message
	f := NewFramer(maxBody, skip, func(m Message) { got = append(got, m) })
	for _, c := range chunks {
		f.Write(c)
	}
	return got, f
}

func TestFramer(t *testing.T) {
	tests := []struct {
		name  string
		input []byte
		want  []Message
	}{
		{"one message", wire('Q', "select 1\x00"), []Message{{Type: 'Q', Body: []byte("select 1\x00")}}},
		{"empty body", wire('S', ""), []Message{{Type: 'S', Body: []byte{}}}},
		{"two messages in one read", append(wire('1', ""), wire('Z', "I")...),
			[]Message{{Type: '1', Body: []byte{}}, {Type: 'Z', Body: []byte("I")}}},
		{"body over the cap is truncated", append(wire('Q', "0123456789abcdef"), wire('Z', "T")...),
			[]Message{{Type: 'Q', Body: []byte("0123456789"), Truncated: true}, {Type: 'Z', Body: []byte("T")}}},
		{"skipped types are not emitted", append(wire('D', "row"), wire('Z', "I")...),
			[]Message{{Type: 'Z', Body: []byte("I")}}},
		{"incomplete message is not emitted", wire('Q', "select 1\x00")[:8], nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, _ := frameAll(10, func(b byte) bool { return b == 'D' }, tt.input)
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("got %+v, want %+v", got, tt.want)
			}
		})
	}
}

// TCP may cut the stream anywhere, so the result must not depend on where.
func TestFramerSplitAtEveryOffset(t *testing.T) {
	stream := bytes.Join([][]byte{
		wire('P', "s1\x00select $1\x00\x00\x00"), wire('D', "a row"), wire('S', ""), wire('Q', "a body longer than cap"), wire('Z', "I"),
	}, nil)
	skip := func(b byte) bool { return b == 'D' }
	want, _ := frameAll(16, skip, stream)
	if len(want) != 4 {
		t.Fatalf("got %d messages from the unsplit stream, want 4", len(want))
	}
	for i := range stream {
		got, _ := frameAll(16, skip, stream[:i], stream[i:])
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("split at %d: got %+v, want %+v", i, got, want)
		}
	}
}

// Emitted bodies outlive the relay's read buffer, so they must be copies.
func TestFramerCopiesBodies(t *testing.T) {
	buf := wire('Q', "select 1\x00")
	got, _ := frameAll(100, nil, buf)
	for i := range buf {
		buf[i] = 'x'
	}
	if string(got[0].Body) != "select 1\x00" {
		t.Errorf("body changed with the input buffer: %q", got[0].Body)
	}
}

func TestFramerStopsOnImpossibleLength(t *testing.T) {
	got, f := frameAll(100, nil, []byte{'Q', 0, 0, 0, 3}, wire('Z', "I"))
	if len(got) != 0 || !f.Broken() {
		t.Errorf("got %d messages, broken=%v; want 0, true", len(got), f.Broken())
	}
}

func FuzzFramer(f *testing.F) {
	f.Add(wire('Q', "select 1\x00"), 3)
	f.Add([]byte{'Q', 0xff, 0xff, 0xff, 0xff, 1, 2}, 1)
	f.Fuzz(func(t *testing.T, data []byte, cut int) {
		if cut < 0 || cut > len(data) {
			return
		}
		whole, _ := frameAll(32, nil, data)
		split, _ := frameAll(32, nil, data[:cut], data[cut:])
		if !reflect.DeepEqual(whole, split) {
			t.Fatalf("split changed the result: %+v vs %+v", whole, split)
		}
	})
}
