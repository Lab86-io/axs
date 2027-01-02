package server

import (
	"runtime"

	"github.com/Lab86-io/access/internal/wire"
)

func (s *Server) jobLimit() int {
	if s.MaxJobs > 0 && s.MaxJobs <= DefaultMaxJobs {
		return s.MaxJobs
	}
	return DefaultMaxJobs
}

func (s *Server) capacity() wire.Capacity {
	c := wire.Capacity{
		OS: runtime.GOOS, Arch: runtime.GOARCH, CPUs: runtime.NumCPU(),
		MaxJobs: s.jobLimit(), RunningJobs: int(s.jobs.running.Load()),
	}
	measureCapacity(&c)
	return c
}
