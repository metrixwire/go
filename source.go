package metrixwire

import (
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
)

var mainModule = sync.OnceValue(func() string {
	if bi, ok := debug.ReadBuildInfo(); ok && bi.Main.Path != "" && bi.Main.Path != "command-line-arguments" {
		return bi.Main.Path
	}
	return ""
})

// sourceLocation returns the "dir/file.go:line" of the first application frame
// on the stack — the first frame inside the main module — or "" when none is found.
func sourceLocation() string {
	var pcs [48]uintptr
	n := runtime.Callers(3, pcs[:])
	if n == 0 {
		return ""
	}
	mod := mainModule()
	frames := runtime.CallersFrames(pcs[:n])
	for {
		f, more := frames.Next()
		if isAppFrame(f.Function, mod) {
			return shortFile(f.File) + ":" + strconv.Itoa(f.Line)
		}
		if !more {
			return ""
		}
	}
}

func isAppFrame(fn, mod string) bool {
	if strings.HasPrefix(fn, modulePath+"/") || strings.HasPrefix(fn, modulePath+".") {
		return false
	}
	if strings.HasPrefix(fn, "main.") {
		return true
	}
	return mod != "" && (strings.HasPrefix(fn, mod+"/") || strings.HasPrefix(fn, mod+"."))
}

func shortFile(file string) string {
	parts := strings.Split(file, "/")
	if len(parts) > 2 {
		parts = parts[len(parts)-2:]
	}
	return strings.Join(parts, "/")
}
