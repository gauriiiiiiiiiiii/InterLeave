package protocol

import (
	"encoding/binary"
	"encoding/hex"
	"strconv"
	"unicode/utf8"

	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/jackc/pgx/v5/pgtype"
)

// maxValue is the longest value worth keeping. Longer ones are never row keys.
const maxValue = 128

// Value is a parameter. Unknown means it was sent in a form we can't read.
type Value struct {
	Text    string `json:"text,omitempty"`
	Null    bool   `json:"null,omitempty"`
	Unknown bool   `json:"unknown,omitempty"`
}

// decodeValue turns a wire value into the text Postgres would print for it.
func decodeValue(typ uint32, format int16, raw []byte) Value {
	if raw == nil {
		return Value{Null: true}
	}
	if len(raw) > maxValue {
		return Value{Unknown: true}
	}
	if format == pgproto3.TextFormat {
		return textValue(raw)
	}
	switch typ {
	case pgtype.TextOID, pgtype.VarcharOID, pgtype.BPCharOID, pgtype.NameOID:
		return textValue(raw)
	case pgtype.BoolOID:
		if len(raw) == 1 {
			return Value{Text: map[bool]string{true: "t", false: "f"}[raw[0] != 0]}
		}
	case pgtype.Int2OID, pgtype.Int4OID, pgtype.Int8OID:
		switch len(raw) {
		case 2:
			return intValue(int64(int16(binary.BigEndian.Uint16(raw))))
		case 4:
			return intValue(int64(int32(binary.BigEndian.Uint32(raw))))
		case 8:
			return intValue(int64(binary.BigEndian.Uint64(raw)))
		}
	case pgtype.UUIDOID:
		if len(raw) == 16 {
			h := hex.EncodeToString(raw)
			return Value{Text: h[:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]}
		}
	}
	return Value{Unknown: true}
}

func textValue(raw []byte) Value {
	if !utf8.Valid(raw) {
		return Value{Unknown: true}
	}
	return Value{Text: string(raw)}
}

func intValue(n int64) Value { return Value{Text: strconv.FormatInt(n, 10)} }

func typeAt(types []uint32, i int) uint32 {
	if i < len(types) {
		return types[i]
	}
	return 0
}

// formatAt applies the protocol's shorthand: no codes means all text, one code
// applies to every value.
func formatAt(formats []int16, i int) int16 {
	switch {
	case len(formats) == 1:
		return formats[0]
	case i < len(formats):
		return formats[i]
	}
	return pgproto3.TextFormat
}

func decodeParameterTypes(m Message) []uint32 {
	var d pgproto3.ParameterDescription
	if m.Truncated || d.Decode(m.Body) != nil {
		return nil
	}
	return d.ParameterOIDs
}

func decodeColumns(m Message) []column {
	var d pgproto3.RowDescription
	if m.Truncated || d.Decode(m.Body) != nil {
		return nil
	}
	columns := make([]column, len(d.Fields))
	for i, f := range d.Fields {
		columns[i] = column{name: string(f.Name), typ: f.DataTypeOID}
	}
	return columns
}

func decodeRow(m Message, columns []column, formats []int16) map[string]string {
	var d pgproto3.DataRow
	if m.Truncated || d.Decode(m.Body) != nil || len(d.Values) != len(columns) {
		return nil
	}
	row := make(map[string]string, len(columns))
	for i, raw := range d.Values {
		if v := decodeValue(columns[i].typ, formatAt(formats, i), raw); !v.Null && !v.Unknown {
			row[columns[i].name] = v.Text
		}
	}
	return row
}
