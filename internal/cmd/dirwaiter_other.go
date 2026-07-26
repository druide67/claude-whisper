//go:build !darwin

package cmd

import "time"

// dirWaiter is the portable fallback: plain sleeping, i.e. the watcher polls the
// inbox once per tick.
//
// kqueue is BSD-only and inotify would be a second, differently-shaped syscall
// dance to maintain (with its own descriptor limits and queue-overflow
// semantics). The gain would be a few hundred milliseconds on a path whose
// alternative is a human typing minutes later, and the risk is a subtly broken
// watcher on a platform the maintainers do not run: a wake that is up to one
// tick late is a non-event, a wake that never fires is the failure this whole
// mechanism exists to remove.
type dirWaiter struct{}

func newDirWaiter(dirs []string) *dirWaiter { return &dirWaiter{} }

func (w *dirWaiter) wait(max time.Duration) { time.Sleep(max) }

func (w *dirWaiter) close() {}
