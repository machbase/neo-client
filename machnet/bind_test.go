package machnet

import (
	"bytes"
	"testing"
	"time"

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
		{api.SqlTypeLocalTimestamp, "0001-01-01 00:00:00.000000000"},
		{api.SqlTypeLocalTimestamp, "9999-12-31 23:59:59.999999999"},
		{api.SqlTypeLocalTimestamp, "2024-02-29 00:00:00.000000001"},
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

func TestLocalTimestampAppend(t *testing.T) {
	col := ColumnMeta{spinerType: cmdLocalTimestampType, scale: 9}
	for _, endian := range []uint32{0, 1} {
		data, err := encodeAppendColumnValue(col, "0001-01-01T00:00:00.000000001", endian)
		if err != nil || !bytes.Equal(data, []byte{0, 0, 0, 1, 0, 0, 0, 0, 0, 0, 0, 1}) {
			t.Fatalf("data=%x err=%v", data, err)
		}
	}
	// time.Time values keep the wall clock of their own location.
	at := time.Date(1, 1, 1, 0, 0, 0, 1, time.FixedZone("x", 9*3600))
	for _, v := range []any{at, &at} {
		data, err := encodeAppendColumnValue(col, v, 0)
		if err != nil || !bytes.Equal(data, []byte{0, 0, 0, 1, 0, 0, 0, 0, 0, 0, 0, 1}) {
			t.Fatalf("%v: data=%x err=%v", v, data, err)
		}
	}
	for _, bad := range []string{"0000-01-01 00:00:00", "2001-02-29 00:00:00", "2024-01-01 00:00:00Z", "2024-01-01 00:00:00+09:00", "2024-01-01 00:00:00.1234567890"} {
		if _, err := encodeAppendColumnValue(col, bad, 0); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}

func TestCivilAppend(t *testing.T) {
	date := ColumnMeta{spinerType: cmdDateOnlyType}
	tm := ColumnMeta{spinerType: cmdTimeOnlyType, scale: 9}
	at := time.Date(2000, 1, 2, 0, 0, 0, 1, time.FixedZone("x", 9*3600))
	for _, tc := range []struct {
		col    ColumnMeta
		value  any
		endian uint32
		want   []byte
	}{
		{date, "2000-01-02", 0, []byte{1, 0, 0, 0}},
		{date, "2000-01-02", 1, []byte{0, 0, 0, 1}},
		{date, at, 1, []byte{0, 0, 0, 1}},
		{tm, "00:00:00.000000001", 0, []byte{1, 0, 0, 0, 0, 0, 0, 0}},
		{tm, "00:00:00.000000001", 1, []byte{0, 0, 0, 0, 0, 0, 0, 1}},
		{tm, &at, 1, []byte{0, 0, 0, 0, 0, 0, 0, 1}},
	} {
		data, err := encodeAppendColumnValue(tc.col, tc.value, tc.endian)
		if err != nil || !bytes.Equal(data, tc.want) {
			t.Errorf("%d %v endian=%d: data=%x err=%v", tc.col.spinerType, tc.value, tc.endian, data, err)
		}
	}
	for _, bad := range []struct {
		col   ColumnMeta
		value any
	}{{date, "2024-02-30"}, {date, "2024-01-01 00:00:00"}, {tm, "24:00:00"}, {tm, 1}} {
		if _, err := encodeAppendColumnValue(bad.col, bad.value, 0); err == nil {
			t.Errorf("accepted %d %v", bad.col.spinerType, bad.value)
		}
	}
}

func TestLegacyLocalTimestamp(t *testing.T) {
	const text = "2024-02-29 12:34:56.123456789"
	data, err := encodeParamsVersion([]BoundParam{{sqlType: api.SqlTypeLocalTimestamp, value: text}}, true, false)
	if err != nil || len(data) < 16 || data[7] != cmdVarcharType || !bytes.HasPrefix(data[16:], []byte(text)) {
		t.Fatalf("legacy bind=%x err=%v", data, err)
	}
}

func TestLocalTimestampDateOnly(t *testing.T) {
	_, want, err := encodeBoundParam(BoundParam{sqlType: api.SqlTypeLocalTimestamp, value: "2024-02-29 00:00:00"})
	if err != nil {
		t.Fatal(err)
	}
	_, got, err := encodeBoundParam(BoundParam{sqlType: api.SqlTypeLocalTimestamp, value: "2024-02-29"})
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("date-only bind=%x err=%v, want %x", got, err, want)
	}
	for _, bad := range []string{"2024-02-30", "2024-2-29", "20240229"} {
		if _, _, err := encodeBoundParam(BoundParam{sqlType: api.SqlTypeLocalTimestamp, value: bad}); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}
