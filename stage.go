package client

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"

	"github.com/machbase/neo-client/v2/machnet"
)

var (
	// ErrStageBusy indicates an active transfer or open APPEND on the same connection.
	ErrStageBusy = machnet.ErrStageBusy
	// ErrStageNotSupported indicates that the server lacks native Stage transfers.
	ErrStageNotSupported = machnet.ErrStageNotSupported
	// ErrStageCompletionUnknown means PUT may have already published the file.
	// Inspect the destination before deciding whether to retry.
	ErrStageCompletionUnknown = machnet.ErrStageCompletionUnknown
)

// PutFile uploads one regular file to an explicit Stage filename without
// replacing an existing file. localFile is a path on the client machine.
func PutFile(ctx context.Context, conn *sql.Conn, localFile, stageFile string) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	// Reject special files (in particular blocking pipes) before opening.
	info, err := os.Stat(localFile)
	if err != nil {
		return 0, err
	}
	if !info.Mode().IsRegular() {
		return 0, fmt.Errorf("machbase: expected a regular file: %s", localFile)
	}
	f, err := os.OpenFile(localFile, os.O_RDONLY|stageNonblock, 0)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	info, err = f.Stat()
	if err != nil {
		return 0, err
	}
	if !info.Mode().IsRegular() {
		return 0, fmt.Errorf("machbase: expected a regular file: %s", localFile)
	}
	return stageConn(ctx, conn, func(c *machnet.ConnHandle) (int64, error) {
		return c.StagePut(ctx, f, stageFile, info.Size())
	})
}

// GetFile downloads one Stage file. The destination directory must exist.
// No partial file is published to localFile, even if another process creates
// that name during the download.
func GetFile(ctx context.Context, conn *sql.Conn, stageFile, localFile string) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	// Preserve ".." after symlinks. The OS must resolve the same parent
	// for the temporary file and the final link.
	dir, name := filepath.Split(localFile)
	if name == "" || name == "." || name == ".." {
		return 0, &os.PathError{Op: "get", Path: localFile, Err: os.ErrInvalid}
	}
	if dir == "" {
		dir = "."
	}
	if _, err := os.Lstat(localFile); err == nil {
		return 0, &os.PathError{Op: "get", Path: localFile, Err: os.ErrExist}
	} else if !errors.Is(err, os.ErrNotExist) {
		return 0, err
	}
	tmp, err := os.CreateTemp(dir, ".machbase-stage-*")
	if err != nil {
		return 0, err
	}
	defer os.Remove(tmp.Name())
	n, err := GetStream(ctx, conn, stageFile, tmp)
	if err == nil {
		err = tmp.Sync()
	}
	if closeErr := tmp.Close(); err != nil {
		return 0, err
	} else if closeErr != nil {
		return 0, closeErr
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	// Link is atomic and fails if the destination exists. Never fall back
	// to Rename on filesystems that do not support hard links.
	if err := os.Link(tmp.Name(), localFile); err != nil {
		return 0, err
	}
	return n, nil
}

// PutStream uploads reader until EOF without closing it. The reader must not
// use conn recursively. It is responsible for interrupting a blocked local
// Read when ctx is canceled.
func PutStream(ctx context.Context, conn *sql.Conn, reader io.Reader, stageFile string) (int64, error) {
	return stageConn(ctx, conn, func(c *machnet.ConnHandle) (int64, error) {
		return c.StagePut(ctx, reader, stageFile, -1)
	})
}

// GetStream writes a Stage file to writer without closing it. On error,
// writer may contain a partial result. Like PutStream, this call owns conn
// until it returns and cannot interrupt an arbitrary blocked local Write.
func GetStream(ctx context.Context, conn *sql.Conn, stageFile string, writer io.Writer) (int64, error) {
	return stageConn(ctx, conn, func(c *machnet.ConnHandle) (int64, error) {
		return c.StageGet(ctx, stageFile, writer)
	})
}

// sql.Conn.Raw takes a blocking driver lock, including during user stream
// callbacks. Reject concurrent and recursive transfers before taking it.
var activeStageConns sync.Map // *sql.Conn -> struct{}, only while in use

// Keep the driver connection pinned throughout OPEN, DATA and FINISH/ABORT.
// Returning even a wrapped driver.ErrBadConn to Raw closes sql.Conn and
// waits for outstanding transactions or rows. The caller may only release
// them once we return. Keep the transfer error outside Raw. machnet closes
// a broken socket and Conn.IsValid keeps it out of the pool.
func stageConn(ctx context.Context, conn *sql.Conn, fn func(*machnet.ConnHandle) (int64, error)) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if conn == nil {
		return 0, sql.ErrConnDone
	}
	if _, busy := activeStageConns.LoadOrStore(conn, struct{}{}); busy {
		return 0, ErrStageBusy
	}
	defer activeStageConns.Delete(conn)
	var n int64
	var cause error
	var panicValue any
	err := conn.Raw(func(raw any) error {
		c, ok := raw.(*Conn)
		if !ok {
			return fmt.Errorf("machbase: not a machbase connection, got %T", raw)
		}
		c.sessionMu.Lock()
		defer c.sessionMu.Unlock()
		if !c.IsValid() {
			cause = driver.ErrBadConn
			return nil
		}
		// Raw also treats panics as ErrBadConn. Discard the socket as
		// usual but propagate the panic only after releasing Raw's lock.
		defer func() {
			if v := recover(); v != nil {
				_ = c.handle.Disconnect()
				panicValue = v
			}
		}()
		n, cause = fn(c.handle)
		if !c.IsValid() && cause == nil {
			cause = driver.ErrBadConn
		}
		if _, ok := cause.(*machnet.StatusError); ok {
			if code, _ := c.handle.Error(); code != 0 {
				cause = c.ErrorOf(cause)
			}
		}
		return nil
	})
	if panicValue != nil {
		panic(panicValue)
	}
	if cause != nil {
		return 0, cause
	}
	return n, err
}
