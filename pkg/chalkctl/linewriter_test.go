package chalkctl

import (
	"bytes"
	"strings"
	"sync"
)

// lineWriter is a writer for concurrent use. It signals waiting when a line contains want.
type lineWriter struct {
	mu      sync.Mutex
	buf     bytes.Buffer
	want    string
	waiting chan struct{}
}

func (w *lineWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	had := strings.Contains(w.buf.String(), w.want)
	n, err := w.buf.Write(p)
	if !had && strings.Contains(w.buf.String(), w.want) {
		close(w.waiting)
	}
	return n, err
}

func (w *lineWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.String()
}
