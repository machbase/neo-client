package machnet

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"time"
)

const (
	cancelProtocol = 20
	cancelCapID    = 0x45
	cancelKeyID    = 0x46
	requestID      = 0x47
	cancelStatusID = 0x48
	cancelTimeout  = 5 * time.Second
)

// Preserve both the server code and the caller's cancellation cause. A
// normal response wins the race even if the deadline has just elapsed.
func queryError(ctx context.Context, err error) error {
	var status *StatusError
	if ctx != nil && ctx.Err() != nil && errors.As(err, &status) && status.code == 3027 {
		return errors.Join(err, ctx.Err())
	}
	return err
}

// ErrCancelNotSupported indicates that the peer did not negotiate cancellation.
var ErrCancelNotSupported = errors.New("server does not support native query cancellation")

// QueryCanceler is optional so existing connection implementations remain valid.
type QueryCanceler interface {
	SupportsCancel() bool
	Cancel(context.Context) error
}

// The socket mutex is held across a round trip. Cancellation must never wait for it.
type cancelState struct {
	sync.Mutex
	enabled  bool
	key      [32]byte
	sequence uint64
	active   uint64
	stmt     uint32
}

func (c *NativeConn) negotiateCancel(units map[uint32][]MarshalUnit) error {
	caps, keys := units[cancelCapID], units[cancelKeyID]
	if len(caps) == 0 && len(keys) == 0 {
		return nil
	}
	if len(caps) != 1 || caps[0].typ != cmiUIntType || binary.LittleEndian.Uint32(caps[0].data) != 1 ||
		len(keys) != 1 || keys[0].typ != cmiBinaryType || len(keys[0].data) != 32 || c.sessionID == 0 {
		return errors.New("invalid native cancellation capability")
	}
	copy(c.cancel.key[:], keys[0].data)
	clear(keys[0].data)
	c.cancel.enabled = true
	return nil
}

func (c *NativeConn) clearCancel() {
	c.cancel.Lock()
	clear(c.cancel.key[:])
	c.cancel.active = 0
	c.cancel.Unlock()
}

// SupportsCancel reports whether the current connection negotiated native cancel.
func (conn *ConnHandle) SupportsCancel() bool {
	return conn.IsOpen() && conn.native.cancel.enabled
}

// Cancel requests cancellation of the active round trip. The original call
// receives its result, including successful completion racing with cancel.
func (conn *ConnHandle) Cancel(ctx context.Context) error {
	if !conn.IsOpen() {
		return net.ErrClosed
	}
	return conn.native.cancelCurrent(ctx, nil)
}

// Cancel only targets this handle, even if its statement ID is later reused.
func (stmt *StmtHandle) Cancel(ctx context.Context) error {
	if stmt == nil || stmt.conn == nil || !stmt.conn.IsOpen() {
		return net.ErrClosed
	}
	return stmt.conn.native.cancelCurrent(ctx, stmt)
}

func (c *NativeConn) cancelCurrent(ctx context.Context, stmt *StmtHandle) error {
	if !c.cancel.enabled {
		return ErrCancelNotSupported
	}
	c.cancel.Lock()
	id := c.cancel.active
	if stmt != nil && (stmt.released.Load() || c.cancel.stmt != stmt.id) {
		id = 0
	}
	c.cancel.Unlock()
	if id == 0 {
		if stmt != nil && stmt.mu.TryLock() {
			defer stmt.mu.Unlock()
			if !stmt.closed && (!stmt.fetchLast || stmt.rowPos < len(stmt.rows)) {
				stmt.cancelRows = true
			}
		}
		return nil
	}
	return c.cancelRequest(ctx, id)
}

func (c *NativeConn) cancelRequest(ctx context.Context, id uint64) error {
	ctx, stop := context.WithTimeout(ctx, cancelTimeout)
	defer stop()
	for attempt := 0; attempt <= 3; attempt++ {
		c.cancel.Lock()
		active, key := c.cancel.active, c.cancel.key
		c.cancel.Unlock()
		if active != id {
			return nil
		}
		status, err := c.sendCancel(ctx, key, id)
		if err != nil {
			return err
		}
		if status == 0 {
			return nil
		}
		if status != 1 {
			return fmt.Errorf("invalid cancel status %d", status)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Duration(attempt+1) * time.Millisecond):
		}
	}
	c.cancel.Lock()
	defer c.cancel.Unlock()
	if c.cancel.active == id {
		return errors.New("server did not match cancellation request")
	}
	return nil
}

func (c *NativeConn) sendCancel(ctx context.Context, key [32]byte, id uint64) (uint32, error) {
	// Dial the selected peer, never fail over to a different broker.
	sock, err := (&net.Dialer{}).DialContext(ctx, "tcp", c.netConn.RemoteAddr().String())
	if err != nil {
		return 0, err
	}
	defer sock.Close()
	stop := context.AfterFunc(ctx, func() { sock.Close() })
	defer stop()
	deadline, _ := ctx.Deadline()
	if err = sock.SetDeadline(deadline); err != nil {
		return 0, err
	}
	if err = writePacket(sock, []byte(cmiHandshakePayload)); err != nil {
		return 0, err
	}
	var ready [cmiProtoCnt]byte
	if _, err = io.ReadFull(sock, ready[:]); err != nil {
		return 0, err
	}
	if string(ready[:]) != cmiHandshakeReady {
		return 0, errors.New("cancel handshake failed")
	}
	w := newMarshalWriter(cancelProtocol, 0, 0)
	w.addUInt64(cmiCSIDID, c.sessionID)
	w.addBinary(cancelKeyID, key[:])
	w.addUInt64(requestID, id)
	if err = writePacket(sock, w.finalize()[0]); err != nil {
		return 0, err
	}
	var h [packetHeaderSize]byte
	protocol, flag, _, _, n, err := readPacketHeader(sock, &h)
	if err != nil {
		return 0, err
	}
	if protocol != cancelProtocol || flag != 0 || n != marshalHeaderSize {
		return 0, errors.New("invalid cancel response")
	}
	var body [marshalHeaderSize]byte
	if _, err = io.ReadFull(sock, body[:]); err != nil {
		return 0, err
	}
	u, ok, err := newMarshalReader(body[:]).next()
	if err != nil || !ok || u.id != cancelStatusID || u.typ != cmiUIntType {
		return 0, errors.New("invalid cancel status")
	}
	return binary.LittleEndian.Uint32(u.data), nil
}

// Reserve space before packet fragmentation. Assign the sequence in wire order.
func (c *NativeConn) queryWriter(protocol byte, stmt uint32) *MarshalWriter {
	w := newMarshalWriter(protocol, stmt, 0)
	if c.cancel.enabled {
		w.addUInt64(requestID, 0)
	}
	return w
}

func (c *NativeConn) beginCancelable(ctx context.Context, first []byte) (func(), error) {
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	c.cancel.Lock()
	if c.cancel.sequence == ^uint64(0) {
		c.cancel.Unlock()
		return nil, errors.New("request ID exhausted")
	}
	c.cancel.sequence++
	id := c.cancel.sequence
	c.cancel.active = id
	c.cancel.stmt = binary.BigEndian.Uint32(first[8:12])
	binary.LittleEndian.PutUint64(first[packetHeaderSize+8:], id)
	c.cancel.Unlock()
	var stop func() bool
	var done chan struct{}
	if ctx != nil && ctx.Done() != nil {
		done = make(chan struct{})
		stop = context.AfterFunc(ctx, func() {
			defer close(done)
			// Bound both cancellation and draining the original response.
			_ = c.netConn.SetDeadline(time.Now().Add(cancelTimeout))
			_ = c.cancelRequest(context.Background(), id)
		})
	}
	return func() {
		c.cancel.Lock()
		c.cancel.active = 0
		c.cancel.Unlock()
		if stop != nil {
			if !stop() {
				<-done
			}
			_ = c.netConn.SetDeadline(time.Time{})
		}
	}, nil
}

// Abort interrupts blocked I/O when the owner has permanently gone away.
func (conn *ConnHandle) Abort() error {
	if conn == nil || conn.native == nil {
		return net.ErrClosed
	}
	c := conn.native
	if c.closed.Swap(true) {
		return nil
	}
	c.clearCancel()
	return c.netConn.Close()
}
