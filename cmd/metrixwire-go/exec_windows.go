//go:build windows

package main

import (
	"fmt"
	"os"
	"os/exec"
)

func execProgram(bin string, args []string) int {
	cmd := exec.Command(bin, args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			return ee.ExitCode()
		}
		fmt.Fprintln(os.Stderr, "metrixwire-go:", err)
		return 1
	}
	return 0
}
