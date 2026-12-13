package provider

import (
	"context"
	"io"
	"os"
	"os/signal"
	"syscall"
)

// TailBytes bounds the output kept in memory per stream for limit detection.
const TailBytes = 64 * 1024

// Tail keeps the last TailBytes written to it. It lives only in memory and must
// never be persisted or logged.
type Tail struct{ buf []byte }

func (t *Tail) Write(p []byte) (int, error) {
	n := len(p)
	if len(p) > TailBytes {
		p = p[len(p)-TailBytes:]
	}
	if len(t.buf)+len(p) > TailBytes {
		t.buf = t.buf[:copy(t.buf, t.buf[len(t.buf)+len(p)-TailBytes:])]
	}
	t.buf = append(t.buf, p...)
	return n, nil
}

// Bytes returns the retained tail.
func (t *Tail) Bytes() []byte { return t.buf }

// tee passes output through unchanged, recording what was written.
type tee struct {
	w    io.Writer
	tail *Tail
}

func (t *tee) Write(p []byte) (int, error) {
	_, _ = t.tail.Write(p)
	return t.w.Write(p)
}

// RunTee is RunWithIO that also records each stream's tail. The child writes to
// pipes, so use it only when no terminal UI is involved. Streams that share a
// destination (2>&1) share one pipe, keeping their order, and fill outTail.
func RunTee(in io.Reader, out, errOut io.Writer, outTail, errTail *Tail) Runner {
	return RunTeeIn("", in, out, errOut, outTail, errTail)
}

// RunTeeIn is RunTee with the child's working directory ("" means sb's own).
func RunTeeIn(dir string, in io.Reader, out, errOut io.Writer, outTail, errTail *Tail) Runner {
	return func(path string, args, env []string) (int, error) {
		// A closed downstream pipe must reach the child as it would without
		// sb in between, not kill sb on fd 1 or 2.
		pipe := make(chan os.Signal, 1)
		signal.Notify(pipe, syscall.SIGPIPE)
		defer signal.Stop(pipe)
		stdout := &tee{out, outTail}
		var stderr io.Writer = &tee{errOut, errTail}
		if sameStream(out, errOut) {
			stderr = stdout
		}
		return RunWithContext(context.Background(), dir, in, stdout, stderr)(path, args, env)
	}
}

func sameStream(a, b io.Writer) bool {
	af, aok := a.(*os.File)
	bf, bok := b.(*os.File)
	if aok && bok {
		ai, aerr := af.Stat()
		bi, berr := bf.Stat()
		return aerr == nil && berr == nil && os.SameFile(ai, bi)
	}
	return a == b
}
