package machnet

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"math"
	"net"
	"strings"
	"testing"
	"time"
)

// Feed complete wire responses and retain the exact request bytes. net.Pipe
// implements deadlines and close without needing a database or a TCP port.
func stagePeer(t *testing.T, responses ...[]byte) (*ConnHandle, *bytes.Buffer) {
	t.Helper()
	client, peer := net.Pipe()
	t.Cleanup(func() { client.Close(); peer.Close() })
	requests := new(bytes.Buffer)
	native := &NativeConn{
		netConn:       client,
		br:            bufio.NewReader(bytes.NewReader(bytes.Join(responses, nil))),
		bw:            bufio.NewWriter(requests),
		serverVersion: cmiStageVersion,
		stageEnabled:  true,
	}
	native.cancel.enabled = true
	return &ConnHandle{native: native}, requests
}

func stageReply(id uint32, fields func(*MarshalWriter)) []byte {
	w := newMarshalWriter(21, id, 0)
	w.addUInt64(cmiRResultID, cmiOKResult)
	if fields != nil {
		fields(w)
	}
	return w.finalize()[0]
}

func stageAck(id uint32, offset int) []byte {
	return stageReply(id, func(w *MarshalWriter) { w.addUInt64(0x84, uint64(offset)) })
}

func stageSize(id uint32, size int64) []byte {
	return stageReply(id, func(w *MarshalWriter) { w.addSInt64(0x83, size) })
}

func stageChunk(id uint32, offset int, data []byte) []byte {
	return stageReply(id, func(w *MarshalWriter) {
		w.addUInt64(0x84, uint64(offset))
		if data == nil {
			w.addUInt8(0x87, 1)
		} else {
			w.addUInt8(0x87, 0)
			w.addBinary(0x86, data)
		}
	})
}

func stageServerError(id uint32, code uint64, msg string) []byte {
	w := newMarshalWriter(21, id, 0)
	w.addUInt64(cmiRResultID, cmiCMErrorResult|code)
	w.addString(cmiRMessageID, msg)
	return w.finalize()[0]
}

func checkStageRequest(t *testing.T, buf *bytes.Buffer, stmt uint32, seq uint64, op byte) *MarshalReader {
	t.Helper()
	var p Packet
	if err := p.Read(buf); err != nil {
		t.Fatal(err)
	}
	if p.protocol != 21 || p.flag != 0 || p.stmtID != stmt || len(p.body) < 32 {
		t.Fatalf("bad request: protocol=%d flag=%d stmt=%d bytes=%d", p.protocol, p.flag, p.stmtID, len(p.body))
	}
	le := binary.LittleEndian
	if le.Uint32(p.body) != 0x47 || le.Uint32(p.body[4:]) != 0x0b || le.Uint64(p.body[8:]) != seq ||
		le.Uint32(p.body[16:]) != 0x81 || le.Uint32(p.body[20:]) != 0x05 || p.body[24] != op {
		t.Fatalf("expected seq=%d op=%d, got %x", seq, op, p.body[:32])
	}
	return newMarshalReader(p.body[32:])
}

func TestStageNegotiation(t *testing.T) {
	for _, tc := range []struct {
		name    string
		version uint64
		cap     []uint32
		want    bool
	}{
		{"older server", cmiArrayVersion, []uint32{1}, false},
		{"missing cancel key", cmiStageVersion, []uint32{1}, false},
		{"no capability", cmiStageVersion, nil, false},
		{"disabled", cmiStageVersion, []uint32{0}, false},
		{"duplicate", cmiStageVersion, []uint32{1, 1}, false},
		{"negotiated", cmiStageVersion, []uint32{1}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newMarshalWriter(cmiConnectProtocol, 0, 0)
			w.addUInt64(cmiRResultID, cmiOKResult)
			w.addUInt64(cmiCVersionID, tc.version)
			if tc.version >= cancelVersion && tc.name != "missing cancel key" {
				w.addUInt64(cmiCSIDID, 1)
				w.addBinary(cancelKeyID, make([]byte, 32))
			}
			for _, v := range tc.cap {
				w.addUInt32(0x49, v)
			}
			c, req := stagePeer(t, w.finalize()[0])
			c.native.cancel.enabled = false
			c.native.serverVersion = 0
			c.native.stageEnabled = false
			if err := c.native.connectProtocol(); err != nil {
				t.Fatal(err)
			}
			units, err := collectUnits(req.Bytes()[16:])
			if err != nil || len(units[0x49]) != 1 || units[0x49][0].typ != cmiUIntType ||
				binary.LittleEndian.Uint32(units[0x49][0].data) != 1 ||
				binary.LittleEndian.Uint64(units[cmiCVersionID][0].data) != (4<<48)|5 {
				t.Fatal("expected a 4.0.5 CONNECT with explicit Stage opt-in", err)
			}
			if c.SupportsStageTransfer() != tc.want {
				t.Fatal("wrong Stage capability")
			}
			if !tc.want {
				req.Reset()
				if _, err := c.StagePut(context.Background(), strings.NewReader(""), "@~/x", 0); !errors.Is(err, ErrStageNotSupported) {
					t.Fatal(err)
				}
				if req.Len() != 0 || !c.IsOpen() {
					t.Fatal("unsupported PUT changed the connection")
				}
			}
		})
	}
}

func TestStageWireRoundTrip(t *testing.T) {
	const path = "@SYS.SHARED/센서 1.bin"
	block := bytes.Repeat([]byte{255, 0, 1}, 20480)
	payload := append(bytes.Clone(block), 'a')
	c, wire := stagePeer(t,
		stageAck(0, 0), stageAck(0, len(block)), stageAck(0, len(payload)), stageAck(0, len(payload)),
		stageSize(1, -1), stageChunk(1, len(block), block), stageChunk(1, len(payload), payload[len(block):]),
		stageChunk(1, len(payload), nil), stageAck(1, len(payload)))
	ctx := context.Background()
	if n, err := c.StagePut(ctx, bytes.NewReader(payload), path, -1); err != nil || n != int64(len(payload)) {
		t.Fatal(n, err)
	}
	var got bytes.Buffer
	if n, err := c.StageGet(ctx, path, &got); err != nil || n != int64(len(payload)) || !bytes.Equal(got.Bytes(), payload) {
		t.Fatal(n, err)
	}
	if c.native.stmtUsedCnt != 0 || !c.IsOpen() {
		t.Fatal("statement or connection leaked")
	}

	le := binary.LittleEndian
	for i, tc := range []struct {
		stmt   uint32
		op     byte
		offset int
		data   []byte
	}{
		{0, 1, 0, nil}, {0, 2, 0, block}, {0, 2, len(block), payload[len(block):]}, {0, 3, len(payload), nil},
		{1, 4, 0, nil}, {1, 5, 0, nil}, {1, 5, len(block), nil}, {1, 5, len(payload), nil}, {1, 6, len(payload), nil},
	} {
		r := checkStageRequest(t, wire, tc.stmt, uint64(i+1), tc.op)
		switch tc.op {
		case 1, 4:
			value, err := r.stageField(0x82, cmiStringType)
			if err != nil || string(value) != path {
				t.Fatal("wrong path", err)
			}
			if tc.op == 1 {
				size, err := r.stageField(0x83, cmiSLongType)
				if err != nil || le.Uint64(size) != math.MaxUint64 {
					t.Fatal("size must be -1", err)
				}
			}
		default:
			off, err := r.stageField(0x84, cmiULongType)
			if err != nil || le.Uint64(off) != uint64(tc.offset) {
				t.Fatal("wrong offset", i, err)
			}
			switch tc.op {
			case 2:
				n, lenErr := r.stageField(0x85, cmiUIntType)
				v, dataErr := r.stageField(0x86, cmiBinaryType)
				if lenErr != nil || dataErr != nil || int(le.Uint32(n)) != len(tc.data) || !bytes.Equal(v, tc.data) {
					t.Fatal("wrong PUT payload", i, lenErr, dataErr)
				}
			case 5:
				n, err := r.stageField(0x85, cmiUIntType)
				if err != nil || le.Uint32(n) != 61440 {
					t.Fatal("wrong GET capacity", i, err)
				}
			}
		}
		if r.off != len(r.buf) {
			t.Fatal("unexpected request fields", i)
		}
	}
	if wire.Len() != 0 {
		t.Fatal("unexpected FREE or duplicate packets")
	}
}

func TestStageEmptyAndServerFailure(t *testing.T) {
	c, wire := stagePeer(t, stageServerError(0, 1001, "DENIED"),
		stageAck(1, 0), stageServerError(1, 1002, "STAGE_QUOTA"),
		stageAck(2, 0), stageAck(2, 0), stageSize(3, 0), stageChunk(3, 0, nil), stageAck(3, 0))
	ctx := context.Background()
	if _, err := c.StageGet(ctx, "@~/x", io.Discard); err == nil {
		t.Fatal("server error was lost")
	}
	if code, msg := c.Error(); code != 1001 || msg != "DENIED" {
		t.Fatal(code, msg)
	}
	if _, err := c.StagePut(ctx, strings.NewReader("x"), "@~/x", 1); err == nil {
		t.Fatal("server DATA failure was lost")
	}
	if code, msg := c.Error(); code != 1002 || msg != "STAGE_QUOTA" {
		t.Fatal(code, msg)
	}
	if n, err := c.StagePut(ctx, strings.NewReader(""), "@~/x", 0); n != 0 || err != nil {
		t.Fatal(n, err)
	}
	if n, err := c.StageGet(ctx, "@~/x", io.Discard); n != 0 || err != nil {
		t.Fatal(n, err)
	}
	for i, op := range []byte{4, 1, 2, 1, 3, 4, 5, 6} {
		checkStageRequest(t, wire, []uint32{0, 1, 1, 2, 2, 3, 3, 3}[i], uint64(i+1), op)
	}
	if wire.Len() != 0 {
		t.Fatal("unexpected cleanup traffic")
	}
}

type stageReader func([]byte) (int, error)

func (f stageReader) Read(p []byte) (int, error) { return f(p) }

type stageWriter func([]byte) (int, error)

func (f stageWriter) Write(p []byte) (int, error) { return f(p) }

func TestStageStreamErrorsAbort(t *testing.T) {
	readFailure := errors.New("disk read failed")
	for _, tc := range []struct {
		name string
		src  io.Reader
		size int64
		want error
	}{
		{"read error", stageReader(func([]byte) (int, error) { return 0, readFailure }), -1, readFailure},
		{"short source", strings.NewReader(""), 1, nil},
		{"growing source", strings.NewReader("data"), 3, nil},
		{"zero progress", stageReader(func([]byte) (int, error) { return 0, nil }), -1, io.ErrNoProgress},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, wire := stagePeer(t, stageAck(0, 0), stageReply(0, nil))
			if _, err := c.StagePut(context.Background(), tc.src, "@~/x", tc.size); err == nil || (tc.want != nil && !errors.Is(err, tc.want)) {
				t.Fatal(err)
			}
			checkStageRequest(t, wire, 0, 1, 1)
			checkStageRequest(t, wire, 0, 2, 7)
			if wire.Len() != 0 || !c.IsOpen() || c.native.stmtUsedCnt != 0 {
				t.Fatal("connection or transfer leaked")
			}
		})
	}
	c, wire := stagePeer(t, stageSize(0, 1), stageChunk(0, 1, []byte{0}), stageReply(0, nil))
	dst := stageWriter(func([]byte) (int, error) { return 0, nil })
	if _, err := c.StageGet(context.Background(), "@~/x", dst); !errors.Is(err, io.ErrShortWrite) {
		t.Fatal(err)
	}
	checkStageRequest(t, wire, 0, 1, 4)
	checkStageRequest(t, wire, 0, 2, 5)
	checkStageRequest(t, wire, 0, 3, 7)
}

func TestStageCancelBeforeFinish(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c, wire := stagePeer(t, stageAck(0, 0), stageReply(0, nil))
	reader := stageReader(func([]byte) (int, error) {
		cancel()
		return 0, io.EOF
	})
	if _, err := c.StagePut(ctx, reader, "@~/cancel", -1); !errors.Is(err, context.Canceled) || errors.Is(err, ErrStageCompletionUnknown) {
		t.Fatal(err)
	}
	checkStageRequest(t, wire, 0, 1, 1)
	checkStageRequest(t, wire, 0, 2, 7)
	if !c.IsOpen() || wire.Len() != 0 {
		t.Fatal("failed to abort after context cancellation")
	}
}

func TestStageInvalidReplyRetiresConnection(t *testing.T) {
	badLength := stageChunk(0, 1, []byte("a"))
	binary.LittleEndian.PutUint64(badLength[16+3*16+8:], math.MaxUint64)
	oversized := buildPacket(21, 0, 0, 0, nil)
	binary.BigEndian.PutUint32(oversized[4:], 1<<29)
	for _, tc := range []struct {
		name  string
		reply []byte
	}{
		{"missing packet", nil},
		{"oversized", oversized},
		{"bad length", badLength},
		{"wrong statement", stageChunk(1, 1, []byte("x"))},
		{"bad offset", stageChunk(0, 2, []byte("x"))},
		{"empty data", stageChunk(0, 0, []byte{})},
		{"short read", stageChunk(0, 0, nil)},
		{"past source size", stageChunk(0, 2, []byte("xx"))},
		{"invalid EOF", stageReply(0, func(w *MarshalWriter) { w.addUInt64(0x84, 0); w.addUInt8(0x87, 2) })},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := stagePeer(t, stageSize(0, 1), tc.reply)
			var out bytes.Buffer
			if _, err := c.StageGet(context.Background(), "@~/x", &out); err == nil || c.IsOpen() || out.Len() != 0 {
				t.Fatal(err, c.IsOpen(), out.Len())
			}
		})
	}
}

func TestStageLostFinish(t *testing.T) {
	for _, reply := range [][]byte{nil, stageAck(0, 1), stageServerError(0, 15, "COMPLETION_UNKNOWN")} {
		c, wire := stagePeer(t, stageAck(0, 0), reply)
		if _, err := c.StagePut(context.Background(), strings.NewReader(""), "@~/x", 0); !errors.Is(err, ErrStageCompletionUnknown) {
			t.Fatal(err)
		}
		checkStageRequest(t, wire, 0, 1, 1)
		checkStageRequest(t, wire, 0, 2, 3)
		if wire.Len() != 0 {
			t.Fatal("replay after uncertain publication")
		}
	}
}

func TestStageNetworkDeadline(t *testing.T) {
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	c := &ConnHandle{native: &NativeConn{netConn: a, br: bufio.NewReader(a), bw: bufio.NewWriter(a), stageEnabled: true}}
	c.native.cancel.enabled = true
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	stop := context.AfterFunc(ctx, func() { b.Close() })
	defer stop()
	if _, err := c.StageGet(ctx, "@~/x", io.Discard); !errors.Is(err, context.DeadlineExceeded) || c.IsOpen() {
		t.Fatal(err, c.IsOpen())
	}
}

func TestStageRejectsOpenAppenders(t *testing.T) {
	ctx := context.Background()
	ok := func(protocol byte, id uint32) []byte {
		return buildPacket(protocol, id, 0, 0, buildStmtResponseBodyForTest(t, 0, false))
	}
	c, wire := stagePeer(t,
		ok(cmiAppendOpenProtocol, 0), ok(cmiAppendOpenProtocol, 1),
		// APPEND_DATA can still arrive after the low-latency send returned.
		ok(cmiAppendDataProtocol, 0), ok(cmiAppendCloseProtocol, 0),
		ok(cmiFreeProtocol, 1),
		stageAck(2, 0), stageAck(2, 0),
		stageSize(3, 0), stageChunk(3, 0, nil), stageAck(3, 0),
		ok(cmiExecDirectProtocol, 0), ok(cmiFreeProtocol, 0))
	open := func() *StmtHandle {
		t.Helper()
		stmt, err := c.AllocStmt()
		if err != nil {
			t.Fatal(err)
		}
		if err := stmt.AppendOpen("T", 0); err != nil {
			t.Fatal(err)
		}
		return stmt
	}
	first, second := open(), open()
	if err := c.native.appendData(first.id, [][]byte{{0}}, false); err != nil {
		t.Fatal(err)
	}
	busy := func() {
		t.Helper()
		start := wire.Len()
		if _, err := c.StagePut(ctx, strings.NewReader(""), "@~/x", 0); !errors.Is(err, ErrStageBusy) {
			t.Fatal("PUT during APPEND", err)
		}
		if _, err := c.StageGet(ctx, "@~/x", io.Discard); !errors.Is(err, ErrStageBusy) {
			t.Fatal("GET during APPEND", err)
		}
		if !c.IsOpen() || wire.Len() != start {
			t.Fatal("busy transfer changed the connection")
		}
	}
	busy()
	if _, _, err := first.AppendClose(); err != nil {
		t.Fatal(err)
	}
	busy()
	if err := second.Free(); err != nil {
		t.Fatal(err)
	}
	// An already freed statement must not send another CLOSE or release twice.
	if _, _, err := second.AppendClose(); err != nil {
		t.Fatal(err)
	}
	if _, err := c.StagePut(ctx, strings.NewReader(""), "@~/x", 0); err != nil {
		t.Fatal(err)
	}
	if _, err := c.StageGet(ctx, "@~/x", io.Discard); err != nil {
		t.Fatal(err)
	}
	if err := first.ExecDirect(ctx, "SELECT 1"); err != nil {
		t.Fatal(err)
	}
	if err := first.Free(); err != nil || c.native.stmtUsedCnt != 0 {
		t.Fatal("statement leak", err)
	}
}

func TestStageAppendFailureAndReentry(t *testing.T) {
	ctx := context.Background()
	openErr := newMarshalWriter(cmiAppendOpenProtocol, 0, 0)
	openErr.addUInt64(cmiRResultID, cmiCMErrorResult|1001)
	openErr.addString(cmiRMessageID, "APPEND denied")
	c, _ := stagePeer(t, openErr.finalize()[0], stageAck(1, 0), stageAck(1, 0),
		buildPacket(cmiFreeProtocol, 0, 0, 0, buildStmtResponseBodyForTest(t, 0, false)))
	stmt, err := c.AllocStmt()
	if err != nil {
		t.Fatal(err)
	}
	if err := stmt.AppendOpen("T", 0); err == nil {
		t.Fatal("APPEND rejection was lost")
	}
	reader := stageReader(func([]byte) (int, error) {
		if err := stmt.AppendOpen("T", 0); !errors.Is(err, ErrStageBusy) {
			t.Fatal("APPEND during PUT", err)
		}
		if _, err := c.StageGet(ctx, "@~/x", io.Discard); !errors.Is(err, ErrStageBusy) {
			t.Fatal("GET during PUT", err)
		}
		return 0, io.EOF
	})
	if _, err := c.StagePut(ctx, reader, "@~/x", -1); err != nil {
		t.Fatal("PUT after failed APPEND", err)
	}
	if err := stmt.Free(); err != nil || c.native.stmtUsedCnt != 0 {
		t.Fatal("statement leak", err)
	}
}

func TestStageAfterAppendRowError(t *testing.T) {
	data := newMarshalWriter(cmiAppendDataProtocol, 0, 0)
	data.addUInt64(cmiRResultID, cmiCMErrorResult|1001)
	data.addString(cmiRMessageID, "rejected append row")
	closeAck := newMarshalWriter(cmiAppendCloseProtocol, 0, 0)
	closeAck.addUInt64(cmiRResultID, cmiOKResult)
	closeAck.addUInt64(cmiXAppendSuccessID, 0)
	closeAck.addUInt64(cmiXAppendFailureID, 1)
	c, wire := stagePeer(t,
		buildPacket(cmiAppendOpenProtocol, 0, 0, 0, buildStmtResponseBodyForTest(t, 0, false)),
		data.finalize()[0], closeAck.finalize()[0],
		stageSize(1, 0), stageChunk(1, 0, nil), stageAck(1, 0),
		buildPacket(cmiFreeProtocol, 0, 0, 0, buildStmtResponseBodyForTest(t, 0, false)))
	stmt, err := c.AllocStmt()
	if err != nil {
		t.Fatal(err)
	}
	if err := stmt.AppendOpen("T", 0); err != nil {
		t.Fatal(err)
	}
	if err := c.native.appendData(stmt.id, [][]byte{{0}}, false); err != nil {
		t.Fatal(err)
	}
	ok, failed, err := stmt.AppendClose()
	if ok != 0 || failed != 1 || err == nil || !strings.Contains(err.Error(), "rejected append row") {
		t.Errorf("close after rejected row: success=%d failure=%d err=%v", ok, failed, err)
	}
	if _, err := c.StageGet(context.Background(), "@~/x", io.Discard); err != nil {
		t.Fatal("GET after acknowledged close", err)
	}
	before := wire.Len()
	if _, _, err := stmt.AppendClose(); err != nil || wire.Len() != before {
		t.Fatal("duplicate CLOSE", err)
	}
	if err := stmt.Free(); err != nil || c.native.stmtUsedCnt != 0 {
		t.Fatal("statement leak", err)
	}
}

// An error returned by a user stream can itself panic during formatting.
// The driver needs the handle lock to disconnect after recovering in Raw.
type stagePanicError struct{}

func (stagePanicError) Error() string { panic("error formatting") }

func TestStageErrorPanicReleasesHandle(t *testing.T) {
	c, _ := stagePeer(t, stageAck(0, 0), stageReply(0, nil))
	defer func() {
		if v := recover(); v != "error formatting" {
			t.Fatalf("unexpected panic: %v", v)
		}
		if !c.mu.TryLock() {
			t.Fatal("cannot disconnect after stream error")
		}
		c.mu.Unlock()
	}()
	r := stageReader(func([]byte) (int, error) { return 0, stagePanicError{} })
	_, _ = c.StagePut(context.Background(), r, "@~/x", -1)
}
