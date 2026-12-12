// Package ports hands out host ports from the configured pool.
package ports

import (
	"errors"
	"fmt"
	"net"
	"strconv"
	"sync"
)

// ErrExhausted is returned when every port in the pool is taken.
var ErrExhausted = errors.New("no free port left in the pool")

// Pool allocates ports between Start and End inclusive.
type Pool struct {
	mu       sync.Mutex
	start    int
	end      int
	bindAddr string
	reserved map[int]bool
	// probe reports whether a port can be bound on the host. It is swapped
	// out in tests.
	probe func(addr string, port int) bool
}

// New creates a pool.
func New(start, end int, bindAddr string) *Pool {
	return &Pool{start: start, end: end, bindAddr: bindAddr, reserved: map[int]bool{}, probe: hostFree}
}

func hostFree(addr string, port int) bool {
	l, err := net.Listen("tcp", net.JoinHostPort(addr, strconv.Itoa(port)))
	if err != nil {
		return false
	}
	_ = l.Close()
	return true
}

// Size is the number of ports in the pool.
func (p *Pool) Size() int { return p.end - p.start + 1 }

// Allocate returns the lowest port that is neither in used, reserved by an
// in-flight allocation, nor bound by another process on the host.
func (p *Pool) Allocate(used map[int]bool) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for port := p.start; port <= p.end; port++ {
		if used[port] || p.reserved[port] {
			continue
		}
		if !p.probe(p.bindAddr, port) {
			continue
		}
		p.reserved[port] = true
		return port, nil
	}
	return 0, ErrExhausted
}

// Claim reserves a specific port requested by the caller.
func (p *Pool) Claim(port int, used map[int]bool) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if port < p.start || port > p.end {
		return fmt.Errorf("port %d is outside the pool %d-%d", port, p.start, p.end)
	}
	if used[port] || p.reserved[port] || !p.probe(p.bindAddr, port) {
		return fmt.Errorf("port %d is already in use", port)
	}
	p.reserved[port] = true
	return nil
}

// Release frees an in-flight reservation once the port is recorded in the
// store, or when creation failed.
func (p *Pool) Release(port int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.reserved, port)
}
