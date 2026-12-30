package machnet

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	cmiStageVersion     uint64 = (4 << 48) | 5
	cmiStageProtocol           = 21
	cmiCStageTransferID        = 0x49
	cmiStageOpID               = 0x81
	cmiStagePathID             = 0x82
	cmiStageSizeID             = 0x83
	cmiStageOffsetID           = 0x84
	cmiStageLengthID           = 0x85
	cmiStageDataID             = 0x86
	cmiStageEOFID              = 0x87
	stageChunkSize             = 60 * 1024
)

const (
	stagePutOpen byte = iota + 1
	stagePutData
	stagePutFinish
	stageGetOpen
	stageGetData
	stageGetFinish
	stageAbort
)

var (
	// ErrStageNotSupported is returned before any Stage request if the peer
	// did not advertise native file transfer at the end of CONNECT.
	ErrStageNotSupported = errors.New("STAGE_TRANSFER_NOT_SUPPORTED: server did not negotiate native Stage transfers")
	// ErrStageBusy means a different operation owns the connection.
	ErrStageBusy = errors.New("STAGE_TRANSFER_BUSY: connection in use")
	// ErrStageCompletionUnknown means PUT may have published the file.
	ErrStageCompletionUnknown = errors.New("STAGE_TRANSFER_COMPLETION_UNKNOWN: check the destination before retrying")
)

func (c *NativeConn) negotiateStage(units map[uint32][]MarshalUnit) {
	v := units[cmiCStageTransferID]
	c.stageEnabled = c.cancel.enabled && protocolVersion() >= cmiStageVersion && c.serverVersion >= cmiStageVersion &&
		len(v) == 1 && v[0].typ == cmiUIntType && binary.LittleEndian.Uint32(v[0].data) == 1
}

// SupportsStageTransfer reports whether this session negotiated native Stage I/O.
func (conn *ConnHandle) SupportsStageTransfer() bool {
	return conn.IsOpen() && conn.native.stageEnabled
}

// StagePut uploads an uninterpreted byte stream. Use size -1 for an unknown
// length. The reader stays open and must not reenter this connection.
func (conn *ConnHandle) StagePut(ctx context.Context, reader io.Reader, path string, size int64) (int64, error) {
	if reader == nil || size < -1 {
		return 0, errors.New("machbase: invalid Stage input or size")
	}
	return conn.transfer(ctx, path, size, reader, nil)
}

// StageGet streams a Stage file into writer. The writer stays open and must
// not reenter this connection. On failure it may contain a partial file.
func (conn *ConnHandle) StageGet(ctx context.Context, path string, writer io.Writer) (int64, error) {
	if writer == nil {
		return 0, errors.New("machbase: invalid Stage output")
	}
	return conn.transfer(ctx, path, -1, nil, writer)
}

func (conn *ConnHandle) transfer(ctx context.Context, path string, size int64, src io.Reader, dst io.Writer) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if !conn.IsOpen() {
		return 0, makeClientErr("connection closed")
	}
	if !conn.native.stageEnabled {
		return 0, ErrStageNotSupported
	}
	if len(path) == 0 || len(path) > 4096 || !utf8.ValidString(path) || strings.IndexByte(path, 0) >= 0 {
		return 0, errors.New("machbase: invalid Stage path")
	}

	if !conn.native.stageOrAppend.TryLock() {
		return 0, ErrStageBusy
	}
	defer conn.native.stageOrAppend.Unlock()
	stmt, err := conn.AllocStmt()
	if err != nil {
		return 0, err
	}
	// FINISH and ABORT release the remote state. The statement exists
	// exclusively for this transfer and must never send a separate FREE.
	defer conn.native.releaseStmtID(stmt.id)
	n, err := stmt.stageTransfer(ctx, path, size, src, dst)
	// Format user-supplied errors before locking: their Error or Unwrap
	// methods may panic or call back into the connection.
	var status StatusError
	status.setErr(err)
	conn.mu.Lock()
	conn.lastErr = status
	conn.mu.Unlock()
	return n, err
}

type stageTransfer struct {
	stmt   *StmtHandle
	path   string
	size   int64
	offset int64
	active bool
	buf    [cmiPacketMaxBody]byte
}

// Keep the session exclusively for the transfer. Cancellation uses its own
// lock and socket. No connection/statement allocation locks are held here.
func (stmt *StmtHandle) stageTransfer(ctx context.Context, path string, size int64, src io.Reader, dst io.Writer) (n int64, err error) {
	c := stmt.conn.native
	if !c.mu.TryLock() {
		return 0, ErrStageBusy
	}
	defer c.mu.Unlock()
	if c.isClosed() {
		return 0, makeClientErr("connection closed")
	}
	x := stageTransfer{stmt: stmt, path: path, size: size}
	defer func() {
		if !x.active {
			return
		}
		// A local stream error or cancellation between packets must
		// clean up the server even if the caller's context is done.
		cleanup, cancel := context.WithTimeout(context.Background(), cancelTimeout)
		defer cancel()
		if _, abortErr := x.exchange(cleanup, stageAbort, nil); abortErr != nil {
			c.markBrokenLocked()
			err = errors.Join(err, abortErr)
		}
	}()
	if src != nil {
		err = x.put(ctx, src)
	} else {
		err = x.get(ctx, dst)
	}
	if err != nil {
		return 0, err
	}
	return x.offset, nil
}

func (x *stageTransfer) put(ctx context.Context, src io.Reader) error {
	if _, err := x.exchange(ctx, stagePutOpen, nil); err != nil {
		return err
	}
	for empty := 0; ; {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, err := src.Read(x.buf[:stageChunkSize])
		if n < 0 || n > stageChunkSize {
			return makeClientErr("invalid Stage reader byte count")
		}
		if err != nil && err != io.EOF {
			return err
		}
		if n > 0 {
			empty = 0
			if int64(n) > math.MaxInt64-x.offset || (x.size >= 0 && int64(n) > x.size-x.offset) {
				return makeClientErr("STAGE_TRANSFER_SIZE_MISMATCH: upload larger than expected")
			}
			if _, writeErr := x.exchange(ctx, stagePutData, x.buf[:n]); writeErr != nil {
				return writeErr
			}
		} else if err == nil {
			empty++
			if empty >= 100 {
				return io.ErrNoProgress
			}
		}
		if err == io.EOF {
			break
		}
	}
	if x.size >= 0 && x.offset != x.size {
		return makeClientErr("STAGE_TRANSFER_SIZE_MISMATCH: upload shorter than expected")
	}
	_, err := x.exchange(ctx, stagePutFinish, nil)
	return err
}

func (x *stageTransfer) get(ctx context.Context, dst io.Writer) error {
	if _, err := x.exchange(ctx, stageGetOpen, nil); err != nil {
		return err
	}
	for {
		data, err := x.exchange(ctx, stageGetData, nil)
		if err != nil {
			return err
		}
		if data == nil { // Only a validated EOF response can return nil.
			break
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		n, err := dst.Write(data)
		if err != nil {
			return err
		}
		if n != len(data) {
			return io.ErrShortWrite
		}
	}
	_, err := x.exchange(ctx, stageGetFinish, nil)
	return err
}

func (x *stageTransfer) request(op byte, data []byte) []byte {
	w := x.stmt.conn.native.queryWriter(cmiStageProtocol, x.stmt.id)
	w.addUInt8(cmiStageOpID, op)
	switch op {
	case stagePutOpen, stageGetOpen:
		w.addString(cmiStagePathID, x.path)
		if op == stagePutOpen {
			w.addSInt64(cmiStageSizeID, x.size)
		}
	case stagePutData, stageGetData, stagePutFinish, stageGetFinish:
		w.addUInt64(cmiStageOffsetID, uint64(x.offset))
		if op == stagePutData {
			w.addUInt32(cmiStageLengthID, uint32(len(data)))
			w.addBinary(cmiStageDataID, data)
		} else if op == stageGetData {
			w.addUInt32(cmiStageLengthID, stageChunkSize)
		}
	}
	return w.finalize()[0]
}

// exchange checks every ACK before allowing the next chunk. A transport or
// framing failure retires the socket and never triggers a transparent retry.
func (x *stageTransfer) exchange(ctx context.Context, op byte, data []byte) ([]byte, error) {
	c := x.stmt.conn.native
	p := x.request(op, data)
	if c.queryTimeout > 0 {
		_ = c.netConn.SetWriteDeadline(time.Now().Add(c.queryTimeout))
		defer c.netConn.SetWriteDeadline(time.Time{})
	}
	finish, err := c.beginCancelable(ctx, p)
	if err != nil {
		return nil, err
	}
	defer finish()
	if err = writePacket(c.bw, p); err == nil {
		err = c.bw.Flush()
	}
	var reply []byte
	if err == nil {
		reply, err = x.response(op, len(data))
	}
	if err == nil {
		x.active = op != stagePutFinish && op != stageGetFinish && op != stageAbort
		return reply, nil
	}
	x.active = false
	var server *StatusError
	if errors.As(err, &server) {
		// The server unwinds its own state on a Stage error.
		if op == stagePutFinish && strings.Contains(server.msg, "COMPLETION_UNKNOWN") {
			return nil, errors.Join(ErrStageCompletionUnknown, err)
		}
		return nil, queryError(ctx, err)
	}
	c.markBrokenLocked()
	if ctx.Err() != nil {
		err = errors.Join(err, ctx.Err())
	}
	if op == stagePutFinish {
		err = errors.Join(ErrStageCompletionUnknown, err)
	}
	return nil, err
}

func (r *MarshalReader) stageField(id, typ uint32) ([]byte, error) {
	u, ok, err := r.next()
	if err != nil {
		return nil, err
	}
	if !ok || u.id != id || u.typ != typ {
		return nil, fmt.Errorf("expected Stage field %#x of type %#x", id, typ)
	}
	return u.data, nil
}

// All Stage responses are one bounded frame. Validate the frame size before
// reading payloads, and verify the cumulative offset independently.
func (x *stageTransfer) response(op byte, sent int) ([]byte, error) {
	c := x.stmt.conn.native
	var h [packetHeaderSize]byte
	proto, flag, _, stmtID, size, err := readPacketHeader(c.br, &h)
	if err != nil {
		return nil, err
	}
	if proto != cmiStageProtocol || flag != 0 || stmtID != x.stmt.id || size > len(x.buf)-packetHeaderSize {
		return nil, errors.New("invalid Stage response header")
	}
	if _, err := io.ReadFull(c.br, x.buf[:size]); err != nil {
		return nil, err
	}
	r := newMarshalReader(x.buf[:size])
	status, err := r.stageField(cmiRResultID, cmiULongType)
	if err != nil {
		return nil, err
	}
	result := binary.LittleEndian.Uint64(status)
	if result != cmiOKResult {
		if statusCode(result) != cmiCMErrorResult {
			return nil, errors.New("invalid Stage result")
		}
		msg, err := r.stageField(cmiRMessageID, cmiStringType)
		if err != nil {
			return nil, err
		}
		return nil, makeServerErr(statusErrNo(result), string(msg))
	}
	var data []byte
	switch op {
	case stageAbort:
	case stageGetOpen:
		v, err := r.stageField(cmiStageSizeID, cmiSLongType)
		if err != nil {
			return nil, err
		}
		x.size = int64(binary.LittleEndian.Uint64(v))
		if x.size < -1 {
			return nil, errors.New("invalid Stage source size")
		}
	default:
		v, err := r.stageField(cmiStageOffsetID, cmiULongType)
		if err != nil {
			return nil, err
		}
		off := int64(binary.LittleEndian.Uint64(v))
		if op == stageGetData {
			eof, err := r.stageField(cmiStageEOFID, cmiUCharType)
			if err != nil {
				return nil, err
			}
			switch eof[0] {
			case 0:
				data, err = r.stageField(cmiStageDataID, cmiBinaryType)
				if err != nil {
					return nil, err
				}
				if len(data) == 0 || len(data) > stageChunkSize {
					return nil, errors.New("invalid Stage data length")
				}
			case 1:
				if x.size >= 0 && x.size != off {
					return nil, errors.New("STAGE_TRANSFER_SIZE_MISMATCH: premature EOF")
				}
			default:
				return nil, errors.New("invalid Stage EOF flag")
			}
		}
		if off < x.offset || off-x.offset != int64(sent+len(data)) || (x.size >= 0 && off > x.size) {
			return nil, errors.New("invalid Stage response offset")
		}
		x.offset = off
	}
	if r.off != len(r.buf) {
		return nil, errors.New("unexpected trailing Stage fields")
	}
	return data, nil
}
