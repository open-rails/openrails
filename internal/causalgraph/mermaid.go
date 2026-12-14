package causalgraph

import (
	"fmt"
	"strings"
)

// Mermaid exports a valid Mermaid flowchart TD diagram directly from the
// graph's declared nodes and explicit parent edges.
func (g *Graph) Mermaid() string {
	var b strings.Builder
	b.WriteString("flowchart TD\n")
	b.WriteString("    classDef input fill:#eef6ff,stroke:#3b82f6,color:#1e3a8a\n")
	b.WriteString("    classDef derived fill:#f5f3ff,stroke:#7c3aed,color:#4c1d95\n")

	order := g.topoOrder
	if !g.compiled {
		order = make([]int, len(g.nodes))
		for i := range g.nodes {
			order[i] = i
		}
	}

	for _, idx := range order {
		meta := &g.nodes[idx]
		id := mermaidID(meta.name)
		label := mermaidQuote(meta.name)
		if meta.kind == KindInput {
			fmt.Fprintf(&b, "    %s([%s]):::input\n", id, label)
		} else {
			fmt.Fprintf(&b, "    %s[%s]:::derived\n", id, label)
		}
	}

	for _, idx := range order {
		meta := &g.nodes[idx]
		childID := mermaidID(meta.name)
		if g.compiled {
			for _, pIdx := range meta.deps {
				fmt.Fprintf(&b, "    %s --> %s\n", mermaidID(g.nodes[pIdx].name), childID)
			}
		} else {
			for _, dep := range meta.depRefs {
				if dep != nil {
					fmt.Fprintf(&b, "    %s --> %s\n", mermaidID(dep.Name()), childID)
				}
			}
		}
	}

	return strings.TrimRight(b.String(), "\n")
}

func mermaidID(name string) string {
	var b strings.Builder
	for _, r := range name {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	if b.Len() == 0 {
		return "node"
	}
	return b.String()
}

func mermaidQuote(label string) string {
	escaped := strings.ReplaceAll(label, `"`, `'`)
	return `"` + escaped + `"`
}
