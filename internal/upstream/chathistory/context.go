package chathistory

import (
	"errors"
	"fmt"

	"wb2api/internal/jsonx"
)

// BudgetError contains measurements in the units identified by BudgetType.
// FixedCost includes the envelope (including ToolCost) and any token reserve.
type BudgetError struct {
	BudgetType    string `json:"budget_type"`
	Budget        int    `json:"budget_value"`
	FixedCost     int    `json:"fixed_cost"`
	ToolCost      int    `json:"tool_definition_cost"`
	ProtectedCost int    `json:"protected_message_cost"`
	Images        int    `json:"image_count"`
	RemovedTurns  int    `json:"removed_history_turns"`
}

func (e *BudgetError) Error() string {
	return fmt.Sprintf("protected messages and request envelope exceed %s budget (%d + %d > %d)", e.BudgetType, e.ProtectedCost, e.FixedCost, e.Budget)
}

type FitResult struct{ RemovedTokens, RemovedTurns int }

// FitCountedMessages fits whole prompts: tool scaffolding and message framing
// need not have additive per-message costs. Call only after a verified overage.
// If verification becomes unavailable, leave the payload intact for dispatch.
func FitCountedMessages(out *jsonx.Obj, budget, total int, count func(*jsonx.Obj) (int, bool)) (FitResult, bool, *BudgetError) {
	msgs, _ := out.Arr("messages")
	turns, crossing := historyBoundaries(msgs, nil)
	type cut struct{ boundary, turns int }
	cuts := []cut{{}}
	for i, b := range turns {
		if i > 0 && crossing[b] == 0 {
			cuts = append(cuts, cut{b, i})
		}
	}
	candidate := func(c cut) *jsonx.Obj {
		kept := make([]any, 0, len(msgs))
		for i, msg := range msgs {
			role, _ := objStr(msg, "role")
			if i >= c.boundary || role == "system" || role == "developer" {
				kept = append(kept, msg)
			}
		}
		doc := out.Clone()
		doc.Set("messages", kept)
		return doc
	}
	// Find the earliest safe cut whose actual rendered prompt fits. Keep the
	// verified candidate; never commit a cut based on the search index alone.
	var kept *jsonx.Obj
	var fit FitResult
	protected := total
	for lo, hi := 1, len(cuts)-1; lo <= hi; {
		mid := lo + (hi-lo)/2
		doc := candidate(cuts[mid])
		n, ok := count(doc)
		if !ok {
			return FitResult{}, false, nil
		}
		if mid == len(cuts)-1 {
			protected = n
		}
		if n <= budget {
			kept = doc
			fit = FitResult{RemovedTurns: cuts[mid].turns, RemovedTokens: total - n}
			hi = mid - 1
		} else {
			lo = mid + 1
		}
	}
	if kept == nil {
		return FitResult{}, true, &BudgetError{Budget: budget, ProtectedCost: protected, RemovedTurns: cuts[len(cuts)-1].turns}
	}
	out.Set("messages", kept.Get("messages"))
	return fit, true, nil
}

// FitMessages may remove complete old turns, never instructions or part of
// the current turn. On failure the original message array is left intact.
func FitMessages(out *jsonx.Obj, budget int, cost func(any) (int, error)) (FitResult, error) {
	var fit FitResult
	msgs, _ := out.Arr("messages")
	if len(msgs) == 0 {
		return fit, errors.New("at least one message is required")
	}
	sizes := make([]int, len(msgs))
	used := 0
	for i, msg := range msgs {
		n, err := cost(msg)
		if err != nil {
			return fit, err
		}
		sizes[i] = n
		used += n
	}
	if used <= budget {
		return fit, nil
	}
	turns, crossing := historyBoundaries(msgs, nil)
	cut, cursor, droppable := 0, 0, 0
	for i, boundary := range turns {
		for ; cursor < boundary; cursor++ {
			role, _ := objStr(msgs[cursor], "role")
			if role != "system" && role != "developer" {
				droppable += sizes[cursor]
			}
		}
		if crossing[boundary] == 0 {
			cut = boundary
			fit.RemovedTurns = i
			if used-droppable <= budget {
				break
			}
		}
	}
	kept := make([]any, 0, len(msgs))
	for i, msg := range msgs {
		role, _ := objStr(msg, "role")
		if i < cut && role != "system" && role != "developer" {
			used -= sizes[i]
			fit.RemovedTokens += messageTokens(msg, nil)
			continue
		}
		kept = append(kept, msg)
	}
	if used > budget {
		return fit, &BudgetError{BudgetType: "messages", Budget: budget, ProtectedCost: used, RemovedTurns: fit.RemovedTurns}
	}
	out.Set("messages", kept)
	return fit, nil
}
