package causalgraph

import (
	"fmt"
	"slices"
	"strings"
)

// Explanation is a JSON-serializable causal proof tree rooted at a target node.
type Explanation struct {
	Node      string        `json:"node"`
	Kind      string        `json:"kind"`
	Summary   string        `json:"summary"`
	EvalCount int           `json:"eval_count"`
	Parents   []Explanation `json:"parents,omitempty"`
}

// Explain ensures node and all of its ancestors are up to date, then walks
// the declared parent edges to construct the causal proof tree.
//
// Parents are ordered deepest-first (preserving declared order on ties) so the
// primary causal spine expands once cleanly without exponential duplication on
// diamond DAGs while keeping every direct parent edge visible on every node.
func (s *Session) Explain(node NodeRef) Explanation {
	if !s.g.owns(node) {
		panic("causalgraph: Explain called with node from another graph")
	}
	idx := node.index()
	s.verify(idx)
	expanded := make(map[int]bool, len(s.g.nodes))
	return s.explainNode(idx, expanded)
}

func (s *Session) explainNode(idx int, expanded map[int]bool) Explanation {
	meta := &s.g.nodes[idx]
	sl := &s.slots[idx]

	exp := Explanation{
		Node:      meta.name,
		Kind:      string(meta.kind),
		Summary:   meta.summarize(sl.val),
		EvalCount: sl.evalCount,
	}

	if len(meta.deps) == 0 || expanded[idx] {
		return exp
	}
	expanded[idx] = true

	// Sort direct parents by descending depth, preserving declared order on ties.
	ordered := slices.Clone(meta.deps)
	slices.SortStableFunc(ordered, func(a, b int) int {
		return s.g.nodes[b].depth - s.g.nodes[a].depth
	})

	exp.Parents = make([]Explanation, 0, len(ordered))
	for _, p := range ordered {
		exp.Parents = append(exp.Parents, s.explainNode(p, expanded))
	}
	return exp
}

// Format renders the causal proof tree as a crisp indented string.
func (e Explanation) Format() string {
	var b strings.Builder
	formatExplanation(&b, e, 0)
	return strings.TrimRight(b.String(), "\n")
}

func formatExplanation(b *strings.Builder, e Explanation, depth int) {
	if depth > 0 {
		b.WriteString(strings.Repeat("  ", depth))
		b.WriteString("<- ")
	}
	fmt.Fprintf(b, "%s (%s, evals=%d): %s\n", e.Node, e.Kind, e.EvalCount, e.Summary)
	for _, p := range e.Parents {
		formatExplanation(b, p, depth+1)
	}
}
