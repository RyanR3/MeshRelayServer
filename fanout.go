// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

// Sending one packet to many addresses.
//
// A talker's frames are handled by its own source worker (ordered_dispatch.go),
// which used to seal and send every copy itself: one goroutine and one
// sendto per listener, about 1,000-1,500 low-power listeners per talker at
// most. sendMany splits a long list over a fixed pool of workers (one per
// core) and waits for them, so:
//   - a frame is sent to everyone before the talker's next frame is handled,
//     which keeps every recipient's order the same as before;
//   - the sealing (AES-GCM) and the system calls run on all cores.
//
// sendmmsg (golang.org/x/net/ipv4 WriteBatch) would save system calls on
// Linux, but needs golang.org/x/sys as a new dependency and an IPv4-only
// socket (the server listens dual-stack), so it is not used.

import (
	"log"
	"net"
	"runtime"
	"sync"
	"sync/atomic"
	"time"
)

const (
	fanoutParallelMin = 96 // shorter lists are sent by the caller itself
	fanoutChunk       = 64 // addresses per job
)

type fanoutJob struct {
	data  []byte
	addrs []*net.UDPAddr
	wg    *sync.WaitGroup
}

type fanoutPool struct {
	once sync.Once
	jobs chan fanoutJob
}

func (p *fanoutPool) start(s *Server) {
	p.once.Do(func() {
		n := runtime.NumCPU()
		if n < 2 {
			n = 2
		}
		p.jobs = make(chan fanoutJob, n*64)
		for i := 0; i < n; i++ {
			go func() {
				for j := range p.jobs {
					for _, a := range j.addrs {
						s.sendPacket(j.data, a)
					}
					j.wg.Done()
				}
			}()
		}
	})
}

// sendMany sends data to every address (sealed for each one's session, like
// sendPacket) and returns when all were sent.
func (s *Server) sendMany(data []byte, addrs []*net.UDPAddr) {
	if len(addrs) < fanoutParallelMin {
		for _, a := range addrs {
			s.sendPacket(data, a)
		}
		return
	}
	p := &s.fanout
	p.start(s)
	var wg sync.WaitGroup
	var mine [][]*net.UDPAddr
	for i := 0; i < len(addrs); i += fanoutChunk {
		end := min(i+fanoutChunk, len(addrs))
		part := addrs[i:end]
		wg.Add(1)
		select {
		case p.jobs <- fanoutJob{data, part, &wg}:
		default:
			// The pool is busy: this goroutine does it.
			mine = append(mine, part)
			wg.Done()
		}
	}
	for _, part := range mine {
		for _, a := range part {
			s.sendPacket(data, a)
		}
	}
	wg.Wait()
}

// sendErrLog: failed sends are logged at most once per sendErrEvery, with
// how many there were (a roster too long for a datagram used to log one line
// per phone per roster: millions of lines).
type sendErrLog struct {
	n    atomic.Int64
	last atomic.Int64
}

const sendErrEvery = 10 * time.Second

func (s *Server) noteSendError(addr *net.UDPAddr, err error) {
	g := &s.sendErrs
	n := g.n.Add(1)
	now := time.Now().UnixNano()
	last := g.last.Load()
	if now-last < int64(sendErrEvery) || !g.last.CompareAndSwap(last, now) {
		return
	}
	g.n.Add(-n)
	if n > 1 {
		log.Printf("Error sending packet to %s: %v (%d failed sends since the last such line)", addr, err, n)
		return
	}
	log.Printf("Error sending packet to %s: %v", addr, err)
}
