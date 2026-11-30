package codearts

import "wb2api/internal/jsonx"

// CodeArts expects replayed function arguments to be a JSON string. Some
// clients send the decoded object instead. Copy only the paths we rewrite so
// another attempt can still use the original request.
func normalizeToolArguments(out *jsonx.Obj) error {
	messages, _ := out.Arr("messages")
	var changedMessages []any
	for i, message := range messages {
		if role, _ := objStr(message, "role"); role != "assistant" {
			continue
		}
		rawCalls, _ := objGet(message, "tool_calls")
		calls, _ := rawCalls.([]any)
		var changedCalls []any
		for j, call := range calls {
			function, _ := objGet(call, "function")
			arguments, _ := objGet(function, "arguments")
			obj, ok := arguments.(*jsonx.Obj)
			if !ok || obj == nil {
				continue
			}
			encoded, err := jsonx.Marshal(obj)
			if err != nil {
				return err
			}
			if changedCalls == nil {
				changedCalls = append([]any(nil), calls...)
			}
			next := cloneWithFunction(call)
			nextFunction, _ := objGet(next, "function")
			objSet(nextFunction, "arguments", string(encoded))
			changedCalls[j] = next
		}
		if changedCalls != nil {
			if changedMessages == nil {
				changedMessages = append([]any(nil), messages...)
			}
			next := cloneChatObject(message)
			objSet(next, "tool_calls", changedCalls)
			changedMessages[i] = next
		}
	}
	if changedMessages != nil {
		out.Set("messages", changedMessages)
	}
	return nil
}
