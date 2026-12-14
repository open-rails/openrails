// Package causalgraph implements a typed, cycle-checked, memoized reactive DAG
// runtime with early-cutoff incremental recomputation, causal proof-tree
// explanations, and Mermaid diagram export.
package causalgraph

import (
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
)

var (
	// ErrCycle is returned by Compile when the declared graph contains a cycle.
	ErrCycle = errors.New("causalgraph: cycle detected")
	// ErrDuplicateNode is returned by Compile when two nodes share a name.
	ErrDuplicateNode = errors.New("causalgraph: duplicate node name")
	// ErrMissingDependency is returned by Compile when a dependency is nil or not registered.
	ErrMissingDependency = errors.New("causalgraph: missing dependency")
	// ErrAlreadyCompiled is returned when mutating a compiled graph.
	ErrAlreadyCompiled = errors.New("causalgraph: graph already compiled")
	// ErrInvalidNode is returned when a node does not belong to the target graph.
	ErrInvalidNode = errors.New("causalgraph: invalid node")
)

// NodeKind identifies whether a node is a leaf input or a derived computation.
type NodeKind string

const (
	KindInput   NodeKind = "input"
	KindDerived NodeKind = "derived"
)

// NodeRef is an untyped handle to a node registered in a Graph.
type NodeRef interface {
	Name() string
	index() int
}

// TypedNode is a typed handle implemented by both InputNode and DerivedNode
// so derived compute functions can read any declared parent via Read.
type TypedNode[T any] interface {
	NodeRef
	typedMarker(T)
}

// InputNode represents a mutable leaf input of type T in a Graph.
type InputNode[T any] struct {
	name      string
	idx       int
	g         *Graph
	eq        func(a, b T) bool
	summarize func(T) string
}

func (n *InputNode[T]) Name() string    { return n.name }
func (n *InputNode[T]) index() int      { return n.idx }
func (n *InputNode[T]) typedMarker(_ T) {}

// DerivedNode represents a pure derived computation of type T in a Graph.
type DerivedNode[T any] struct {
	name      string
	idx       int
	g         *Graph
	deps      []NodeRef
	eq        func(a, b T) bool
	summarize func(T) string
	compute   func(*ReadCtx) T
}

func (n *DerivedNode[T]) Name() string    { return n.name }
func (n *DerivedNode[T]) index() int      { return n.idx }
func (n *DerivedNode[T]) typedMarker(_ T) {}

type nodeMeta struct {
	name          string
	kind          NodeKind
	ref           NodeRef
	depRefs       []NodeRef
	deps          []int
	depSet        map[int]struct{}
	depth         int
	ancestorsTopo []int
	defaultVal    func() any
	eq            func(a, b any) bool
	summarize     func(any) string
	compute       func(*ReadCtx) any
}

// Graph holds declared input and derived nodes, explicit directed parent edges,
// and the topologically sorted evaluation schedule produced by Compile.
type Graph struct {
	nodes     []nodeMeta
	topoOrder []int
	compiled  bool
}

// NewGraph allocates an empty, uncompiled causal graph.
func NewGraph() *Graph {
	return &Graph{}
}

// AddInput declares a leaf input node of type T on g.
// A nil eq falls back to reflect.DeepEqual; a nil summarize formats with %v.
func AddInput[T any](g *Graph, name string, eq func(a, b T) bool, summarize func(T) string) *InputNode[T] {
	if g.compiled {
		panic("causalgraph: cannot add input after Compile")
	}
	if eq == nil {
		eq = func(a, b T) bool { return reflect.DeepEqual(a, b) }
	}
	if summarize == nil {
		summarize = func(v T) string { return fmt.Sprintf("%v", v) }
	}

	idx := len(g.nodes)
	node := &InputNode[T]{
		name:      name,
		idx:       idx,
		g:         g,
		eq:        eq,
		summarize: summarize,
	}
	g.nodes = append(g.nodes, nodeMeta{
		name:       name,
		kind:       KindInput,
		ref:        node,
		defaultVal: func() any { var z T; return z },
		eq:         func(a, b any) bool { return eq(cast[T](a), cast[T](b)) },
		summarize:  func(v any) string { return summarize(cast[T](v)) },
	})
	return node
}

// AddDerived declares a derived node of type T with explicit parent dependencies.
// During evaluation, compute may only read nodes declared in deps (or added via AddDep).
func AddDerived[T any](
	g *Graph,
	name string,
	deps []NodeRef,
	eq func(a, b T) bool,
	summarize func(T) string,
	compute func(*ReadCtx) T,
) *DerivedNode[T] {
	if g.compiled {
		panic("causalgraph: cannot add derived node after Compile")
	}
	if compute == nil {
		panic(fmt.Sprintf("causalgraph: derived node %q has nil compute function", name))
	}
	if eq == nil {
		eq = func(a, b T) bool { return reflect.DeepEqual(a, b) }
	}
	if summarize == nil {
		summarize = func(v T) string { return fmt.Sprintf("%v", v) }
	}

	idx := len(g.nodes)
	depsCopy := slices.Clone(deps)
	node := &DerivedNode[T]{
		name:      name,
		idx:       idx,
		g:         g,
		deps:      depsCopy,
		eq:        eq,
		summarize: summarize,
		compute:   compute,
	}
	g.nodes = append(g.nodes, nodeMeta{
		name:       name,
		kind:       KindDerived,
		ref:        node,
		depRefs:    depsCopy,
		defaultVal: func() any { var z T; return z },
		eq:         func(a, b any) bool { return eq(cast[T](a), cast[T](b)) },
		summarize:  func(v any) string { return summarize(cast[T](v)) },
		compute:    func(ctx *ReadCtx) any { return compute(ctx) },
	})
	return node
}

// AddDep adds an explicit dependency edge parent -> child prior to Compile.
func (g *Graph) AddDep(child, parent NodeRef) error {
	if g.compiled {
		return ErrAlreadyCompiled
	}
	if !g.owns(child) {
		return fmt.Errorf("%w: child node not registered", ErrInvalidNode)
	}
	idx := child.index()
	g.nodes[idx].depRefs = append(g.nodes[idx].depRefs, parent)
	return nil
}

// Compile validates unique node names and parent edges, checks for cycles via
// Kahn's topological sort, and precomputes evaluation schedules.
func (g *Graph) Compile() error {
	if g.compiled {
		return nil
	}

	n := len(g.nodes)
	seenNames := make(map[string]struct{}, n)
	for i := range g.nodes {
		name := g.nodes[i].name
		if name == "" {
			return fmt.Errorf("%w: empty node name at index %d", ErrInvalidNode, i)
		}
		if _, exists := seenNames[name]; exists {
			return fmt.Errorf("%w: %q", ErrDuplicateNode, name)
		}
		seenNames[name] = struct{}{}
	}

	children := make([][]int, n)
	inDegree := make([]int, n)

	for i := range g.nodes {
		meta := &g.nodes[i]
		if meta.kind == KindInput && len(meta.depRefs) > 0 {
			return fmt.Errorf("%w: input node %q cannot have dependencies", ErrInvalidNode, meta.name)
		}
		meta.deps = meta.deps[:0]
		meta.depSet = make(map[int]struct{}, len(meta.depRefs))
		for _, dep := range meta.depRefs {
			if !g.owns(dep) {
				depName := "<nil>"
				if dep != nil {
					depName = dep.Name()
				}
				return fmt.Errorf("%w: node %q depends on unregistered node %q", ErrMissingDependency, meta.name, depName)
			}
			pIdx := dep.index()
			if _, dup := meta.depSet[pIdx]; dup {
				continue
			}
			meta.depSet[pIdx] = struct{}{}
			meta.deps = append(meta.deps, pIdx)
			children[pIdx] = append(children[pIdx], i)
			inDegree[i]++
		}
	}

	// Kahn's topological sort seeded in registration order for determinism.
	queue := make([]int, 0, n)
	for i := range n {
		if inDegree[i] == 0 {
			queue = append(queue, i)
		}
	}

	topo := make([]int, 0, n)
	for len(queue) > 0 {
		u := queue[0]
		queue = queue[1:]
		topo = append(topo, u)
		for _, v := range children[u] {
			inDegree[v]--
			if inDegree[v] == 0 {
				queue = append(queue, v)
			}
		}
	}

	if len(topo) != n {
		var stuck []string
		for i := range n {
			if inDegree[i] > 0 {
				stuck = append(stuck, g.nodes[i].name)
			}
		}
		return fmt.Errorf("%w: nodes %s", ErrCycle, strings.Join(stuck, ", "))
	}

	// Precompute depth and topological ancestor slices for every node.
	for _, u := range topo {
		meta := &g.nodes[u]
		ancSet := make([]bool, n)
		ancSet[u] = true
		maxParentDepth := -1
		for _, p := range meta.deps {
			if g.nodes[p].depth > maxParentDepth {
				maxParentDepth = g.nodes[p].depth
			}
			for _, a := range g.nodes[p].ancestorsTopo {
				ancSet[a] = true
			}
		}
		if meta.kind == KindDerived {
			meta.depth = maxParentDepth + 1
		}
		anc := make([]int, 0, len(topo))
		for _, v := range topo {
			if ancSet[v] {
				anc = append(anc, v)
			}
		}
		meta.ancestorsTopo = anc
	}

	g.topoOrder = topo
	g.compiled = true
	return nil
}

// TopoOrder returns the compiled node names in topological evaluation order.
func (g *Graph) TopoOrder() []string {
	if !g.compiled {
		panic("causalgraph: graph not compiled")
	}
	out := make([]string, len(g.topoOrder))
	for i, idx := range g.topoOrder {
		out[i] = g.nodes[idx].name
	}
	return out
}

// NodeCount returns the total number of declared nodes in the graph.
func (g *Graph) NodeCount() int {
	return len(g.nodes)
}

func (g *Graph) owns(ref NodeRef) bool {
	if ref == nil {
		return false
	}
	idx := ref.index()
	return idx >= 0 && idx < len(g.nodes) && g.nodes[idx].ref == ref
}

type slot struct {
	val         any
	initialized bool
	changedAt   uint64
	verifiedAt  uint64
	evalCount   int
}

// Session holds memoized node values, revision timestamps, and evaluation
// counters for one live instance of a compiled Graph.
type Session struct {
	g     *Graph
	rev   uint64
	slots []slot
}

// NewSession creates an evaluation session for a compiled graph.
func (g *Graph) NewSession() *Session {
	if !g.compiled {
		panic("causalgraph: cannot create Session from uncompiled Graph")
	}
	return &Session{
		g:     g,
		rev:   1,
		slots: make([]slot, len(g.nodes)),
	}
}

// Set updates an input node's value. If the node was already initialized and
// eq(old, val) is true, the session revision is unchanged and no dependents
// are marked dirty.
func Set[T any](s *Session, node *InputNode[T], val T) {
	if node == nil || !s.g.owns(node) {
		panic("causalgraph: Set called with node from another graph")
	}
	sl := &s.slots[node.idx]
	if sl.initialized && node.eq(cast[T](sl.val), val) {
		return
	}
	s.rev++
	sl.val = val
	sl.initialized = true
	sl.changedAt = s.rev
	sl.verifiedAt = s.rev
	sl.evalCount++
}

// Get evaluates any dirty ancestors of node in topological order using
// early-cutoff memoization and returns node's current value.
func Get[T any](s *Session, node *DerivedNode[T]) T {
	if node == nil || !s.g.owns(node) {
		panic("causalgraph: Get called with node from another graph")
	}
	s.verify(node.idx)
	return cast[T](s.slots[node.idx].val)
}

// EvalCount returns how many times a node has been computed (for derived nodes)
// or updated with a changed value (for input nodes) in this session.
func (s *Session) EvalCount(node NodeRef) int {
	if !s.g.owns(node) {
		panic("causalgraph: EvalCount called with node from another graph")
	}
	return s.slots[node.index()].evalCount
}

// ReadCtx is passed to a derived node's compute function and enforces that
// every runtime read corresponds to a declared parent dependency.
type ReadCtx struct {
	s         *Session
	callerIdx int
}

// Read returns the current value of a declared parent node inside compute.
// Reading any node not declared in the caller's dependency list panics.
func Read[T any](ctx *ReadCtx, node TypedNode[T]) T {
	if ctx == nil || ctx.s == nil {
		panic("causalgraph: nil ReadCtx")
	}
	if !ctx.s.g.owns(node) {
		panic("causalgraph: Read called with node from another graph")
	}
	caller := &ctx.s.g.nodes[ctx.callerIdx]
	if _, ok := caller.depSet[node.index()]; !ok {
		panic(fmt.Sprintf("causalgraph: node %q read undeclared dependency %q", caller.name, node.Name()))
	}
	return cast[T](ctx.s.slots[node.index()].val)
}

func (s *Session) verify(targetIdx int) {
	for _, u := range s.g.nodes[targetIdx].ancestorsTopo {
		meta := &s.g.nodes[u]
		sl := &s.slots[u]

		if meta.kind == KindInput {
			if !sl.initialized {
				sl.val = meta.defaultVal()
				sl.initialized = true
				sl.changedAt = 1
			}
			sl.verifiedAt = s.rev
			continue
		}

		if sl.initialized && sl.verifiedAt == s.rev {
			continue
		}

		needsCompute := !sl.initialized
		if !needsCompute {
			for _, p := range meta.deps {
				if s.slots[p].changedAt > sl.verifiedAt {
					needsCompute = true
					break
				}
			}
		}

		if needsCompute {
			ctx := &ReadCtx{s: s, callerIdx: u}
			newVal := meta.compute(ctx)
			sl.evalCount++
			if !sl.initialized || !meta.eq(sl.val, newVal) {
				sl.val = newVal
				sl.initialized = true
				sl.changedAt = s.rev
			}
		}
		sl.verifiedAt = s.rev
	}
}

func cast[T any](v any) T {
	if v == nil {
		var zero T
		return zero
	}
	return v.(T)
}
