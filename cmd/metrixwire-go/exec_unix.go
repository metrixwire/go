//go:build !windows

package main

import (
	"fmt"
	"os"
	"syscall"
)

func execProgram(bin string, args []string) int {
	err := syscall.Exec(bin, append([]string{bin}, args...), os.Environ())
	fmt.Fprintln(os.Stderr, "metrixwire-go:", err)
	return 1
}
