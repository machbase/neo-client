package machnet

import (
	"bytes"
	"testing"

	"github.com/machbase/neo-client/v2/api"
)

func TestEncodeBoundParamNullIntegerSentinels(t *testing.T) {
	tests := []struct {
		name string
		typ  api.SqlType
		want []byte
	}{
		{name: "int16", typ: api.SqlTypeInt16, want: []byte{0x80, 0x00}},
		{name: "uint16", typ: api.SqlTypeUInt16, want: []byte{0xff, 0xff}},
		{name: "int32", typ: api.SqlTypeInt32, want: []byte{0x80, 0x00, 0x00, 0x00}},
		{name: "uint32", typ: api.SqlTypeUInt32, want: []byte{0xff, 0xff, 0xff, 0xff}},
		{name: "uint64", typ: api.SqlTypeUInt64, want: bytes.Repeat([]byte{0xff}, 8)},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			typ, data, err := encodeBoundParam(BoundParam{sqlType: tc.typ, isNull: true})
			if err != nil {
				t.Fatalf("encodeBoundParam() error = %v", err)
			}
			if typ != sqlTypeToCmdType(tc.typ) {
				t.Fatalf("cmd type = %d, want %d", typ, sqlTypeToCmdType(tc.typ))
			}
			if !bytes.Equal(data, tc.want) {
				t.Fatalf("NULL payload = %x, want %x", data, tc.want)
			}
		})
	}
}

func TestCivilRoundTrip(t *testing.T) {
	for _, tc := range []struct {
		typ   api.SqlType
		value any
	}{
		{api.SqlTypeBoolean, false}, {api.SqlTypeBoolean, true},
		{api.SqlTypeDate, "0001-01-01"}, {api.SqlTypeDate, "2000-01-01"}, {api.SqlTypeDate, "9999-12-31"},
		{api.SqlTypeTime, "00:00:00.000000000"}, {api.SqlTypeTime, "23:59:59.999999999"},
	} {
		for _, value := range []any{nil, tc.value} {
			typ, data, err := encodeBoundParam(BoundParam{sqlType: tc.typ, value: value, isNull: value == nil})
			if err != nil {
				t.Fatal(err)
			}
			if got := decodeFixedField(ColumnMeta{spinerType: typ, scale: 9}, data); got != value {
				t.Errorf("type %d: got %v, want %v", typ, got, value)
			}
		}
	}
}

func TestBooleanIntegerInput(t *testing.T) {
	for _, value := range []any{0, 1, int8(0), uint8(1), int16(0), uint16(1), int32(0), uint32(1), int64(0), uint64(1), 2, -1, uint64(1) << 63, float32(0), float64(1), 1.5} {
		b, err := toAppendBool(value)
		_, data, bindErr := encodeBoundParam(BoundParam{sqlType: api.SqlTypeBoolean, value: value})
		switch value {
		case 0, int8(0), int16(0), int32(0), int64(0):
			if err != nil || bindErr != nil || b || !bytes.Equal(data, []byte{0, 0}) {
				t.Errorf("false input %T %v", value, value)
			}
		case 1, uint8(1), uint16(1), uint32(1), uint64(1):
			if err != nil || bindErr != nil || !b || !bytes.Equal(data, []byte{0, 1}) {
				t.Errorf("true input %T %v", value, value)
			}
		default:
			if err == nil || bindErr == nil {
				t.Errorf("accepted %T %v", value, value)
			}
		}
	}
}
