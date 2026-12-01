package main

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// applyPatches applies the patches of one package. A patch whose functions
// are not all found with the expected signature is skipped on its own.
func applyPatches(p *plan, overlay map[string]string, pk *listedPkg, pts []patch) ([]patch, error) {
	type decl struct {
		file   string
		offset int
		fd     *ast.FuncDecl
	}
	fset := token.NewFileSet()
	src := map[string][]byte{}
	decls := map[string][]decl{} // "recv.name" -> declarations
	files := append(append([]string{}, pk.GoFiles...), pk.CgoFiles...)
	for _, name := range files {
		path := filepath.Join(pk.Dir, name)
		read := path
		if o, ok := overlay[path]; ok {
			read = o
		}
		b, err := os.ReadFile(read)
		if err != nil {
			return nil, err
		}
		f, err := parser.ParseFile(fset, path, b, parser.SkipObjectResolution)
		if err != nil {
			return nil, err
		}
		src[path] = b
		for _, d := range f.Decls {
			fd, ok := d.(*ast.FuncDecl)
			if !ok || fd.Body == nil {
				continue
			}
			key := recvName(fd) + "." + fd.Name.Name
			decls[key] = append(decls[key], decl{file: path, offset: fset.Position(fd.Name.Pos()).Offset, fd: fd})
		}
	}

	edits := map[string][]int{}
	var applied []patch
	var problems []string
	for i, pt := range pts {
		var pending []decl
		ok := true
		for _, want := range pt.funcs {
			ds := decls[want.recv+"."+want.name]
			if len(ds) != 1 {
				problems = append(problems, fmt.Sprintf("%s not found", describe(want)))
				ok = false
				break
			}
			if got := signature(ds[0].fd); got != want.sig() {
				problems = append(problems, fmt.Sprintf("%s has signature %s", describe(want), got))
				ok = false
				break
			}
			pending = append(pending, ds[0])
		}
		if !ok {
			continue
		}
		for _, d := range pending {
			edits[d.file] = append(edits[d.file], d.offset)
		}
		added := filepath.Join(pk.Dir, fmt.Sprintf("zz_metrixwire_%d.go", i))
		if err := p.add(overlay, added, pt.file); err != nil {
			return nil, err
		}
		applied = append(applied, pt)
	}
	for path, offsets := range edits {
		b := append([]byte{}, src[path]...)
		sort.Sort(sort.Reverse(sort.IntSlice(offsets)))
		for _, off := range offsets {
			b = append(b[:off], append([]byte("mwOrig_"), b[off:]...)...)
		}
		if err := p.add(overlay, path, string(b)); err != nil {
			return nil, err
		}
	}
	if len(applied) == 0 {
		return nil, fmt.Errorf("%s", strings.Join(problems, "; "))
	}
	for _, pr := range problems {
		warn("%s: partly uninstrumented: %s", pk.ImportPath, pr)
	}
	return applied, nil
}

func recvName(fd *ast.FuncDecl) string {
	if fd.Recv == nil || len(fd.Recv.List) == 0 {
		return ""
	}
	t := fd.Recv.List[0].Type
	if s, ok := t.(*ast.StarExpr); ok {
		t = s.X
	}
	switch x := t.(type) {
	case *ast.IndexExpr:
		t = x.X
	case *ast.IndexListExpr:
		t = x.X
	}
	if id, ok := t.(*ast.Ident); ok {
		return id.Name
	}
	return ""
}

// signature renders a function's parameter and result types, one entry per
// value: "(string, string, Context) ()".
func signature(fd *ast.FuncDecl) string {
	return "(" + strings.Join(fieldTypes(fd.Type.Params), ", ") + ") (" + strings.Join(fieldTypes(fd.Type.Results), ", ") + ")"
}

func fieldTypes(fl *ast.FieldList) []string {
	var out []string
	if fl == nil {
		return out
	}
	for _, f := range fl.List {
		t := types.ExprString(f.Type)
		n := len(f.Names)
		if n == 0 {
			n = 1
		}
		for i := 0; i < n; i++ {
			out = append(out, t)
		}
	}
	return out
}

func (f fn) sig() string {
	return "(" + strings.Join(f.params, ", ") + ") (" + strings.Join(f.results, ", ") + ")"
}

func describe(f fn) string {
	if f.recv != "" {
		return f.recv + "." + f.name
	}
	return f.name
}
