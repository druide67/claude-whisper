//go:build darwin

package cmd

import (
	"syscall"
	"time"
)

// dirWaiter blocks until one of the watched directories changes, using kqueue —
// no dependency, no daemon, one file descriptor per directory.
//
// Why bother, when 500 ms of polling already worked: the whole point of
// autonomous wake is the latency (measured 26/07/2026: p50 33 min waiting for a
// human prompt, versus 3.1 s woken), and the poll interval was the only
// remaining floor under it. A message arrives as a rename into the inbox
// directory (store.AtomicWrite writes a temp file then renames), which kqueue
// reports as NOTE_WRITE on the directory — verified on this platform, including
// the temp-then-rename pair.
//
// It is a HINT, never a source of truth: wait() may return early, late, or for
// an unrelated change, and the caller re-scans the inbox each time. That is why
// the fallback (a plain sleep, when no directory can be watched) is correct
// rather than degraded.
type dirWaiter struct {
	kq  int
	fds []int
}

func newDirWaiter(dirs []string) *dirWaiter {
	kq, err := syscall.Kqueue()
	if err != nil {
		return &dirWaiter{kq: -1}
	}
	w := &dirWaiter{kq: kq}
	for _, dir := range dirs {
		// O_EVTONLY opens for events only: it does not keep the directory busy
		// and does not count as a reference for unmount.
		fd, err := syscall.Open(dir, syscall.O_EVTONLY, 0)
		if err != nil {
			continue // e.g. run/processing does not exist — nothing to watch there
		}
		var kev syscall.Kevent_t
		syscall.SetKevent(&kev, fd, syscall.EVFILT_VNODE, syscall.EV_ADD|syscall.EV_ENABLE|syscall.EV_CLEAR)
		kev.Fflags = syscall.NOTE_WRITE | syscall.NOTE_EXTEND | syscall.NOTE_RENAME | syscall.NOTE_DELETE
		if _, err := syscall.Kevent(kq, []syscall.Kevent_t{kev}, nil, nil); err != nil {
			syscall.Close(fd)
			continue
		}
		w.fds = append(w.fds, fd)
	}
	if len(w.fds) == 0 {
		syscall.Close(kq)
		return &dirWaiter{kq: -1} // nothing watchable: fall back to sleeping
	}
	return w
}

// wait blocks until a watched directory changes or max elapses, whichever comes
// first. max is a ceiling, not a period: the caller's loop must still come round
// to re-check the kill switch and the owning process, neither of which produces
// a filesystem event.
func (w *dirWaiter) wait(max time.Duration) {
	if w == nil || w.kq < 0 {
		time.Sleep(max)
		return
	}
	ts := syscall.NsecToTimespec(max.Nanoseconds())
	evs := make([]syscall.Kevent_t, len(w.fds))
	n, err := syscall.Kevent(w.kq, nil, evs, &ts)
	// EINTR (or anything else) is not worth handling here: the caller re-checks
	// everything on the next turn of its loop anyway.
	if err != nil || n <= 0 {
		return
	}
	// One arriving message fires TWO events (the temp file, then the rename into
	// place). Coalesce them, and make it impossible for a directory churning with
	// unrelated writes to spin this loop: 20 ms is invisible next to a wake path
	// measured in seconds.
	time.Sleep(20 * time.Millisecond)
}

func (w *dirWaiter) close() {
	if w == nil {
		return
	}
	for _, fd := range w.fds {
		syscall.Close(fd)
	}
	if w.kq >= 0 {
		syscall.Close(w.kq)
	}
}
