package client

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"testing"
	"time"
)

func TestCancelPoolLive(t *testing.T) {
	addr := os.Getenv("MACHNET_CANCEL_ADDR")
	if addr == "" || os.Getenv("MACHNET_CANCEL_LEGACY") != "" {
		t.Skip("requires native cancellation server")
	}
	db, err := sql.Open(DefaultDriverName, "server="+addr+";user=SYS;password=manager")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	query := func() uint64 {
		c, err := db.Conn(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		var v int
		if err = c.QueryRowContext(context.Background(), "SELECT 1").Scan(&v); err != nil || v != 1 {
			t.Fatal(v, err)
		}
		var sid uint64
		if err = c.Raw(func(driver any) error { sid = driver.(*Conn).handle.SessionID(); return nil }); err != nil {
			t.Fatal(err)
		}
		return sid
	}
	before := query()
	ctx, stop := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer stop()
	rows, err := db.QueryContext(ctx, "select count(*) from v$columns a,v$columns b,v$columns c where a.type=b.type and b.type=c.type")
	if rows != nil {
		rows.Close()
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("cancel result %v", err)
	}
	if after := query(); after != before {
		t.Fatalf("connection replaced %d -> %d", before, after)
	}
}
