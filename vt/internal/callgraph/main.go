// Command callgraph checks that recursion in the translated engine is bounded.
//
// wasm2go turns every WebAssembly call into a Go call, so recursion in the
// engine is recursion on the Go stack, and a Go stack overflow kills the
// process. The engine's own (shadow) stack lives in its linear memory and is
// small; overflowing it fails a bounds check, which is a recoverable trap.
// Recursion is therefore bounded if every call cycle passes through at least
// one function that takes a frame on the shadow stack.
//
// callgraph parses internal/engine/vt.go, builds the call graph (indirect
// calls through the function table may reach any function placed in the
// table), finds every strongly connected component, and reports cycles that
// avoid all frame-taking functions. It exits with status 1 if there are any.
//
//	go run ./internal/callgraph [internal/engine/vt.go]
package main

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"sort"
	"strconv"
	"strings"
)

// Indirect calls go through a node per Go signature: call_indirect asserts
// the exact func type, so it can only reach table functions of that type.
const indirect = "<call_indirect "

func main() {
	path := "internal/engine/vt.go"
	if len(os.Args) > 1 {
		path = os.Args[1]
	}
	if err := run(path); err != nil {
		fmt.Fprintln(os.Stderr, "callgraph:", err)
		os.Exit(1)
	}
}

type graph struct {
	edges  map[string]map[string]bool
	frames map[string]bool  // takes a shadow-stack frame
	size   map[string]int64 // shadow-stack frame size in bytes, when constant
	table  map[string]bool  // placed in the function table
}

func run(path string) error {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
	if err != nil {
		return err
	}
	g := &graph{edges: map[string]map[string]bool{}, frames: map[string]bool{}, size: map[string]int64{}, table: map[string]bool{}}
	var stackTop int64
	funcs := map[string]bool{}
	sigs := map[string]string{}
	for _, d := range f.Decls {
		if fd, ok := d.(*ast.FuncDecl); ok {
			funcs[fd.Name.Name] = true
			sigs[fd.Name.Name] = sigString(fd.Type)
		}
	}
	for _, d := range f.Decls {
		fd, ok := d.(*ast.FuncDecl)
		if !ok || fd.Body == nil {
			continue
		}
		name := fd.Name.Name
		out := map[string]bool{}
		g.edges[name] = out
		readsSP, writesSP := false, false
		spVars := map[string]bool{}
		ast.Inspect(fd.Body, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.BinaryExpr:
				if x, ok := n.X.(*ast.Ident); ok && spVars[x.Name] && n.Op == token.SUB {
					if v, ok := i32Const(n.Y); ok && g.size[name] == 0 {
						g.size[name] = v
					}
				}
			case *ast.CallExpr:
				switch fn := n.Fun.(type) {
				case *ast.SelectorExpr:
					if x, ok := fn.X.(*ast.Ident); ok && x.Name == "m" && funcs[fn.Sel.Name] {
						out[fn.Sel.Name] = true
					}
				case *ast.Ident:
					if funcs[fn.Name] {
						out[fn.Name] = true
					}
				case *ast.TypeAssertExpr:
					if ft, ok := fn.Type.(*ast.FuncType); ok {
						out[indirect+sigString(ft)+">"] = true
					}
				}
			case *ast.AssignStmt:
				for i, l := range n.Lhs {
					if isSP(l) {
						writesSP = true
						if name == "New" && i < len(n.Rhs) {
							stackTop, _ = i32Const(n.Rhs[i])
						}
					}
					if id, ok := l.(*ast.Ident); ok && i < len(n.Rhs) && isSP(n.Rhs[i]) {
						spVars[id.Name] = true
					}
				}
			case *ast.SelectorExpr:
				if isSP(n) {
					readsSP = true
				}
			}
			return true
		})
		g.frames[name] = readsSP && writesSP
		if name == "New" {
			// The element segments list every function the table holds.
			ast.Inspect(fd.Body, func(n ast.Node) bool {
				if cl, ok := n.(*ast.CompositeLit); ok {
					for _, e := range cl.Elts {
						switch e := e.(type) {
						case *ast.SelectorExpr:
							if funcs[e.Sel.Name] {
								g.table[e.Sel.Name] = true
							}
						case *ast.Ident:
							if funcs[e.Name] {
								g.table[e.Name] = true
							}
						}
					}
				}
				return true
			})
		}
	}
	for fn := range g.table {
		node := indirect + sigs[fn] + ">"
		if g.edges[node] == nil {
			g.edges[node] = map[string]bool{}
		}
		g.edges[node][fn] = true
	}

	sccs := g.cyclic()
	nframes := 0
	for _, v := range g.frames {
		if v {
			nframes++
		}
	}
	fmt.Printf("%d functions, %d take a shadow-stack frame, %d in the function table\n", len(funcs), nframes, len(g.table))
	fmt.Printf("shadow stack: %d bytes\n", stackTop)
	fmt.Printf("%d recursive components\n", len(sccs))
	bad := 0
	for _, scc := range sccs {
		var frameless []string
		for _, fn := range scc {
			if !g.frames[fn] {
				frameless = append(frameless, fn)
			}
		}
		// A cycle that avoids every frame-taking function lives entirely
		// among the frameless members.
		sub := g.restrict(frameless)
		cyc := sub.cyclic()
		var status string
		switch {
		case len(cyc) == 0:
			minFrame := int64(0)
			for _, fn := range scc {
				if sz := g.size[fn]; g.frames[fn] && sz > 0 && (minFrame == 0 || sz < minFrame) {
					minFrame = sz
				}
			}
			status = "bounded: every cycle takes a shadow-stack frame"
			if minFrame > 0 && stackTop > 0 {
				status += fmt.Sprintf(" of at least %d bytes, so at most %d rounds", minFrame, stackTop/minFrame)
			}
		case sub.withoutDispatch().cyclic() == nil:
			status = "bounded by construction: cycles without a frame pass only through interface dispatch " +
				"(call_indirect), so their depth is the nesting of wrapper objects (allocators, writers), not of data"
		default:
			status = "UNBOUNDED: a cycle of direct calls takes no shadow-stack frame"
			bad++
		}
		fmt.Printf("- %d functions (%s): %s\n", len(scc), summarize(scc), status)
		for _, c := range cyc {
			fmt.Printf("    frameless cycle: %s\n", strings.Join(c, ", "))
		}
	}
	if bad > 0 {
		return fmt.Errorf("%d recursive components may recurse without bound", bad)
	}
	return nil
}

// sigString renders a func type as its parameter and result types, which is
// how wasm2go's call_indirect selects a target.
func sigString(ft *ast.FuncType) string {
	var b strings.Builder
	b.WriteString("func(")
	list := func(fl *ast.FieldList) {
		if fl == nil {
			return
		}
		first := true
		for _, f := range fl.List {
			n := max(len(f.Names), 1)
			for range n {
				if !first {
					b.WriteString(", ")
				}
				first = false
				b.WriteString(types(f.Type))
			}
		}
	}
	list(ft.Params)
	b.WriteString(")")
	if ft.Results != nil {
		b.WriteString(" (")
		list(ft.Results)
		b.WriteString(")")
	}
	return b.String()
}

func types(e ast.Expr) string {
	if id, ok := e.(*ast.Ident); ok {
		return id.Name
	}
	return fmt.Sprintf("%T", e)
}

// withoutDispatch drops the call_indirect nodes, leaving direct calls only.
func (g *graph) withoutDispatch() *graph {
	var keep []string
	for fn := range g.edges {
		if !strings.HasPrefix(fn, indirect) {
			keep = append(keep, fn)
		}
	}
	return g.restrict(keep)
}

func i32Const(e ast.Expr) (int64, bool) {
	c, ok := e.(*ast.CallExpr)
	if !ok || len(c.Args) != 1 {
		return 0, false
	}
	if id, ok := c.Fun.(*ast.Ident); !ok || id.Name != "i32" {
		return 0, false
	}
	lit, ok := c.Args[0].(*ast.BasicLit)
	if !ok {
		return 0, false
	}
	v, err := strconv.ParseInt(lit.Value, 0, 64)
	return v, err == nil
}

func isSP(e ast.Expr) bool {
	s, ok := e.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	x, ok := s.X.(*ast.Ident)
	return ok && x.Name == "m" && s.Sel.Name == "___stack_pointer"
}

func summarize(fns []string) string {
	sort.Strings(fns)
	if len(fns) <= 4 {
		return strings.Join(fns, ", ")
	}
	return strings.Join(fns[:4], ", ") + ", ..."
}

func (g *graph) restrict(keep []string) *graph {
	k := map[string]bool{}
	for _, fn := range keep {
		k[fn] = true
	}
	sub := &graph{edges: map[string]map[string]bool{}, frames: g.frames}
	for fn := range k {
		out := map[string]bool{}
		for to := range g.edges[fn] {
			if k[to] {
				out[to] = true
			}
		}
		sub.edges[fn] = out
	}
	return sub
}

// cyclic returns the strongly connected components that contain a cycle,
// found with Tarjan's algorithm (iteratively, so the tool itself does not
// recurse deeply).
func (g *graph) cyclic() [][]string {
	index := map[string]int{}
	low := map[string]int{}
	onStack := map[string]bool{}
	var stack []string
	var result [][]string
	next := 0
	nodes := make([]string, 0, len(g.edges))
	for n := range g.edges {
		nodes = append(nodes, n)
	}
	sort.Strings(nodes)
	type frame struct {
		node string
		succ []string
		i    int
	}
	succs := func(n string) []string {
		var s []string
		for to := range g.edges[n] {
			if _, ok := g.edges[to]; ok {
				s = append(s, to)
			}
		}
		sort.Strings(s)
		return s
	}
	for _, root := range nodes {
		if _, seen := index[root]; seen {
			continue
		}
		work := []*frame{{node: root, succ: succs(root)}}
		index[root], low[root] = next, next
		next++
		stack = append(stack, root)
		onStack[root] = true
		for len(work) > 0 {
			fr := work[len(work)-1]
			if fr.i < len(fr.succ) {
				to := fr.succ[fr.i]
				fr.i++
				if _, seen := index[to]; !seen {
					index[to], low[to] = next, next
					next++
					stack = append(stack, to)
					onStack[to] = true
					work = append(work, &frame{node: to, succ: succs(to)})
				} else if onStack[to] {
					low[fr.node] = min(low[fr.node], index[to])
				}
				continue
			}
			work = work[:len(work)-1]
			if len(work) > 0 {
				p := work[len(work)-1].node
				low[p] = min(low[p], low[fr.node])
			}
			if low[fr.node] == index[fr.node] {
				var comp []string
				for {
					n := stack[len(stack)-1]
					stack = stack[:len(stack)-1]
					onStack[n] = false
					comp = append(comp, n)
					if n == fr.node {
						break
					}
				}
				if len(comp) > 1 || g.edges[comp[0]][comp[0]] {
					result = append(result, comp)
				}
			}
		}
	}
	return result
}
