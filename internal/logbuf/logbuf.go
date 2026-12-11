// Package logbuf keeps the daemon's recent log output in memory, for
// `kubectl logs` on the skiff pod: the last lines, and a stream of new ones.
package logbuf

import (
	"bytes"
	"context"
	"io"
	"sync"
)

// Buffer is an io.Writer that keeps the last Max bytes written, in whole
// lines, and hands new writes to followers.
type Buffer struct {
	Max int

	mu        sync.Mutex
	data      []byte
	followers map[chan []byte]struct{}
}

// New returns a Buffer that keeps about max bytes.
func New(max int) *Buffer { return &Buffer{Max: max, followers: map[chan []byte]struct{}{}} }

func (b *Buffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.data = append(b.data, p...)
	if over := len(b.data) - b.Max; over > 0 {
		// Drop whole lines from the front.
		cut := over
		if i := bytes.IndexByte(b.data[over:], '\n'); i >= 0 {
			cut = over + i + 1
		}
		b.data = append([]byte(nil), b.data[cut:]...)
	}
	for ch := range b.followers {
		select {
		case ch <- append([]byte(nil), p...):
		default: // a follower that can't keep up misses lines rather than blocking logging
		}
	}
	return len(p), nil
}

// Tail returns the last n lines (all of them for n < 0).
func (b *Buffer) Tail(n int) []byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	return lastLines(b.data, n)
}

// lastLines is the last n lines of d (all of it for n < 0), copied.
func lastLines(d []byte, n int) []byte {
	if n == 0 {
		return nil
	}
	if n > 0 {
		end := len(d)
		if end > 0 && d[end-1] == '\n' {
			end-- // the final newline ends the last line
		}
		start, k := 0, 0
		for i := end - 1; i >= 0; i-- {
			if d[i] == '\n' {
				if k++; k == n {
					start = i + 1
					break
				}
			}
		}
		d = d[start:]
	}
	return append([]byte(nil), d...)
}

// Open returns the last tail lines (all for tail < 0) and, with follow, the
// lines written afterwards until ctx ends or the reader is closed.
func (b *Buffer) Open(ctx context.Context, tail int, follow bool) io.ReadCloser {
	if !follow {
		return io.NopCloser(bytes.NewReader(b.Tail(tail)))
	}
	ch := make(chan []byte, 256)
	b.mu.Lock()
	start := lastLines(b.data, tail) // and the stream picks up right after
	b.followers[ch] = struct{}{}
	b.mu.Unlock()
	ctx, cancel := context.WithCancel(ctx)
	return &follower{b: b, ch: ch, cancel: cancel, ctx: ctx, pending: start}
}

type follower struct {
	b       *Buffer
	ch      chan []byte
	ctx     context.Context
	cancel  context.CancelFunc
	pending []byte
	once    sync.Once
}

func (f *follower) Read(p []byte) (int, error) {
	for len(f.pending) == 0 {
		select {
		case <-f.ctx.Done():
			return 0, io.EOF
		case d := <-f.ch:
			f.pending = d
		}
	}
	n := copy(p, f.pending)
	f.pending = f.pending[n:]
	return n, nil
}

func (f *follower) Close() error {
	f.once.Do(func() {
		f.cancel()
		f.b.mu.Lock()
		delete(f.b.followers, f.ch)
		f.b.mu.Unlock()
	})
	return nil
}
