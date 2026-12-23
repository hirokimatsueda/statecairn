package runner

import (
	"context"
	"sync"
	"time"
)

// Log chunks are sent at this size, or after flushInterval.
const (
	chunkSize     = 32 << 10
	flushInterval = time.Second
)

// logWriter sends what is written to the phase's log in numbered chunks.
// A chunk that cannot be sent is dropped after the API refuses it; the
// phase goes on (the API keeps what it has).
type logWriter struct {
	ctx context.Context
	c   Controller

	mu     sync.Mutex
	buf    []byte
	seq    int
	stop   chan struct{}
	closed chan struct{}
	once   sync.Once
}

func newLogWriter(ctx context.Context, c Controller) *logWriter {
	w := &logWriter{ctx: context.WithoutCancel(ctx), c: c, stop: make(chan struct{}), closed: make(chan struct{})}
	go func() {
		defer close(w.closed)
		t := time.NewTicker(flushInterval)
		defer t.Stop()
		for {
			select {
			case <-w.stop:
				return
			case <-t.C:
				w.mu.Lock()
				w.flush()
				w.mu.Unlock()
			}
		}
	}()
	return w
}

func (w *logWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.buf = append(w.buf, p...)
	for len(w.buf) >= chunkSize {
		w.send(w.buf[:chunkSize])
		w.buf = w.buf[chunkSize:]
	}
	return len(p), nil
}

// flush sends what is buffered; the caller holds mu.
func (w *logWriter) flush() {
	if len(w.buf) > 0 {
		w.send(w.buf)
		w.buf = nil
	}
}

func (w *logWriter) send(chunk []byte) {
	if err := w.c.AppendLog(w.ctx, w.seq, append([]byte(nil), chunk...)); err == nil {
		w.seq++
	}
}

// Close sends the rest. The result is reported only after it, so the log
// is complete when the phase ends.
func (w *logWriter) Close() {
	w.once.Do(func() {
		close(w.stop)
		<-w.closed
		w.mu.Lock()
		defer w.mu.Unlock()
		w.flush()
	})
}
