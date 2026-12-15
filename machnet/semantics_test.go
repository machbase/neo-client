package machnet

import (
	"encoding/binary"
	"testing"

	"github.com/machbase/neo-client/v2/api"
)

func TestNativeEmptyAndNull(t *testing.T) {
	for _, tc := range []struct {
		typ  api.SqlType
		val  any
		cap  uint32
		flag byte
		cmd  int
	}{
		{api.SqlTypeString, "", 1, 1, cmdVarcharType},
		{api.SqlTypeBinary, []byte{}, 1, 1, cmdBinaryType},
		{api.SqlTypeString, nil, 0, 0x81, cmdVarcharType},
		{api.SqlTypeInt32, nil, 0, 0x81, cmdInt32Type},
		{api.SqlTypeUnknown, nil, 0, 1, cmdNulType},
	} {
		data, err := encodeParamsVersion([]BoundParam{{sqlType: tc.typ, value: tc.val, isNull: tc.val == nil}}, true, true)
		if err != nil || len(data) != 16 || data[6] != tc.flag || int(data[7]) != tc.cmd || binary.BigEndian.Uint32(data[8:12]) != tc.cap || binary.BigEndian.Uint32(data[12:]) != 0 {
			t.Fatalf("%v %x %v", tc, data, err)
		}
	}
	legacy, err := encodeParamsVersion([]BoundParam{{sqlType: api.SqlTypeString, value: ""}}, true, false)
	if err != nil || binary.BigEndian.Uint32(legacy[8:]) != 0 {
		t.Fatalf("legacy %x %v", legacy, err)
	}
	if spinerTypeToSqlType(184) != api.SqlTypeUnknown {
		t.Fatal("unknown converted to varchar")
	}
	row := make([]any, 3)
	err = decodeRowInto(row, []byte{255, 255, 255, 255, 0, 0, 0, 0, 255, 255, 255, 255}, []ColumnMeta{{isVariable: true, spinerType: cmdVarcharType}, {isVariable: true, spinerType: cmdVarcharType}, {isVariable: true, spinerType: cmdBinaryType}})
	if err != nil || row[0] != "" || row[1] != nil || row[2].([]byte) == nil || len(row[2].([]byte)) != 0 {
		t.Fatalf("bad row %v %v", row, err)
	}
}
