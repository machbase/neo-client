package machnet

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"os"
	"strconv"
	"testing"
	"time"
)

func TestCancelConnectCredentials(t *testing.T) {
	for _, test := range []struct {
		name    string
		version uint64
		size    int
		valid   bool
	}{
		{"legacy", (4 << 48) | 4, 0, true},
		{"current with key", cancelVersion, 32, true},
		{"server without key", cancelVersion, 0, true},
		{"truncated", cancelVersion, 31, false},
		{"unexpected legacy key", (4 << 48) | 4, 32, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := &NativeConn{sessionID: 7, serverVersion: test.version}
			w := newMarshalWriter(cmiConnectProtocol, 0, 0)
			if test.size != 0 {
				w.addBinary(cancelKeyID, make([]byte, test.size))
			}
			units, err := collectUnits(w.finalize()[0][16:])
			if err != nil {
				t.Fatal(err)
			}
			if (c.negotiateCancel(units) == nil) != test.valid {
				t.Fatal("unexpected negotiation result")
			}
			if !test.valid {
				return
			}
			packet := c.queryWriter(cmiFetchProtocol, 2)
			packet.addUInt32(cmiFIDID, 2)
			data := packet.finalize()[0]
			if test.size > 0 {
				end, err := c.beginCancelable(context.Background(), data)
				if err != nil {
					t.Fatal(err)
				}
				if binary.LittleEndian.Uint32(data[16:]) != requestID || binary.LittleEndian.Uint64(data[24:]) != 1 {
					t.Fatal("request ID missing")
				}
				end()
				if c.cancel.active != 0 {
					t.Fatal("request still active")
				}
			} else if binary.LittleEndian.Uint32(data[16:]) != cmiFIDID || !errors.Is(c.cancelCurrent(context.Background(), nil), ErrCancelNotSupported) {
				t.Fatal("legacy wire changed")
			}
		})
	}
}

// Run with MACHNET_CANCEL_ADDR set to a native host:port. Set
// MACHNET_CANCEL_LEGACY=1 to verify a server without cancellation tokens.
func TestCancelLive(t *testing.T) {
	addr := os.Getenv("MACHNET_CANCEL_ADDR")
	if addr == "" {
		t.Skip("MACHNET_CANCEL_ADDR not set")
	}
	host, p, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(p)
	if err != nil {
		t.Fatal(err)
	}
	env, err := Initialize()
	if err != nil {
		t.Fatal(err)
	}
	defer env.Finalize()
	c, err := env.Connect(ConnConfig{Host: host, Port: port, User: "SYS", Password: "manager"})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Disconnect()
	sid := c.SessionID()
	if c.native.password != "" {
		t.Fatal("password retained")
	}
	stmt, err := c.AllocStmt()
	if err != nil {
		t.Fatal(err)
	}
	defer stmt.Free()
	ctx := context.Background()
	check := func() {
		s, e := c.AllocStmt()
		if e != nil {
			t.Fatal(e)
		}
		defer s.Free()
		if e = s.ExecDirect(ctx, "SELECT 1"); e != nil {
			t.Fatal(e)
		}
		row, e := s.Fetch(ctx)
		if e != nil || len(row) != 1 || sid != c.SessionID() {
			t.Fatal(row, e)
		}
	}
	check()
	if os.Getenv("MACHNET_CANCEL_LEGACY") == "1" {
		if c.SupportsCancel() || !errors.Is(c.Cancel(ctx), ErrCancelNotSupported) {
			t.Fatal("expected unsupported cancellation")
		}
		check()
		return
	}
	if !c.SupportsCancel() {
		t.Fatal("native cancellation missing")
	}
	const sql = "select count(*) from v$columns a,v$columns b,v$columns c where a.type=b.type and b.type=c.type"
	for _, mode := range []string{"connection", "statement", "deadline"} {
		timeout := 5 * time.Second
		if mode == "deadline" {
			timeout = 150 * time.Millisecond
		}
		run, stop := context.WithTimeout(ctx, timeout)
		result := make(chan error, 1)
		go func() { result <- stmt.ExecDirect(run, sql) }()
		if mode != "deadline" {
			// Wait for actual request registration instead of assuming a
			// scheduled worker has already acquired its socket.
			for {
				c.native.cancel.Lock()
				active := c.native.cancel.active
				c.native.cancel.Unlock()
				if active != 0 {
					break
				}
				select {
				case err := <-result:
					stop()
					t.Fatalf("query ended before cancel: %v", err)
				case <-run.Done():
					stop()
					t.Fatal("query did not start")
				case <-time.After(time.Millisecond):
				}
			}
			if mode == "connection" {
				err = c.Cancel(ctx)
			} else {
				err = stmt.Cancel(ctx)
			}
			if err != nil {
				stop()
				t.Fatal(mode, err)
			}
		}
		err = <-result
		code, _ := stmt.Error()
		stop()
		if err == nil || code != 3027 {
			t.Fatalf("%s: code=%d err=%v", mode, code, err)
		}
		check()
	}
}

// A late NO_MATCH must never retry against a newer execution on the same
// statement. Observe the real control socket while the data socket is busy.
func TestCancelWireGeneration(t *testing.T) {
	ln, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	deadline := time.Now().Add(3 * time.Second)
	if err = ln.SetDeadline(deadline); err != nil {
		t.Fatal(err)
	}
	sock, err := net.DialTimeout("tcp", ln.Addr().String(), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer sock.Close()
	peer, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()

	c := &NativeConn{sessionID: 1<<40 | 7, netConn: sock}
	c.cancel.enabled = true
	for i := range c.cancel.key {
		c.cancel.key[i] = byte(i)
	}
	conn := &ConnHandle{native: c}
	owner := &StmtHandle{conn: conn, id: 17, fetchLast: true}
	other := &StmtHandle{conn: conn, id: 18, fetchLast: true}
	ctx, stop := context.WithDeadline(context.Background(), deadline)
	defer stop()
	begin := func() func() {
		w := c.queryWriter(cmiExecuteProtocol, owner.id)
		w.addUInt64(cmiPIDID, uint64(owner.id))
		finish, err := c.beginCancelable(ctx, w.finalize()[0])
		if err != nil {
			t.Fatal(err)
		}
		return finish
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	finish := begin()
	if err = other.Cancel(ctx); err != nil {
		t.Fatal(err)
	}
	result := make(chan error, 1)
	go func() { result <- owner.Cancel(ctx) }()
	control, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer control.Close()
	if err = control.SetDeadline(deadline); err != nil {
		t.Fatal(err)
	}
	var greeting [cmiProtoCnt]byte
	if _, err = io.ReadFull(control, greeting[:]); err != nil || string(greeting[:]) != cmiHandshakePayload {
		t.Fatal("unexpected transport handshake", err)
	}
	if err = writePacket(control, []byte(cmiHandshakeReady)); err != nil {
		t.Fatal(err)
	}
	var request Packet
	if err = request.Read(control); err != nil {
		t.Fatal(err)
	}
	body := request.body
	if request.protocol != 20 || len(body) != 80 {
		t.Fatalf("expected one CANCEL_REQUEST, protocol=%d size=%d", request.protocol, len(body))
	}
	le := binary.LittleEndian
	if le.Uint32(body) != cmiCSIDID || le.Uint64(body[8:]) != c.sessionID ||
		le.Uint32(body[16:]) != cancelKeyID || le.Uint64(body[24:]) != 32 ||
		!bytes.Equal(body[32:64], c.cancel.key[:]) ||
		le.Uint32(body[64:]) != requestID || le.Uint64(body[72:]) != 1 {
		t.Fatal("incorrect cancellation target")
	}

	finish()
	finishNext := begin()
	defer finishNext()
	reply := newMarshalWriter(cancelProtocol, 0, 0)
	reply.addUInt32(cancelStatusID, 1)
	if err = writePacket(control, reply.finalize()[0]); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-result:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("cancel did not finish")
	}
	if c.cancel.active != 2 || !conn.IsOpen() {
		t.Fatal("new request or connection was lost")
	}
	if err = ln.SetDeadline(time.Now().Add(30 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	if extra, err := ln.Accept(); err == nil {
		extra.Close()
		t.Fatal("retried stale cancellation")
	} else if !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatal(err)
	}
}
