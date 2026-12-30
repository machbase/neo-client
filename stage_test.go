package client

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"database/sql/driver"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"
	"time"
)

func TestStageLocalFileProtection(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	local := filepath.Join(dir, "결과 1.bin")
	if _, err := GetFile(ctx, nil, "@~/x", local); !errors.Is(err, sql.ErrConnDone) {
		t.Fatal(err)
	}
	if files, err := os.ReadDir(dir); err != nil || len(files) != 0 {
		t.Fatal("temporary file leaked", files, err)
	}
	// On POSIX the OS must resolve every parent, even just before "..".
	if os.PathSeparator == '/' {
		unresolved := dir + "/missing/../out"
		if _, err := GetFile(ctx, nil, "@~/x", unresolved); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("GET ignored missing directory", err)
		}
	}
	if _, err := GetFile(ctx, nil, "@~/x", local+string(os.PathSeparator)); err == nil || errors.Is(err, sql.ErrConnDone) {
		t.Fatal("GET accepted a target without a filename", err)
	}
	if _, err := PutFile(ctx, nil, dir, "@~/x"); err == nil || errors.Is(err, sql.ErrConnDone) {
		t.Fatal("directory passed to PUT", err)
	}
	if err := os.WriteFile(local, []byte("original"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := GetFile(ctx, nil, "@~/x", local); !errors.Is(err, os.ErrExist) {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(local); err != nil || string(b) != "original" {
		t.Fatal("local file changed", string(b), err)
	}
}

type stageWriteFunc func([]byte) (int, error)

func (write stageWriteFunc) Write(data []byte) (int, error) {
	return write(data)
}

type stageShortWriter struct{}

func (stageShortWriter) Write([]byte) (int, error) { return 0, nil }

type stageCancelReader struct{ cancel context.CancelFunc }

func (r stageCancelReader) Read([]byte) (int, error) {
	r.cancel()
	return 0, io.EOF
}

// Set MACHNET_STAGE_LIVE=1 and the four MACHBASE_* variables used by
// _example/stage.go. Use "append" to also test an APPEND on a temporary
// test table, or "legacy" to verify a server without Stage support.
func TestStageLive(t *testing.T) {
	mode := os.Getenv("MACHNET_STAGE_LIVE")
	if mode != "1" && mode != "append" && mode != "legacy" {
		t.Skip("set MACHNET_STAGE_LIVE=1, append or legacy")
	}
	for _, key := range []string{"MACHBASE_HOST", "MACHBASE_PORT", "MACHBASE_USER", "MACHBASE_PASSWORD"} {
		if os.Getenv(key) == "" {
			t.Fatalf("set %s", key)
		}
	}
	addr := url.URL{
		Scheme: "tcp",
		Host:   net.JoinHostPort(os.Getenv("MACHBASE_HOST"), os.Getenv("MACHBASE_PORT")),
		User:   url.UserPassword(os.Getenv("MACHBASE_USER"), os.Getenv("MACHBASE_PASSWORD")),
	}
	ctx, stop := context.WithTimeout(context.Background(), time.Minute)
	defer stop()
	db, err := sql.Open(DefaultDriverName, addr.String())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	checkSession := func() {
		t.Helper()
		var one int
		if err := conn.QueryRowContext(ctx, "SELECT 1").Scan(&one); err != nil || one != 1 {
			t.Fatal("session unusable after Stage request", one, err)
		}
	}
	checkSession()
	if mode == "legacy" {
		if _, err := GetStream(ctx, conn, "@~/legacy.bin", io.Discard); !errors.Is(err, ErrStageNotSupported) {
			t.Fatal("legacy server must reject Stage transfer", err)
		}
		checkSession()
		return
	}

	// Always clean up our own fresh filenames, including failed uploads.
	newPath := func() string {
		t.Helper()
		var token [16]byte
		if _, err := rand.Read(token[:]); err != nil {
			t.Fatal(err)
		}
		return fmt.Sprintf("go5000_%x.bin", token)
	}
	drop := func(name string) {
		t.Helper()
		if _, err := conn.ExecContext(ctx, "ALTER STAGE @~ DROP FILE IF EXISTS '"+name+"'"); err != nil {
			t.Error("Stage cleanup", err)
		}
	}

	dir := t.TempDir()
	src := filepath.Join(dir, "source 1.bin")
	dst := filepath.Join(dir, "결과 1.bin")
	payload := append(bytes.Repeat([]byte{0, 1, 255}, 20480), '!')
	want := int64(len(payload))
	if err := os.WriteFile(src, payload, 0600); err != nil {
		t.Fatal(err)
	}
	name := newPath()
	defer drop(name)
	stage := "@~/" + name
	if n, err := PutFile(ctx, conn, src, stage); err != nil || n != want {
		t.Fatal("PutFile", n, err)
	}
	if mode == "append" {
		testStageWithAppender(t, ctx, conn, name, want)
	}
	if _, err := PutStream(ctx, conn, bytes.NewReader(nil), stage); err == nil {
		t.Fatal("PUT overwrote an existing Stage file")
	}
	if _, err := GetStream(ctx, conn, stage, stageShortWriter{}); !errors.Is(err, io.ErrShortWrite) {
		t.Fatal("GET short write", err)
	}
	if n, err := GetFile(ctx, conn, stage, dst); err != nil || n != want {
		t.Fatal("GetFile", n, err)
	}
	if _, err := GetFile(ctx, conn, stage, dst); !errors.Is(err, os.ErrExist) {
		t.Fatal("GET overwrote an existing local file", err)
	}
	if b, err := os.ReadFile(dst); err != nil || !bytes.Equal(b, payload) {
		t.Fatal("file bytes changed", err)
	}
	var out bytes.Buffer
	if n, err := GetStream(ctx, conn, stage, &out); err != nil || n != want || !bytes.Equal(payload, out.Bytes()) {
		t.Fatal("GetStream", n, err)
	}

	// Recursive transfer from an application-provided writer must not
	// block on the Raw lock held by the outer transfer.
	write := stageWriteFunc(func(data []byte) (int, error) {
		child, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		if _, err := GetStream(child, conn, stage, io.Discard); !errors.Is(err, ErrStageBusy) {
			return 0, fmt.Errorf("expected busy, got %v", err)
		}
		return len(data), nil
	})
	if n, err := GetStream(ctx, conn, stage, write); err != nil || n != want {
		t.Fatal("recursive GET", n, err)
	}
	checkSession()

	next := newPath()
	defer drop(next)
	stage = "@~/" + next
	run, cancel := context.WithCancel(ctx)
	defer cancel()
	if _, err := PutStream(run, conn, stageCancelReader{cancel}, stage); !errors.Is(err, context.Canceled) {
		t.Fatal("cancelled PUT", err)
	}
	if n, err := PutStream(ctx, conn, bytes.NewReader(nil), stage); err != nil || n != 0 {
		t.Fatal("empty PUT following ABORT", n, err)
	}
	if n, err := GetStream(ctx, conn, stage, io.Discard); err != nil || n != 0 {
		t.Fatal("empty GET", n, err)
	}
	checkSession()
}

func testStageWithAppender(t *testing.T, ctx context.Context, conn *sql.Conn, name string, size int64) {
	t.Helper()
	// Derive a unique table name from the generated file name.
	table := strings.ToUpper(strings.TrimSuffix(name, ".bin"))
	if _, err := conn.ExecContext(ctx, "CREATE LOG TABLE "+table+" (ID INTEGER)"); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if _, err := conn.ExecContext(ctx, "DROP TABLE "+table); err != nil {
			t.Error("APPEND cleanup", err)
		}
	}()
	stage := "@~/" + name
	err := conn.Raw(func(raw any) (err error) {
		handle := raw.(*Conn).handle
		stmt, err := handle.AllocStmt()
		if err != nil {
			return err
		}
		defer func() { err = errors.Join(err, stmt.Free()) }()
		if err := stmt.AppendOpen(table, 0); err != nil {
			return err
		}
		if err := stmt.AppendData(nil, []string{"ID"}, []any{int32(7)}, nil); err != nil {
			return err
		}
		if err := stmt.AppendFlush(); err != nil {
			return err
		}
		if _, err := handle.StageGet(ctx, stage, io.Discard); !errors.Is(err, ErrStageBusy) {
			return fmt.Errorf("GET during APPEND expected busy, got %v", err)
		}
		if ok, fail, err := stmt.AppendClose(); err != nil || ok != 1 || fail != 0 {
			return fmt.Errorf("APPEND result %d/%d: %v", ok, fail, err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if n, err := GetStream(ctx, conn, stage, io.Discard); err != nil || n != size {
		t.Fatal("GET after APPEND", n, err)
	}
	var id int
	if err := conn.QueryRowContext(ctx, "SELECT ID FROM "+table).Scan(&id); err != nil || id != 7 {
		t.Fatal("APPEND row", id, err)
	}
}

// stageTxPeer implements just enough of CMI for database/sql to own a real
// transaction during a transfer. End after ABORT or drop the final FINISH.
func stageTxPeer(listener net.Listener, abortOnly bool) error {
	socket, err := listener.Accept()
	if err != nil {
		return err
	}
	defer socket.Close()
	if err := socket.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		return err
	}
	if _, err := io.CopyN(io.Discard, socket, 9); err != nil {
		return err
	}
	if _, err := io.WriteString(socket, "CMI_READY"); err != nil {
		return err
	}
	// CONNECT, BEGIN, FREE, PUT_OPEN/ABORT, PUT_OPEN/FINISH.
	for _, step := range []struct{ protocol, op byte }{{0, 0}, {8, 0}, {10, 0}, {21, 1}, {21, 7}, {21, 1}, {21, 3}} {
		var header [16]byte
		if _, err := io.ReadFull(socket, header[:]); err != nil {
			return err
		}
		length := binary.BigEndian.Uint32(header[4:])
		if header[3] != step.protocol || length > 64*1024 {
			return fmt.Errorf("unexpected protocol=%d length=%d", header[3], length)
		}
		body := make([]byte, length)
		if _, err := io.ReadFull(socket, body); err != nil {
			return err
		}
		if step.op != 0 && (len(body) < 32 || body[24] != step.op) {
			return fmt.Errorf("expected Stage op %d", step.op)
		}
		if step.op == 3 {
			return nil // drop the connection after receiving FINISH
		}
		var reply []byte
		field := func(id, typ uint32, value uint64) {
			reply = binary.LittleEndian.AppendUint32(reply, id)
			reply = binary.LittleEndian.AppendUint32(reply, typ)
			reply = binary.LittleEndian.AppendUint64(reply, value)
		}
		field(0x10, 11, 0x724f4b5f00000000) // OK
		if step.protocol == 0 {
			field(1, 11, 4<<48|5)
			field(0x40, 11, 1) // session
			field(0x46, 3, 32)
			reply = append(reply, make([]byte, 32)...)
			field(0x49, 9, 1) // Stage supported
		}
		if step.op == 1 {
			field(0x84, 11, 0) // offset
		}
		binary.BigEndian.PutUint32(header[4:], uint32(len(reply)))
		if _, err := socket.Write(append(header[:], reply...)); err != nil {
			return err
		}
		if abortOnly && step.op == 7 {
			return nil
		}
	}
	return nil
}

type stagePanicReader struct{}

func (stagePanicReader) Read([]byte) (int, error) { panic("source panic") }

func TestStageErrorsDuringTransaction(t *testing.T) {
	t.Run("lost finish", func(t *testing.T) { testStageTxError(t, false) })
	t.Run("reader panic", func(t *testing.T) { testStageTxError(t, true) })
}

func testStageTxError(t *testing.T, readerPanic bool) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	done := make(chan error, 1)
	go func() { done <- stageTxPeer(listener, readerPanic) }()

	db, err := sql.Open(DefaultDriverName, "tcp://test:test@"+listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	// Bound any wait for the transaction's read lock. Stage must return
	// before the independent transaction context triggers rollback.
	txCtx, stop := context.WithTimeout(context.Background(), 2*time.Second)
	defer stop()
	tx, err := conn.BeginTx(txCtx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()

	if readerPanic {
		func() {
			defer func() {
				if got := recover(); got != "source panic" || txCtx.Err() != nil {
					t.Fatalf("reader panic: got=%v transaction=%v", got, txCtx.Err())
				}
			}()
			_, _ = PutStream(ctx, conn, stagePanicReader{}, "@~/x")
		}()
	} else {
		// A reader error wrapping ErrBadConn belongs to the input stream only.
		readErr := fmt.Errorf("source: %w", driver.ErrBadConn)
		if _, err := PutStream(ctx, conn, iotest.ErrReader(readErr), "@~/x"); !errors.Is(err, readErr) || txCtx.Err() != nil {
			t.Fatalf("reader error: stage=%v transaction=%v", err, txCtx.Err())
		}
		if _, err := PutStream(ctx, conn, bytes.NewReader(nil), "@~/x"); !errors.Is(err, ErrStageCompletionUnknown) || txCtx.Err() != nil {
			t.Fatalf("lost FINISH: stage=%v transaction=%v", err, txCtx.Err())
		}
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if _, err := GetStream(ctx, conn, "@~/x", io.Discard); !errors.Is(err, driver.ErrBadConn) || txCtx.Err() != nil {
		t.Fatalf("broken connection: stage=%v transaction=%v", err, txCtx.Err())
	}
	_ = tx.Rollback()
	_ = conn.Close()
	if open := db.Stats().OpenConnections; open != 0 {
		t.Fatalf("broken connection returned to pool, open=%d", open)
	}
}
