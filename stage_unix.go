//go:build unix

package client

import "syscall"

// A file may be replaced between Stat and OpenFile. Avoid waiting on a pipe.
const stageNonblock = syscall.O_NONBLOCK
