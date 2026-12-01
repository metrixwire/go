package main

import (
	"fmt"
	"strings"
)

// invocation is a parsed `go build|install|run|test` command line.
type invocation struct {
	sub     string
	args    []string // everything after the subcommand, minus what we merge
	flags   []string // run: the build flags before the package
	pkgs    []string // package patterns or .go files
	rest    []string // run: the program's arguments
	chdir   string   // -C dir
	overlay string   // a user -overlay, merged into ours
	modfile string   // a user -modfile, used as the base of ours
}

// Flags of go build/test that take a separate value. Bool flags and the
// -flag=value form need no lookahead.
var valueFlags = map[string]bool{
	"C": true, "o": true, "p": true, "asmflags": true, "buildmode": true, "compiler": true,
	"gccgoflags": true, "gcflags": true, "installsuffix": true, "ldflags": true, "mod": true,
	"modfile": true, "overlay": true, "pgo": true, "pkgdir": true, "tags": true, "toolexec": true,
	"exec": true, "coverpkg": true, "covermode": true, "coverprofile": true,
	// go test
	"run": true, "bench": true, "benchtime": true, "count": true, "cpu": true, "parallel": true,
	"timeout": true, "skip": true, "list": true, "shuffle": true, "outputdir": true,
	"cpuprofile": true, "memprofile": true, "memprofilerate": true, "blockprofile": true,
	"blockprofilerate": true, "mutexprofile": true, "mutexprofilefraction": true, "trace": true,
	"fuzz": true, "fuzztime": true, "fuzzminimizetime": true, "vet": true,
}

// flagName returns a flag's name and whether its value is inline (-tags=x).
func flagName(a string) (name string, hasValue bool) {
	a = strings.TrimLeft(a, "-")
	if i := strings.IndexByte(a, '='); i >= 0 {
		return a[:i], true
	}
	return a, false
}

func parseInvocation(sub string, args []string) (*invocation, error) {
	inv := &invocation{sub: sub}
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "-args" || a == "--args" {
			// go test: the rest belongs to the test binary.
			inv.args = append(inv.args, args[i:]...)
			break
		}
		if strings.HasPrefix(a, "-") && len(a) > 1 {
			name, inline := flagName(a)
			val := ""
			takes := valueFlags[name] && !inline
			if takes {
				if i+1 >= len(args) {
					return nil, fmt.Errorf("flag %s needs a value", a)
				}
				val = args[i+1]
			} else if inline {
				val = a[strings.IndexByte(a, '=')+1:]
			}
			switch name {
			case "C":
				if i != 0 {
					return nil, fmt.Errorf("-C must be the first flag")
				}
				inv.chdir = val
			case "overlay":
				inv.overlay = val
			case "modfile":
				inv.modfile = val
			default:
				inv.args = append(inv.args, a)
				if sub == "run" && len(inv.pkgs) == 0 {
					inv.flags = append(inv.flags, a)
				}
				if takes {
					inv.args = append(inv.args, val)
					if sub == "run" && len(inv.pkgs) == 0 {
						inv.flags = append(inv.flags, val)
					}
				}
			}
			if takes {
				i++
			}
			continue
		}
		if sub == "run" {
			// The package is one pattern or a list of .go files; what follows
			// is the program's command line.
			if strings.HasSuffix(a, ".go") {
				for i < len(args) && strings.HasSuffix(args[i], ".go") {
					inv.pkgs = append(inv.pkgs, args[i])
					i++
				}
			} else {
				inv.pkgs = append(inv.pkgs, a)
				i++
			}
			inv.rest = args[i:]
			break
		}
		inv.pkgs = append(inv.pkgs, a)
		inv.args = append(inv.args, a)
	}
	for _, p := range inv.pkgs {
		if strings.Contains(p, "@") {
			return nil, fmt.Errorf("%s is outside the current module", p)
		}
	}
	if sub == "run" && len(inv.pkgs) == 0 {
		return nil, fmt.Errorf("no package to run")
	}
	return inv, nil
}

// command rebuilds the go command line with our flags right after the
// subcommand. Without our flags it is the user's original command (minus
// -C, which was applied by changing directory).
func (inv *invocation) command(extra []string) []string {
	out := []string{inv.sub}
	if extra == nil {
		out = append(out, inv.userFlags()...)
	}
	out = append(out, extra...)
	return append(out, inv.args...)
}

// userFlags are the user's own -overlay and -modfile, which our flags replace.
func (inv *invocation) userFlags() []string {
	var out []string
	if inv.overlay != "" {
		out = append(out, "-overlay", inv.overlay)
	}
	if inv.modfile != "" {
		out = append(out, "-modfile", inv.modfile)
	}
	return out
}
