package ui

import (
	"os"
	"os/signal"
	"syscall"
)

// SurviveBrokenPipe keeps the process alive when stdout or stderr is a pipe
// whose reader has gone (`obol … | head`): until the returned function is
// called, such writes fail with EPIPE (and are dropped) instead of killing
// the process with SIGPIPE. Scope it to a step that must finish once
// started; never leave it on for a loop that only ends when its output is
// closed (a --watch).
func SurviveBrokenPipe() (restore func()) {
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGPIPE)

	return func() { signal.Stop(ch) }
}
