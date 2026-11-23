package main

import (
	"io"
	"sync/atomic"
)

var chReadHook atomic.Pointer[func(stage, path string)]

func readHook(stage, path string) {
	if hook := chReadHook.Load(); hook != nil {
		(*hook)(stage, path)
	}
}

type firstChunkHook struct {
	r    io.Reader
	name string
	done bool
}

func (h *firstChunkHook) Read(p []byte) (int, error) {
	n, err := h.r.Read(p)
	if !h.done {
		h.done = true
		readHook("first chunk", h.name)
	}
	return n, err
}
