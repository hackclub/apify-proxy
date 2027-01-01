// Package testlog captures logs from concurrent requests and workers in tests.
package testlog

import (
	"bytes"
	"sync"
)

// Buffer lets a test read the logs while the service is still writing.
type Buffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *Buffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *Buffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}
