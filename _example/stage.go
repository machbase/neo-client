//go:build example

// Supply MACHBASE_HOST, MACHBASE_PORT, MACHBASE_USER and MACHBASE_PASSWORD.
// Use a Stage name and an explicit final filename, even for streams.
package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"os/signal"
	"time"

	client "github.com/machbase/neo-client/v2"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run() error {
	if len(os.Args) != 4 {
		return errors.New("usage: stage put file @stage/name | get @stage/name file | put-stream - @stage/name | get-stream @stage/name -")
	}
	for _, key := range []string{"MACHBASE_HOST", "MACHBASE_PORT", "MACHBASE_USER", "MACHBASE_PASSWORD"} {
		if os.Getenv(key) == "" {
			return fmt.Errorf("set %s", key)
		}
	}
	addr := url.URL{
		Scheme: "tcp",
		Host:   net.JoinHostPort(os.Getenv("MACHBASE_HOST"), os.Getenv("MACHBASE_PORT")),
		User:   url.UserPassword(os.Getenv("MACHBASE_USER"), os.Getenv("MACHBASE_PASSWORD")),
	}
	db, err := sql.Open(client.DefaultDriverName, addr.String())
	if err != nil {
		return err
	}
	defer db.Close()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, 15*time.Minute)
	defer cancel()
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()

	src, dst := os.Args[2], os.Args[3]
	var n int64
	switch {
	case os.Args[1] == "put":
		n, err = client.PutFile(ctx, conn, src, dst)
	case os.Args[1] == "get":
		n, err = client.GetFile(ctx, conn, src, dst)
	case os.Args[1] == "put-stream" && src == "-":
		n, err = client.PutStream(ctx, conn, os.Stdin, dst)
	case os.Args[1] == "get-stream" && dst == "-":
		_, err = client.GetStream(ctx, conn, src, os.Stdout)
		return err
	default:
		return errors.New("expected put/get with file paths, or put-stream/get-stream with '-' for stdin/stdout")
	}
	if err != nil {
		return err
	}
	fmt.Println(n)
	return nil
}
