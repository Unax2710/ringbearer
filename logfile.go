package main

import (
	"os"
	"sync"
)

const maxLogSize = 5 << 20

// rotatingFile écrit en ajout et bascule vers <fichier>.1 au-delà de 5 Mo (un seul ancien fichier gardé).
type rotatingFile struct {
	mu   sync.Mutex
	path string
	f    *os.File
	size int64
}

func newRotatingFile(path string) *rotatingFile { return &rotatingFile{path: path} }

func (r *rotatingFile) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.f != nil && r.size+int64(len(p)) > maxLogSize {
		r.f.Close()
		r.f = nil
		os.Remove(r.path + ".1")
		os.Rename(r.path, r.path+".1")
	}
	if r.f == nil {
		f, err := os.OpenFile(r.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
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
