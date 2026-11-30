package main

import (
	"os"
	"sync"
)

const maxLogSize = 5 << 20

// rotatingFile appends and rolls over to <file>.1 beyond 5 MB (only one old file is kept).
type rotatingFile struct {
	mu   sync.Mutex
	path string
	f    *os.File
	size int64
	done bool // closed: a late write (event of a removed server) must not reopen the file
}

func newRotatingFile(path string) *rotatingFile { return &rotatingFile{path: path} }

func (r *rotatingFile) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.done {
		return 0, os.ErrClosed
	}
	if r.f != nil && r.size+int64(len(p)) > maxLogSize {
		r.f.Close()
		r.f = nil
		os.Remove(r.path + ".1")
		os.Rename(r.path, r.path+".1")
	}
	if r.f == nil {
		f, err := os.OpenFile(r.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			return 0, err
		}
		r.f, r.size = f, 0
		if st, err := f.Stat(); err == nil {
			r.size = st.Size()
		}
	}
	n, err := r.f.Write(p)
	r.size += int64(n)
	return n, err
}

func (r *rotatingFile) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.done = true
	if r.f == nil {
		return nil
	}
	err := r.f.Close()
	r.f = nil
	return err
}
