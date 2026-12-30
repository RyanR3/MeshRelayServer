package main

import (
	"log"
	"os"
	"runtime"
	"time"
)

// lock_watchdog.go: ends the process when the server's main lock cannot be
// taken any more. Without that lock no phone, gateway or console is served,
// and nothing but a restart helps; the process stays up and looks healthy.
// The log gets every goroutine's stack (function names and addresses, no
// values), then the exit code makes the service manager start the server
// again (Restart= in ptt-server.service, restart: in docker-compose.yml).
//
// The lock is held for well under a second in normal work, and never across
// a write to a phone, a browser or another server. The limit counts ticks
// seen, not time, so a paused or suspended machine does not add up to it.
const (
	lockWatchTick  = 5 * time.Second
	lockWatchTicks = 18 // 90 s
)

func (s *Server) startLockWatchdog() {
	go lockWatch(s.shutdown, lockWatchTick, lockWatchTicks, func() {
		s.mu.Lock()
		//lint:ignore SA2001 only whether it can be taken matters
		s.mu.Unlock()
	}, lockWatchExit)
}

// lockWatch runs probe again and again, one tick apart, and calls stuck once
// when one run has not come back for ticks ticks in a row.
func lockWatch(stop <-chan struct{}, tick time.Duration, ticks int, probe, stuck func()) {
	t := time.NewTicker(tick)
	defer t.Stop()
	for {
		done := make(chan struct{})
		go func() {
			defer close(done)
			probe()
		}()
		for n := 0; done != nil; {
			select {
			case <-stop:
				return
			case <-done:
				done = nil
			case <-t.C:
				if n++; n >= ticks {
					stuck()
					return
				}
			}
		}
		select {
		case <-stop:
			return
		case <-t.C:
		}
	}
}

func lockWatchExit() {
	// Whatever becomes of the log, the process ends.
	time.AfterFunc(10*time.Second, func() { os.Exit(3) })
	log.Printf("FATAL: the server has been locked up for %v and serves nobody: ending so that it is started again. Please report this with the stacks below.",
		lockWatchTick*lockWatchTicks)
	os.Stderr.Write(allStacks()) // not through log, which makes it one line
	os.Exit(3)
}

// allStacks: every goroutine's stack, up to 4 MB.
func allStacks() []byte {
	buf := make([]byte, 4<<20)
	return buf[:runtime.Stack(buf, true)]
}
