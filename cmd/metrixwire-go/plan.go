package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
)

const sdkModule = "github.com/metrixwire/go"

// plan is the prepared instrumentation for one go command.
type plan struct {
	flags   []string // -modfile / -overlay to add
	env     []string // GOWORK when a workspace is rewritten
	tmp     string   // overlay files, removed afterwards
	cache   string   // per-project cache directory
	patched []string
}

func (p *plan) cleanup() {
	if p.tmp != "" {
		os.RemoveAll(p.tmp)
		p.tmp = ""
	}
}

type goEnv struct {
	GOMOD, GOWORK, GOROOT, GOFLAGS, GOMODCACHE string
}

type listedPkg struct {
	ImportPath string
	Name       string
	Dir        string
	GoFiles    []string
	CgoFiles   []string
	Standard   bool
	Module     *struct {
		Path    string
		Version string
		Dir     string
		Main    bool
	}
}

func prepare(goBin string, inv *invocation) (*plan, error) {
	var env goEnv
	out, err := goOutput(goBin, nil, "env", "-json", "GOMOD", "GOWORK", "GOROOT", "GOFLAGS", "GOMODCACHE")
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(out, &env); err != nil {
		return nil, err
	}
	if env.GOMOD == "" || env.GOMOD == os.DevNull {
		return nil, errors.New("not inside a Go module")
	}
	if strings.Contains(env.GOFLAGS, "-overlay") || strings.Contains(env.GOFLAGS, "-modfile") {
		return nil, errors.New("GOFLAGS already sets -overlay or -modfile")
	}

	p := &plan{}
	if p.tmp, err = os.MkdirTemp("", "metrixwire-go-"); err != nil {
		return nil, err
	}
	ok := false
	defer func() {
		if !ok {
			p.cleanup()
		}
	}()

	modDir := filepath.Dir(env.GOMOD)
	baseMod := env.GOMOD
	if inv.modfile != "" {
		baseMod = absFrom(modDir, inv.modfile)
	}
	sum := sha256.Sum256([]byte(baseMod + "\x00" + sdkSource()))
	cacheRoot, err := os.UserCacheDir()
	if err != nil {
		cacheRoot = os.TempDir()
	}
	p.cache = filepath.Join(cacheRoot, "metrixwire-go", hex.EncodeToString(sum[:8]))
	if err := os.MkdirAll(p.cache, 0o755); err != nil {
		return nil, err
	}

	// 1. Make the SDK part of the build, unless the project already requires it.
	var listFlags []string
	modFile := "" // the go.mod the build reads, when not the project's own
	if inv.modfile != "" {
		modFile = baseMod
		listFlags = append(listFlags, "-modfile", baseMod)
	}
	work := env.GOWORK != "" && env.GOWORK != "off"
	if _, err := goOutput(goBin, p.env, append(append([]string{"list"}, listFlags...), "-m", sdkModule)...); err != nil {
		if work {
			if p.env, err = workspaceWithSDK(goBin, p, env.GOWORK); err != nil {
				return nil, err
			}
		} else {
			if _, err := os.Stat(filepath.Join(modDir, "vendor", "modules.txt")); err == nil {
				return nil, errors.New("the module uses vendoring: run `go get " + sdkModule + "` and `go mod vendor` once")
			}
			mod, err := moduleWithSDK(goBin, p, baseMod)
			if err != nil {
				return nil, err
			}
			modFile = mod
			listFlags = []string{"-modfile", mod}
		}
	}

	// 2. Import the SDK from the program's main package(s) (every tested
	// package for go test).
	overlay := map[string]string{}
	if inv.overlay != "" {
		if err := readOverlay(absFrom(modDir, inv.overlay), overlay); err != nil {
			return nil, err
		}
	}
	pkgs := inv.pkgs
	if len(pkgs) == 0 {
		pkgs = []string{"."}
	}
	roots, err := listPackages(goBin, p.env, listFlags, "", false, pkgs)
	if err != nil {
		return nil, err
	}
	n := 0
	for _, pk := range roots {
		wanted := pk.Name == "main"
		if inv.sub == "test" {
			wanted = pk.Module != nil && pk.Module.Main
		}
		if !wanted || pk.Dir == "" {
			continue
		}
		file := filepath.Join(pk.Dir, "zz_metrixwire_init.go")
		if err := p.add(overlay, file, "package "+pk.Name+"\n\nimport _ \""+sdkModule+"\"\n"); err != nil {
			return nil, err
		}
		if strings.HasSuffix(pkgs[0], ".go") {
			// Named files: the added file has to be named too, in the same form
			// (relative or absolute) as the user's files.
			named := filepath.Join(filepath.Dir(pkgs[0]), filepath.Base(file))
			inv.pkgs = append(inv.pkgs, named)
			inv.args = append(inv.args, named)
			pkgs = append(pkgs, named)
		}
		n++
	}
	if n == 0 {
		return nil, errors.New("no main package to instrument")
	}

	// 3. Patch the instrumented packages found among the dependencies.
	ovFile, err := p.writeOverlay(overlay)
	if err != nil {
		return nil, err
	}
	deps, err := listPackages(goBin, p.env, listFlags, ovFile, inv.sub == "test", pkgs)
	if err != nil {
		return nil, err
	}
	var sdkDir string
	std := map[string]bool{}
	byPath := map[string]*listedPkg{}
	for _, d := range deps {
		byPath[d.ImportPath] = d
		if d.ImportPath == sdkModule {
			sdkDir = d.Dir
		}
	}
	if sdkDir == "" {
		return nil, errors.New("the SDK package is not part of the build")
	}

	// Files in the module cache cannot be overlaid, so every module that gets
	// patched (and the SDK itself, which gets the wiring file) is replaced by a
	// pristine copy of the same version, and the copy is overlaid instead.
	needed := map[string]bool{sdkModule: true}
	for _, pt := range patches {
		if _, ok := byPath[pt.pkg]; ok {
			needed[pt.pkg] = true
		}
	}
	replaced := map[string]string{} // module path -> copy dir
	for path := range needed {
		pk := byPath[path]
		if pk == nil || pk.Standard || pk.Module == nil || pk.Module.Dir == "" || !within(env.GOMODCACHE, pk.Module.Dir) {
			continue
		}
		copyDir, ok := replaced[pk.Module.Path]
		if !ok {
			if copyDir, err = copyModule(p, pk.Module.Path, pk.Module.Version, pk.Module.Dir); err != nil {
				return nil, err
			}
			replaced[pk.Module.Path] = copyDir
		}
		rel, _ := filepath.Rel(pk.Module.Dir, pk.Dir)
		pk.Dir = filepath.Join(copyDir, rel)
		if path == sdkModule {
			sdkDir = pk.Dir
		}
	}
	if len(replaced) > 0 {
		if work {
			if p.env, err = workspaceWithReplaces(p, env.GOWORK, replaced); err != nil {
				return nil, err
			}
		} else {
			src := modFile
			if src == "" {
				src = env.GOMOD
			}
			mod, err := moduleWithReplaces(p, src, replaced)
			if err != nil {
				return nil, err
			}
			listFlags = []string{"-modfile", mod}
		}
	}
	// Patches are applied per package so several patches of one package
	// (net/http) can share files.
	order := []string{}
	group := map[string][]patch{}
	for _, pt := range patches {
		if _, ok := byPath[pt.pkg]; ok {
			if _, seen := group[pt.pkg]; !seen {
				order = append(order, pt.pkg)
			}
			group[pt.pkg] = append(group[pt.pkg], pt)
		}
	}
	for _, path := range order {
		applied, err := applyPatches(p, overlay, byPath[path], group[path])
		if err != nil {
			warn("%s left uninstrumented: %v", path, err)
			continue
		}
		for _, pt := range applied {
			if pt.std != "" {
				std[pt.std] = true
			}
			p.patched = append(p.patched, pt.pkg)
		}
	}
	if err := p.add(overlay, filepath.Join(sdkDir, "zz_metrixwire_wiring.go"), wiring(std)); err != nil {
		return nil, err
	}

	if ovFile, err = p.writeOverlay(overlay); err != nil {
		return nil, err
	}
	p.flags = append(listFlags, "-overlay", ovFile)
	ok = true
	return p, nil
}

// moduleWithSDK writes a copy of go.mod that also requires the SDK (cached
// per project until go.mod or go.sum change) and returns its path.
func moduleWithSDK(goBin string, p *plan, baseMod string) (string, error) {
	modSrc, err := os.ReadFile(baseMod)
	if err != nil {
		return "", err
	}
	sumSrc, _ := os.ReadFile(strings.TrimSuffix(baseMod, ".mod") + ".sum")
	h := sha256.Sum256(append(append(append([]byte{}, modSrc...), 0), sumSrc...))
	dir := filepath.Join(p.cache, "mod-"+hex.EncodeToString(h[:8]))
	mod := filepath.Join(dir, "go.mod")
	if _, err := os.Stat(mod); err == nil {
		return mod, nil
	}
	tmpDir, err := os.MkdirTemp(p.cache, "mod-*.tmp")
	if err != nil {
		return "", err
	}
	src := sdkSource()
	var extra string
	if local := localSDK(); local != "" {
		extra = fmt.Sprintf("\nrequire %s v0.0.0\n\nreplace %s => %s\n", sdkModule, sdkModule, local)
	}
	if err := os.WriteFile(filepath.Join(tmpDir, "go.mod"), append(append([]byte{}, modSrc...), extra...), 0o644); err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(tmpDir, "go.sum"), sumSrc, 0o644); err != nil {
		return "", err
	}
	if extra == "" {
		if _, err := goOutput(goBin, nil, "get", "-modfile", filepath.Join(tmpDir, "go.mod"), src); err != nil {
			os.RemoveAll(tmpDir)
			return "", fmt.Errorf("could not add %s to the build: %v", src, err)
		}
	}
	if err := publish(tmpDir, dir); err != nil {
		return "", err
	}
	return mod, nil
}

// copyModule copies a module from the module cache (cached per version).
func copyModule(p *plan, path, version, dir string) (string, error) {
	h := sha256.Sum256([]byte(path + "@" + version + "\x00" + dir))
	dst := filepath.Join(p.cache, "..", "modules", hex.EncodeToString(h[:8]))
	if _, err := os.Stat(filepath.Join(dst, ".complete")); err == nil {
		return dst, nil
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return "", err
	}
	tmp, err := os.MkdirTemp(filepath.Dir(dst), "copy-*.tmp")
	if err != nil {
		return "", err
	}
	err = filepath.WalkDir(dir, func(src string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, src)
		target := filepath.Join(tmp, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		if !d.Type().IsRegular() {
			return nil
		}
		b, err := os.ReadFile(src)
		if err != nil {
			return err
		}
		return os.WriteFile(target, b, 0o644)
	})
	if err == nil {
		if _, statErr := os.Stat(filepath.Join(tmp, "go.mod")); statErr != nil {
			err = os.WriteFile(filepath.Join(tmp, "go.mod"), []byte("module "+path+"\n"), 0o644)
		}
	}
	if err == nil {
		err = os.WriteFile(filepath.Join(tmp, ".complete"), nil, 0o644)
	}
	if err != nil {
		os.RemoveAll(tmp)
		return "", err
	}
	if err := publish(tmp, dst); err != nil {
		return "", err
	}
	return dst, nil
}

// publish moves a finished cache entry into place. Another build may have
// published the same entry meanwhile; its copy is identical, so it is kept.
func publish(tmp, dst string) error {
	if err := os.Rename(tmp, dst); err != nil {
		os.RemoveAll(tmp)
		if _, statErr := os.Stat(dst); statErr == nil {
			return nil
		}
		return err
	}
	return nil
}

func replaceLines(replaced map[string]string) string {
	paths := make([]string, 0, len(replaced))
	for path := range replaced {
		paths = append(paths, path)
	}
	sort.Strings(paths)
	var b strings.Builder
	for _, path := range paths {
		fmt.Fprintf(&b, "\nreplace %s => %s\n", path, replaced[path])
	}
	return b.String()
}

// moduleWithReplaces writes the go.mod the build reads: src plus the
// replacements of the patched modules (and the matching go.sum).
func moduleWithReplaces(p *plan, src string, replaced map[string]string) (string, error) {
	mod, err := os.ReadFile(src)
	if err != nil {
		return "", err
	}
	sum, _ := os.ReadFile(strings.TrimSuffix(src, ".mod") + ".sum")
	dir := filepath.Join(p.tmp, "mod")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	out := filepath.Join(dir, "go.mod")
	if err := os.WriteFile(out, append(mod, replaceLines(replaced)...), 0o644); err != nil {
		return "", err
	}
	return out, os.WriteFile(filepath.Join(dir, "go.sum"), sum, 0o644)
}

// workspaceWithReplaces adds the replacements to the build's go.work.
func workspaceWithReplaces(p *plan, gowork string, replaced map[string]string) ([]string, error) {
	work := gowork
	for _, e := range p.env {
		if strings.HasPrefix(e, "GOWORK=") {
			work = strings.TrimPrefix(e, "GOWORK=")
		}
	}
	src, err := os.ReadFile(work)
	if err != nil {
		return nil, err
	}
	if work == gowork {
		base := filepath.Dir(gowork)
		var b strings.Builder
		for _, line := range strings.Split(string(src), "\n") {
			b.WriteString(absolutizeWorkLine(line, base) + "\n")
		}
		src = []byte(b.String())
	}
	out := filepath.Join(p.tmp, "build.work")
	if err := os.WriteFile(out, append(src, replaceLines(replaced)...), 0o644); err != nil {
		return nil, err
	}
	if sum, err := os.ReadFile(work + ".sum"); err == nil {
		os.WriteFile(out+".sum", sum, 0o644)
	}
	return []string{"GOWORK=" + out}, nil
}

func within(root, path string) bool {
	if root == "" {
		return false
	}
	rel, err := filepath.Rel(root, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// workspaceWithSDK writes a copy of go.work that also uses the SDK module and
// returns the GOWORK setting pointing at it.
func workspaceWithSDK(goBin string, p *plan, gowork string) ([]string, error) {
	src, err := os.ReadFile(gowork)
	if err != nil {
		return nil, err
	}
	dir := localSDK()
	if dir == "" {
		out, err := goOutput(goBin, []string{"GOWORK=off", "GOFLAGS=-mod=mod"}, "mod", "download", "-json", sdkSource())
		if err != nil {
			return nil, fmt.Errorf("could not download %s: %v", sdkSource(), err)
		}
		var dl struct{ Dir string }
		if err := json.Unmarshal(out, &dl); err != nil || dl.Dir == "" {
			return nil, fmt.Errorf("could not download %s", sdkSource())
		}
		dir = dl.Dir
	}
	// The copy lives elsewhere, so relative paths in it are made absolute.
	base := filepath.Dir(gowork)
	var b strings.Builder
	for _, line := range strings.Split(string(src), "\n") {
		b.WriteString(absolutizeWorkLine(line, base) + "\n")
	}
	fmt.Fprintf(&b, "\nuse %q\n", dir)
	work := filepath.Join(p.tmp, "go.work")
	if err := os.WriteFile(work, []byte(b.String()), 0o644); err != nil {
		return nil, err
	}
	if sum, err := os.ReadFile(gowork + ".sum"); err == nil {
		os.WriteFile(work+".sum", sum, 0o644)
	}
	return []string{"GOWORK=" + work}, nil
}

// absolutizeWorkLine rewrites a relative directory in a go.work line — a
// `use` entry or the target of a local `replace` — to an absolute one.
func absolutizeWorkLine(line, base string) string {
	isRel := func(p string) bool {
		p = strings.Trim(p, "\"")
		return p == "." || p == ".." || strings.HasPrefix(p, "./") || strings.HasPrefix(p, "../")
	}
	abs := func(p string) string { return fmt.Sprintf("%q", filepath.Join(base, strings.Trim(p, "\""))) }
	if i := strings.Index(line, "=>"); i >= 0 {
		rhs := strings.Fields(line[i+2:])
		if len(rhs) == 1 && isRel(rhs[0]) {
			return line[:i+2] + " " + abs(rhs[0])
		}
		return line
	}
	f := strings.Fields(line)
	switch {
	case len(f) == 2 && f[0] == "use" && isRel(f[1]):
		return "use " + abs(f[1])
	case len(f) == 1 && isRel(f[0]):
		return "\t" + abs(f[0])
	}
	return line
}

// localSDK is METRIXWIRE_GO_SDK, a local SDK checkout, as an absolute path.
func localSDK() string {
	dir := os.Getenv("METRIXWIRE_GO_SDK")
	if dir == "" {
		return ""
	}
	if abs, err := filepath.Abs(dir); err == nil {
		return abs
	}
	return dir
}

// sdkSource is the SDK version this tool injects: its own version when
// installed with `go install …@vX`, else a local checkout (METRIXWIRE_GO_SDK).
func sdkSource() string {
	if local := localSDK(); local != "" {
		return "local:" + local
	}
	v := toolVersion()
	if v == "(devel)" || v == "" {
		v = "latest"
	}
	return sdkModule + "@" + v
}

func listPackages(goBin string, env, flags []string, overlay string, test bool, pkgs []string) ([]*listedPkg, error) {
	args := append([]string{"list"}, flags...)
	if overlay != "" {
		args = append(args, "-overlay", overlay, "-deps")
	}
	if test {
		args = append(args, "-test")
	}
	args = append(args, "-e", "-json=ImportPath,Name,Dir,GoFiles,CgoFiles,Standard,Module")
	args = append(args, pkgs...)
	out, err := goOutput(goBin, env, args...)
	if err != nil {
		return nil, err
	}
	var res []*listedPkg
	dec := json.NewDecoder(bytes.NewReader(out))
	for {
		var pk listedPkg
		if err := dec.Decode(&pk); err == io.EOF {
			break
		} else if err != nil {
			return nil, err
		}
		res = append(res, &pk)
	}
	return res, nil
}

func goOutput(goBin string, env []string, args ...string) ([]byte, error) {
	cmd := exec.Command(goBin, args...)
	cmd.Env = append(os.Environ(), env...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return nil, fmt.Errorf("go %s: %s", args[0], firstLines(msg, 6))
	}
	return out, nil
}

// add writes content to a temporary file and maps path to it in the overlay.
func (p *plan) add(overlay map[string]string, path, content string) error {
	f, err := os.CreateTemp(p.tmp, "*-"+filepath.Base(path))
	if err != nil {
		return err
	}
	defer f.Close()
	if _, err := f.WriteString(content); err != nil {
		return err
	}
	overlay[path] = f.Name()
	return nil
}

func (p *plan) writeOverlay(overlay map[string]string) (string, error) {
	keys := make([]string, 0, len(overlay))
	for k := range overlay {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	repl := map[string]string{}
	for _, k := range keys {
		repl[k] = overlay[k]
	}
	b, err := json.Marshal(map[string]any{"Replace": repl})
	if err != nil {
		return "", err
	}
	f, err := os.CreateTemp(p.tmp, "overlay-*.json")
	if err != nil {
		return "", err
	}
	defer f.Close()
	_, err = f.Write(b)
	return f.Name(), err
}

func readOverlay(path string, into map[string]string) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var ov struct{ Replace map[string]string }
	if err := json.Unmarshal(b, &ov); err != nil {
		return fmt.Errorf("reading -overlay: %v", err)
	}
	for k, v := range ov.Replace {
		into[k] = v
	}
	return nil
}

func absFrom(dir, path string) string {
	if filepath.IsAbs(path) {
		return path
	}
	wd, err := os.Getwd()
	if err != nil {
		wd = dir
	}
	return filepath.Join(wd, path)
}

// wiring is the file added to the SDK package: it installs the standard
// library hooks that were compiled in, and tells the SDK which ones exist.
func wiring(std map[string]bool) string {
	var b strings.Builder
	b.WriteString("package metrixwire\n\n")
	imports := map[string]string{"server": "net/http", "client": "net/http", "sql": "database/sql", "exit": "os"}
	seen := map[string]bool{}
	var imps []string
	for k, imp := range imports {
		if std[k] && !seen[imp] {
			seen[imp] = true
			imps = append(imps, imp)
		}
	}
	sort.Strings(imps)
	if len(imps) > 0 {
		b.WriteString("import (\n")
		for _, imp := range imps {
			fmt.Fprintf(&b, "\t%q\n", imp)
		}
		b.WriteString(")\n\n")
	}
	b.WriteString("var _ = func() bool {\n")
	for _, k := range []string{"server", "client", "sql", "exit"} {
		if std[k] {
			fmt.Fprintf(&b, "\thooked.%s = true\n", k)
		}
	}
	b.WriteString("\treturn true\n}()\n\nfunc init() {\n\tif !enabled() {\n\t\treturn\n\t}\n")
	if std["server"] {
		b.WriteString("\thttp.MetrixWireServe = serveHTTP\n")
	}
	if std["client"] {
		b.WriteString("\thttp.MetrixWireRoundTripper = wrapRoundTripper\n")
	}
	if std["sql"] {
		b.WriteString("\tsql.MetrixWireWrapConnector = wrapConnector\n")
	}
	if std["exit"] {
		b.WriteString("\tos.MetrixWireBeforeExit = beforeExit\n")
	}
	b.WriteString("}\n")
	return b.String()
}
