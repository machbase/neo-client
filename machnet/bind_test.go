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
