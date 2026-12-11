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
