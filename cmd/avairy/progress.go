package main

import (
	"fmt"
	"io"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/term"
)

// progress reports what core is doing while it starts (reading journals, scanning project dirs,
// …), so a slow start doesn't look like a hang. It writes to stderr until finish is called — after
// that the TUI owns the terminal and progress goes quiet. On a terminal each step shows as
// "…" while it runs and is rewritten in place with its result; otherwise only results are printed.
// A nil *progress is silent (tests, projects started later).
type progress struct {
	mu    sync.Mutex
	w     io.Writer
	tty   bool
	start time.Time
	off   atomic.Bool
}

func newProgress() *progress {
	return &progress{w: os.Stderr, tty: term.IsTerminal(int(os.Stderr.Fd())), start: time.Now()}
}

// step announces work starting; call the returned func with a short result once it's done.
func (p *progress) step(format string, args ...any) func(result string, args ...any) {
	if p == nil || p.off.Load() {
		return func(string, ...any) {}
	}
	what := fmt.Sprintf(format, args...)
	t0 := time.Now()
	p.mu.Lock()
	if p.tty {
		fmt.Fprintf(p.w, "avairy: %s…", what)
	}
	p.mu.Unlock()
	return func(result string, args ...any) {
		if p.off.Load() {
			return
		}
		res := fmt.Sprintf(result, args...)
		if res != "" {
			res = " — " + res
		}
		p.mu.Lock()
		defer p.mu.Unlock()
		if p.tty {
			fmt.Fprint(p.w, "\r\033[K")
		}
		fmt.Fprintf(p.w, "avairy: %s%s (%s)\n", what, res, roundDur(time.Since(t0)))
	}
}

// note prints a one-off line.
func (p *progress) note(format string, args ...any) {
	if p == nil || p.off.Load() {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	fmt.Fprintf(p.w, "avairy: "+format+"\n", args...)
}

// finish prints the total startup time and silences further output.
func (p *progress) finish(format string, args ...any) {
	if p == nil {
		return
	}
	p.note(format+" (started in %s)", append(args, roundDur(time.Since(p.start)))...)
	p.off.Store(true)
}

func roundDur(d time.Duration) string {
	if d < time.Second {
		return d.Round(time.Millisecond).String()
	}
	return d.Round(100 * time.Millisecond).String()
}

// thousands formats n with thousands separators (68196 → 68,196).
func thousands(n int) string {
	s := fmt.Sprint(n)
	if n < 0 {
		return s
	}
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}
