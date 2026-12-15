package protocol

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/jackc/pgx/v5/pgtype"
)

func TestDecodeValue(t *testing.T) {
	const text, binary = pgproto3.TextFormat, pgproto3.BinaryFormat
	tests := []struct {
		name   string
		typ    uint32
		format int16
		raw    []byte
		want   Value
	}{
		{"null", 0, text, nil, Value{Null: true}},
		{"empty text", 0, text, []byte{}, Value{}},
		{"text of unknown type", 0, text, []byte("SAVE50"), Value{Text: "SAVE50"}},
		{"binary text", pgtype.TextOID, binary, []byte("SAVE50"), Value{Text: "SAVE50"}},
		{"binary int4", pgtype.Int4OID, binary, []byte{0xff, 0xff, 0xff, 0xfe}, Value{Text: "-2"}},
		{"binary int8", pgtype.Int8OID, binary, []byte{0, 0, 0, 0, 0, 0, 1, 0}, Value{Text: "256"}},
		{"binary bool", pgtype.BoolOID, binary, []byte{1}, Value{Text: "t"}},
		{"binary uuid", pgtype.UUIDOID, binary, []byte("\x01\x23\x45\x67\x89\xab\xcd\xef\x01\x23\x45\x67\x89\xab\xcd\xef"), Value{Text: "01234567-89ab-cdef-0123-456789abcdef"}},
		{"binary of unknown type", 0, binary, []byte{0, 0, 0, 1}, Value{Unknown: true}},
		{"binary of unsupported type", pgtype.TimestamptzOID, binary, make([]byte, 8), Value{Unknown: true}},
		{"too long", pgtype.TextOID, text, []byte(strings.Repeat("x", maxValue+1)), Value{Unknown: true}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := decodeValue(tt.typ, tt.format, tt.raw); got != tt.want {
				t.Errorf("got %+v, want %+v", got, tt.want)
			}
		})
	}
}

// The flow of a driver that caches prepared statements and uses binary values:
// types and columns are only described once.
func TestTrackerParamsAndRowOfACachedStatement(t *testing.T) {
	var got []Event
	tr := NewTracker(func(e Event) { got = append(got, e) })
	client := func(m pgproto3.FrontendMessage) { tr.Client(encode(t, m), time.Time{}) }
	server := func(ms ...pgproto3.BackendMessage) {
		for _, m := range ms {
			tr.Server(encode(t, m), time.Time{}, true)
		}
	}
	server(&pgproto3.ReadyForQuery{TxStatus: 'I'})
	client(&pgproto3.Parse{Name: "s", Query: "select id, ok from t where id = $1"})
	client(&pgproto3.Describe{ObjectType: 'S', Name: "s"})
	client(&pgproto3.Sync{})
	server(&pgproto3.ParseComplete{},
		&pgproto3.ParameterDescription{ParameterOIDs: []uint32{pgtype.Int4OID}},
		&pgproto3.RowDescription{Fields: []pgproto3.FieldDescription{
			{Name: []byte("id"), DataTypeOID: pgtype.Int4OID}, {Name: []byte("ok"), DataTypeOID: pgtype.BoolOID}}},
		&pgproto3.ReadyForQuery{TxStatus: 'I'})
	for range 2 {
		client(&pgproto3.Bind{PreparedStatement: "s", ParameterFormatCodes: []int16{1},
			Parameters: [][]byte{{0, 0, 0, 7}}, ResultFormatCodes: []int16{1}})
		client(&pgproto3.Execute{})
		client(&pgproto3.Sync{})
		server(&pgproto3.BindComplete{}, &pgproto3.DataRow{Values: [][]byte{{0, 0, 0, 7}, {0}}},
			&pgproto3.CommandComplete{CommandTag: []byte("SELECT 1")}, &pgproto3.ReadyForQuery{TxStatus: 'I'})
	}
	if len(got) != 2 {
		t.Fatalf("got %d events, want 2", len(got))
	}
	for i, e := range got {
		if !reflect.DeepEqual(e.Params, []Value{{Text: "7"}}) ||
			!reflect.DeepEqual(e.Row, map[string]string{"id": "7", "ok": "f"}) || e.Reused != (i == 1) {
			t.Errorf("event %d: params=%v row=%v reused=%v", i, e.Params, e.Row, e.Reused)
		}
	}
}

func TestTrackerRowsOfASimpleQuery(t *testing.T) {
	var got []Event
	tr := NewTracker(func(e Event) { got = append(got, e) })
	tr.Client(encode(t, &pgproto3.Query{String: "a; b; c"}), time.Time{})
	columns := func(name string) pgproto3.BackendMessage {
		return &pgproto3.RowDescription{Fields: []pgproto3.FieldDescription{{Name: []byte(name)}}}
	}
	for _, m := range []pgproto3.BackendMessage{
		columns("x"), &pgproto3.DataRow{Values: [][]byte{[]byte("1")}}, &pgproto3.CommandComplete{CommandTag: []byte("SELECT 1")},
		columns("y"), &pgproto3.DataRow{Values: [][]byte{[]byte("2")}}, &pgproto3.CommandComplete{CommandTag: []byte("SELECT 2")},
		columns("z"), &pgproto3.CommandComplete{CommandTag: []byte("SELECT 0")},
	} {
		tr.Server(encode(t, m), time.Time{}, true)
	}
	if !reflect.DeepEqual(got[0].Row, map[string]string{"x": "1"}) {
		t.Errorf("single row = %v", got[0].Row)
	}
	if got[1].Row != nil || got[2].Row != nil {
		t.Errorf("Row must only be set for single-row results, got %v and %v", got[1].Row, got[2].Row)
	}
}
