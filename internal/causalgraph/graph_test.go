package causalgraph

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestTopologicalOrderingRegardlessOfRegistrationOrder(t *testing.T) {
	g := NewGraph()

	// Register downstream nodes before their parents, then wire edges with AddDep.
	var leaf *DerivedNode[int]
	var mid *DerivedNode[int]
	var inB *InputNode[int]
	var inA *InputNode[int]

	leaf = AddDerived(g, "leaf", nil, nil, nil, func(ctx *ReadCtx) int {
		return Read(ctx, mid) + Read(ctx, inB)
	})
	mid = AddDerived(g, "mid", nil, nil, nil, func(ctx *ReadCtx) int {
		return Read(ctx, inA) * 10
	})
	inB = AddInput[int](g, "in_b", nil, nil)
	inA = AddInput[int](g, "in_a", nil, nil)

	require.NoError(t, g.AddDep(mid, inA))
	require.NoError(t, g.AddDep(leaf, mid))
	require.NoError(t, g.AddDep(leaf, inB))
	require.NoError(t, g.Compile())

	order := g.TopoOrder()
	pos := make(map[string]int, len(order))
	for i, name := range order {
		pos[name] = i
	}
	require.Less(t, pos["in_a"], pos["mid"])
	require.Less(t, pos["mid"], pos["leaf"])
	require.Less(t, pos["in_b"], pos["leaf"])

	s := g.NewSession()
	Set(s, inA, 3)
	Set(s, inB, 7)
	require.Equal(t, 37, Get(s, leaf))
}

func TestCycleDetection(t *testing.T) {
	t.Run("two_node_cycle", func(t *testing.T) {
		g := NewGraph()
		var a, b *DerivedNode[int]
		a = AddDerived(g, "a", nil, nil, nil, func(ctx *ReadCtx) int { return Read(ctx, b) + 1 })
		b = AddDerived(g, "b", []NodeRef{a}, nil, nil, func(ctx *ReadCtx) int { return Read(ctx, a) + 1 })
		require.NoError(t, g.AddDep(a, b))

		err := g.Compile()
		require.Error(t, err)
		require.True(t, errors.Is(err, ErrCycle), "expected ErrCycle, got %v", err)
	})

	t.Run("three_node_cycle", func(t *testing.T) {
		g := NewGraph()
		var a, b, c *DerivedNode[int]
		a = AddDerived(g, "a", nil, nil, nil, func(ctx *ReadCtx) int { return Read(ctx, c) + 1 })
		b = AddDerived(g, "b", []NodeRef{a}, nil, nil, func(ctx *ReadCtx) int { return Read(ctx, a) + 1 })
		c = AddDerived(g, "c", []NodeRef{b}, nil, nil, func(ctx *ReadCtx) int { return Read(ctx, b) + 1 })
		require.NoError(t, g.AddDep(a, c))

		err := g.Compile()
		require.Error(t, err)
		require.True(t, errors.Is(err, ErrCycle), "expected ErrCycle, got %v", err)
	})

	t.Run("duplicate_node_name_rejected", func(t *testing.T) {
		g := NewGraph()
		AddInput[int](g, "dup", nil, nil)
		AddInput[int](g, "dup", nil, nil)
		err := g.Compile()
		require.Error(t, err)
		require.True(t, errors.Is(err, ErrDuplicateNode))
	})
}

func TestUndeclaredDependencyPanics(t *testing.T) {
	g := NewGraph()
	inDeclared := AddInput[int](g, "declared", nil, nil)
	inSecret := AddInput[int](g, "secret", nil, nil)

	bad := AddDerived(g, "bad", []NodeRef{inDeclared}, nil, nil, func(ctx *ReadCtx) int {
		return Read(ctx, inDeclared) + Read(ctx, inSecret)
	})
	require.NoError(t, g.Compile())

	s := g.NewSession()
	Set(s, inDeclared, 1)
	Set(s, inSecret, 2)

	require.PanicsWithValue(t, `causalgraph: node "bad" read undeclared dependency "secret"`, func() {
		_ = Get(s, bad)
	})
}

func TestEarlyCutoffMemoization(t *testing.T) {
	g := NewGraph()
	inNum := AddInput[int](g, "number", func(a, b int) bool { return a == b }, func(v int) string {
		return fmt.Sprintf("val=%d", v)
	})
	parity := AddDerived(g, "parity", []NodeRef{inNum}, func(a, b string) bool { return a == b }, nil, func(ctx *ReadCtx) string {
		if Read(ctx, inNum)%2 == 0 {
			return "even"
		}
		return "odd"
	})
	banner := AddDerived(g, "banner", []NodeRef{parity}, func(a, b string) bool { return a == b }, nil, func(ctx *ReadCtx) string {
		return "status:" + Read(ctx, parity)
	})
	require.NoError(t, g.Compile())

	s := g.NewSession()
	Set(s, inNum, 10)
	require.Equal(t, "status:even", Get(s, banner))
	require.Equal(t, 1, s.EvalCount(inNum))
	require.Equal(t, 1, s.EvalCount(parity))
	require.Equal(t, 1, s.EvalCount(banner))

	// Same input value is a no-op: nothing recomputes.
	Set(s, inNum, 10)
	require.Equal(t, "status:even", Get(s, banner))
	require.Equal(t, 1, s.EvalCount(inNum))
	require.Equal(t, 1, s.EvalCount(parity))
	require.Equal(t, 1, s.EvalCount(banner))

	// Different input value with identical parity -> parity recomputes, banner cuts off!
	Set(s, inNum, 12)
	require.Equal(t, "status:even", Get(s, banner))
	require.Equal(t, 2, s.EvalCount(inNum))
	require.Equal(t, 2, s.EvalCount(parity))
	require.Equal(t, 1, s.EvalCount(banner), "grandchild must skip recomputation on early cutoff")

	// Input value that flips parity -> both parity and banner recompute.
	Set(s, inNum, 13)
	require.Equal(t, "status:odd", Get(s, banner))
	require.Equal(t, 3, s.EvalCount(inNum))
	require.Equal(t, 3, s.EvalCount(parity))
	require.Equal(t, 2, s.EvalCount(banner))
}

func TestExplainCausalProofTree(t *testing.T) {
	g := NewGraph()
	inA := AddInput[int](g, "payments", nil, func(v int) string { return fmt.Sprintf("paid=%d", v) })
	inB := AddInput[int](g, "attempts", nil, func(v int) string { return fmt.Sprintf("declines=%d", v) })

	ledger := AddDerived(g, "cycle_ledger", []NodeRef{inA}, nil, func(v int) string {
		return fmt.Sprintf("cycles=%d", v)
	}, func(ctx *ReadCtx) int {
		return Read(ctx, inA)
	})

	state := AddDerived(g, "subscription_state", []NodeRef{ledger, inB}, nil, func(v string) string {
		return v
	}, func(ctx *ReadCtx) string {
		if Read(ctx, inB) > 0 {
			return fmt.Sprintf("past_due(cycles=%d)", Read(ctx, ledger))
		}
		return fmt.Sprintf("active(cycles=%d)", Read(ctx, ledger))
	})
	require.NoError(t, g.Compile())

	s := g.NewSession()
	Set(s, inA, 2)
	Set(s, inB, 1)

	exp := s.Explain(state)
	require.Equal(t, "subscription_state", exp.Node)
	require.Equal(t, "derived", exp.Kind)
	require.Equal(t, "past_due(cycles=2)", exp.Summary)
	require.Equal(t, 1, exp.EvalCount)
	require.Len(t, exp.Parents, 2)

	// Deepest parent (cycle_ledger) comes first, then leaf input (attempts).
	require.Equal(t, "cycle_ledger", exp.Parents[0].Node)
	require.Equal(t, "cycles=2", exp.Parents[0].Summary)
	require.Len(t, exp.Parents[0].Parents, 1)
	require.Equal(t, "payments", exp.Parents[0].Parents[0].Node)
	require.Equal(t, "paid=2", exp.Parents[0].Parents[0].Summary)

	require.Equal(t, "attempts", exp.Parents[1].Node)
	require.Equal(t, "declines=1", exp.Parents[1].Summary)

	// JSON marshaling produces clean keys.
	raw, err := json.Marshal(exp)
	require.NoError(t, err)
	require.Contains(t, string(raw), `"eval_count":1`)

	formatted := exp.Format()
	require.Contains(t, formatted, "subscription_state (derived, evals=1): past_due(cycles=2)")
	require.Contains(t, formatted, "  <- cycle_ledger (derived, evals=1): cycles=2")
	require.Contains(t, formatted, "    <- payments (input, evals=1): paid=2")
	require.Contains(t, formatted, "  <- attempts (input, evals=1): declines=1")
}

func TestMermaidExport(t *testing.T) {
	g := NewGraph()
	inA := AddInput[int](g, "facts", nil, nil)
	inB := AddInput[int](g, "now", nil, nil)
	mid := AddDerived(g, "plan_spine", []NodeRef{inA, inB}, nil, nil, func(ctx *ReadCtx) int {
		return Read(ctx, inA) + Read(ctx, inB)
	})
	out := AddDerived(g, "desired_outbox", []NodeRef{mid, inB}, nil, nil, func(ctx *ReadCtx) int {
		return Read(ctx, mid) + Read(ctx, inB)
	})
	_ = out
	require.NoError(t, g.Compile())

	m := g.Mermaid()
	require.True(t, strings.HasPrefix(m, "flowchart TD\n"))
	require.Contains(t, m, `facts(["facts"]):::input`)
	require.Contains(t, m, `now(["now"]):::input`)
	require.Contains(t, m, `plan_spine["plan_spine"]:::derived`)
	require.Contains(t, m, `desired_outbox["desired_outbox"]:::derived`)
	require.Contains(t, m, "facts --> plan_spine")
	require.Contains(t, m, "now --> plan_spine")
	require.Contains(t, m, "plan_spine --> desired_outbox")
	require.Contains(t, m, "now --> desired_outbox")
}
