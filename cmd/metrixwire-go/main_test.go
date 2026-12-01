package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestParseInvocation(t *testing.T) {
	cases := []struct {
		sub  string
		args []string
		pkgs []string
		rest []string
		out  []string // command with extra flag "-X"
	}{
		{"build", []string{"-o", "bin", "./cmd/app"}, []string{"./cmd/app"}, nil, []string{"build", "-X", "-o", "bin", "./cmd/app"}},
		{"build", []string{"-tags=a,b", "-race", "./..."}, []string{"./..."}, nil, []string{"build", "-X", "-tags=a,b", "-race", "./..."}},
		{"run", []string{"-race", ".", "-port", "8080"}, []string{"."}, []string{"-port", "8080"}, nil},
		{"run", []string{"main.go", "util.go", "arg"}, []string{"main.go", "util.go"}, []string{"arg"}, nil},
		{"test", []string{"./...", "-run", "TestX", "-count", "1", "-args", "-v"}, []string{"./..."}, nil,
			[]string{"test", "-X", "./...", "-run", "TestX", "-count", "1", "-args", "-v"}},
		{"build", []string{"-overlay", "o.json", "-modfile=x.mod", "."}, []string{"."}, nil, []string{"build", "-X", "."}},
	}
	for _, c := range cases {
		inv, err := parseInvocation(c.sub, c.args)
		if err != nil {
			t.Fatalf("%v: %v", c.args, err)
		}
		if !reflect.DeepEqual(inv.pkgs, c.pkgs) || (c.rest != nil && !reflect.DeepEqual(inv.rest, c.rest)) {
			t.Errorf("%v: pkgs=%v rest=%v", c.args, inv.pkgs, inv.rest)
		}
		if c.out != nil {
			if got := inv.command([]string{"-X"}); !reflect.DeepEqual(got, c.out) {
				t.Errorf("%v: command = %v", c.args, got)
			}
		}
	}
	inv, _ := parseInvocation("build", []string{"-overlay", "o.json", "-modfile=x.mod", "."})
	if inv.overlay != "o.json" || inv.modfile != "x.mod" {
		t.Errorf("user -overlay/-modfile not captured: %+v", inv)
	}
	if plain := inv.command(nil); !reflect.DeepEqual(plain, []string{"build", "-overlay", "o.json", "-modfile", "x.mod", "."}) {
		t.Errorf("plain command lost the user's flags: %v", plain)
	}
	if _, err := parseInvocation("install", []string{"example.com/x@latest"}); err == nil {
		t.Error("pkg@version is outside the module and must not be instrumented")
	}
}

// TestStdlibPatchesMatch guards the standard-library hooks against the Go
// version running the tests: every function must still exist with the
// signature the patch expects.
func TestStdlibPatchesMatch(t *testing.T) {
	out, err := exec.Command("go", "env", "GOROOT").Output()
	if err != nil {
		t.Skip(err)
	}
	goroot := strings.TrimSpace(string(out))
	p := &plan{}
	if p.tmp, err = os.MkdirTemp("", "mwtest"); err != nil {
		t.Fatal(err)
	}
	defer p.cleanup()
	byPkg := map[string][]patch{}
	for _, pt := range patches {
		if !strings.Contains(pt.pkg, ".") {
			byPkg[pt.pkg] = append(byPkg[pt.pkg], pt)
		}
	}
	for path, pts := range byPkg {
		dir := filepath.Join(goroot, "src", path)
		listed, err := exec.Command("go", "list", "-f", "{{join .GoFiles \" \"}}", path).Output()
		if err != nil {
			t.Fatal(err)
		}
		pk := &listedPkg{ImportPath: path, Dir: dir, GoFiles: strings.Fields(string(listed))}
		applied, err := applyPatches(p, map[string]string{}, pk, pts)
		if err != nil || len(applied) != len(pts) {
			t.Errorf("%s: %d/%d patches apply: %v", path, len(applied), len(pts), err)
		}
	}
}
