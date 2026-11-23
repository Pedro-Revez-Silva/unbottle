package main

import "sync/atomic"

var chReadHook atomic.Pointer[func(stage, path string)]

func readHook(stage, path string) {
	if hook := chReadHook.Load(); hook != nil {
		(*hook)(stage, path)
	}
}
