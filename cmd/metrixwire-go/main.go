// Command metrixwire-go builds Go programs with MetrixWire instrumentation.
//
// It is a drop-in for the go command: build, install, run and test are
// instrumented; every other subcommand is passed straight through.
//
//	go install github.com/metrixwire/go/cmd/metrixwire-go@latest
//	METRIXWIRE_KEY=mw_... metrixwire-go run .
//
// Nothing in the project is modified. The SDK is added to the build with a
// temporary go.mod (-modfile) and the instrumentation is compiled in with an
// overlay (-overlay) that hooks net/http, database/sql and the popular
// frameworks and drivers. If anything about that fails, the program is built
// exactly as plain go would build it, with a warning.
//
// Set METRIXWIRE_INSTRUMENT=off to run plain go.
package main

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strings"
)

func main() {
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	goBin, err := findGo()
	if err != nil {
		fmt.Fprintln(os.Stderr, "metrixwire-go:", err)
		return 2
	}
	if len(args) == 0 {
		return execGo(goBin, args, nil)
	}
	if args[0] == "-version" || args[0] == "--version" {
		fmt.Println("metrixwire-go", toolVersion())
		return 0
	}
	sub := args[0]
	switch sub {
	case "build", "install", "run", "test":
	default:
		return execGo(goBin, args, nil)
	}
	if strings.EqualFold(os.Getenv("METRIXWIRE_INSTRUMENT"), "off") {
		return execGo(goBin, args, nil)
	}

	inv, err := parseInvocation(sub, args[1:])
	if err == nil && inv.chdir != "" {
		err = os.Chdir(inv.chdir)
	}
	if err != nil {
		warn("instrumentation skipped: %v", err)
		return execGo(goBin, args, nil)
	}
	p, err := prepare(goBin, inv)
	if err != nil {
		warn("instrumentation skipped: %v", err)
		return execGo(goBin, args, nil)
	}
	defer p.cleanup()
	debugf("instrumented: %s", strings.Join(p.patched, ", "))

	switch sub {
	case "run":
		return runProgram(goBin, inv, p)
	case "test":
		return execGo(goBin, inv.command(p.flags), p.env)
	default:
		return buildWithFallback(goBin, inv.command(p.flags), inv.command(nil), p.env)
	}
}

// buildWithFallback builds instrumented; if that fails but a plain build
// succeeds, the failure was ours, so the plain result is kept with a warning.
func buildWithFallback(goBin string, instrumented, plain []string, env []string) int {
	var errBuf bytes.Buffer
	code := execGoErr(goBin, instrumented, env, &errBuf)
	if code == 0 {
		os.Stderr.Write(errBuf.Bytes())
		return 0
	}
	if code = execGoErr(goBin, plain, nil, os.Stderr); code == 0 {
		warn("instrumented build failed, built without MetrixWire instead:\n%s", firstLines(errBuf.String(), 12))
	}
	return code
}

// runProgram builds the program, then replaces this process with it, so
// signals and the exit status behave as if the program had been started
// directly. Building first means a failure can fall back without running the
// program twice.
func runProgram(goBin string, inv *invocation, p *plan) int {
	bin := filepath.Join(p.cache, "prog")
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}
	tail := append(append(append([]string{}, inv.flags...), "-o", bin), inv.pkgs...)
	plain := append(append([]string{"build"}, inv.userFlags()...), tail...)
	withFlags := append(append([]string{"build"}, p.flags...), tail...)
	if code := buildWithFallback(goBin, withFlags, plain, p.env); code != 0 {
		return code
	}
	p.cleanup()
	return execProgram(bin, inv.rest)
}

func findGo() (string, error) {
	if g := os.Getenv("METRIXWIRE_GO"); g != "" {
		return g, nil
	}
	self, _ := os.Executable()
	self, _ = filepath.EvalSymlinks(self)
	for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
		cand := filepath.Join(dir, "go")
		if fi, err := os.Stat(cand); err == nil && !fi.IsDir() && fi.Mode()&0o111 != 0 {
			if real, _ := filepath.EvalSymlinks(cand); real != self {
				return cand, nil
			}
		}
	}
	return "", fmt.Errorf("the go command was not found in PATH")
}

func execGo(goBin string, args []string, env []string) int {
	return execGoErr(goBin, args, env, os.Stderr)
}

func execGoErr(goBin string, args []string, env []string, stderr io.Writer) int {
	cmd := exec.Command(goBin, args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, stderr
	cmd.Env = append(os.Environ(), env...)
	signal.Ignore(os.Interrupt) // the child gets the terminal's signal itself
	defer signal.Reset(os.Interrupt)
	if err := cmd.Run(); err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			return ee.ExitCode()
		}
		fmt.Fprintln(os.Stderr, "metrixwire-go:", err)
		return 1
	}
	return 0
}

func toolVersion() string {
	if bi, ok := debug.ReadBuildInfo(); ok && bi.Main.Version != "" {
		return bi.Main.Version
	}
	return "(devel)"
}

func warn(format string, a ...any) {
	fmt.Fprintf(os.Stderr, "metrixwire-go: "+format+"\n", a...)
}

func debugf(format string, a ...any) {
	if os.Getenv("METRIXWIRE_GO_DEBUG") != "" {
		warn(format, a...)
	}
}

func firstLines(s string, n int) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	if len(lines) > n {
		lines = append(lines[:n], "…")
	}
	return strings.Join(lines, "\n")
}
