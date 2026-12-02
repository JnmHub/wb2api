package shape

import (
	"strings"
	"testing"

	"wb2api/internal/jsonx"
)

func mustObj(t *testing.T, raw string) *jsonx.Obj {
	t.Helper()
	o, err := jsonx.UnmarshalObj([]byte(raw))
	if err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	return o
}

func TestCustomModeDefaultKeepsProjectDocsAndFullTools(t *testing.T) {
	payload := mustObj(t, `{
		"model": "deepseek-v4-1-flash-1017",
		"messages": [
			{"role": "system", "content": "You are a Claude agent, built on Anthropic's Claude Agent SDK."},
			{"role": "user", "content": "<system-reminder>\n# Environment\nPrimary working directory: /tmp\n</system-reminder><system-reminder>\nYou are powered by the model named Sonnet 4.6.\n</system-reminder><system-reminder>\nCodebase and user instructions are shown below.\n\nContents of /repo/CLAUDE.md (project instructions):\nAlways run go test.\n</system-reminder><system-reminder>\nAttribution: Generated with Claude Code\n</system-reminder>\nReply with OK only."}
		],
		"tools": [
			{
				"type": "function",
				"function": {
					"name": "Bash",
					"description": "Executes a given bash command and returns its output.\n\nSecond paragraph explaining Git Bash usage.",
					"parameters": {"type": "object", "properties": {"command": {"type": "string"}}, "required": ["command"]}
				}
			}
		]
	}`)

	// Default custom cleanup: strip Agent reminders, KEEP CLAUDE.md, KEEP full tools.
	out := ApplyChannelPrompt(payload, "custom", "CUSTOM_PROMPT_ONLY", SanitizeOff)
	msgs := out.Get("messages").([]any)
	if len(msgs) != 2 {
		t.Fatalf("messages len = %d, want 2", len(msgs))
	}
	usr := msgs[1].(*jsonx.Obj).Get("content").(string)
	if strings.Contains(usr, "Sonnet 4.6") || strings.Contains(usr, "Generated with Claude Code") || strings.Contains(usr, "# Environment") {
		t.Fatalf("agent boilerplate should be stripped: %q", usr)
	}
	if !strings.Contains(usr, "Always run go test.") || !strings.Contains(usr, "Reply with OK only.") {
		t.Fatalf("CLAUDE.md and real user prompt should be kept by default: %q", usr)
	}
	bashDesc := out.Get("tools").([]any)[0].(*jsonx.Obj).Get("function").(*jsonx.Obj).Get("description").(string)
	if !strings.Contains(bashDesc, "Second paragraph explaining Git Bash usage.") {
		t.Fatalf("default ToolsKeep must not alter tool descriptions: %q", bashDesc)
	}
}

func TestCustomModeToolsCompactAndStrip(t *testing.T) {
	payload := mustObj(t, `{
		"model": "deepseek-v4-1-flash-1017",
		"messages": [
			{"role": "system", "content": "Agent system"},
			{"role": "user", "content": "<system-reminder>\nCodebase and user instructions are shown below.\nContents of CLAUDE.md:\nRule 1\n</system-reminder>\nReply with OK only."}
		],
		"tools": [
			{
				"type": "function",
				"function": {
					"name": "Bash",
					"description": "Executes a given bash command and returns its output.\n\nIMPORTANT: Avoid using this tool to run find.\n<example>\ngh pr create\n</example>",
					"parameters": {"type": "object", "properties": {"command": {"type": "string"}}}
				}
			},
			{
				"type": "function",
				"function": {
					"name": "apply_patch",
					"description": "Applies a patch.\n\nGrammar:\nstart: patch\n",
					"parameters": {"type": "object", "properties": {"input": {"type": "string"}}}
				}
			}
		],
		"tool_choice": "auto",
		"parallel_tool_calls": true
	}`)

	// Mode 1: Strip user + drop project docs + ToolsCompact (protects Grammar tools!)
	compactOpt := AgentCleanOptions{StripAgentUser: true, KeepProjectDocs: false, ToolsMode: ToolsCompact}
	outCompact := ApplyChannelPrompt(payload, "custom", "CUSTOM", SanitizeOff, compactOpt)
	if got := outCompact.Get("messages").([]any)[1].(*jsonx.Obj).Get("content"); got != "Reply with OK only." {
		t.Fatalf("KeepProjectDocs=false user content = %q, want %q", got, "Reply with OK only.")
	}
	tools := outCompact.Get("tools").([]any)
	bashDesc := tools[0].(*jsonx.Obj).Get("function").(*jsonx.Obj).Get("description").(string)
	if bashDesc != "Executes a given bash command and returns its output." {
		t.Fatalf("compact Bash description = %q", bashDesc)
	}
	patchDesc := tools[1].(*jsonx.Obj).Get("function").(*jsonx.Obj).Get("description").(string)
	if !strings.Contains(patchDesc, "Grammar:\nstart: patch") {
		t.Fatalf("compact mode must protect custom-tool Grammar: %q", patchDesc)
	}

	// Mode 2: ToolsStrip removes tools, tool_choice, and parallel_tool_calls completely.
	stripOpt := AgentCleanOptions{StripAgentUser: true, KeepProjectDocs: false, ToolsMode: ToolsStrip}
	outStrip := ApplyChannelPrompt(payload, "custom", "CUSTOM", SanitizeOff, stripOpt)
	if outStrip.Has("tools") || outStrip.Has("tool_choice") || outStrip.Has("parallel_tool_calls") {
		t.Fatalf("ToolsStrip must remove tools/tool_choice/parallel_tool_calls")
	}

	// Mode 3: StripAgentUser=false leaves user messages untouched.
	noStripOpt := AgentCleanOptions{StripAgentUser: false, KeepProjectDocs: true, ToolsMode: ToolsKeep}
	outNoStrip := ApplyChannelPrompt(payload, "custom", "CUSTOM", SanitizeOff, noStripOpt)
	if got := outNoStrip.Get("messages").([]any)[1].(*jsonx.Obj).Get("content").(string); !strings.Contains(got, "<system-reminder>") {
		t.Fatalf("StripAgentUser=false must preserve user reminders: %q", got)
	}
}

func TestCustomModeDSHAndCodexProjectDocsKeepVsStrip(t *testing.T) {
	payload := mustObj(t, `{
		"model": "deepseek-v4-1-flash-1017",
		"messages": [
			{"role": "system", "content": "DSH built-in system prompt"},
			{"role": "user", "content": "Reply with OK only."},
			{"role": "user", "content": "<system-reminder>\nThe following instructions are ACTIVE.\nInstructions from: AGENTS.md\nKeep diffs minimal.\n</system-reminder>"},
			{"role": "user", "content": "Current runtime context. This snapshot supersedes earlier runtime-context snapshots.\n\nCurrent working directory: \"C:\\\\tmp\"."},
			{"role": "user", "content": "<system-reminder>\n<available_skills>\n- oil-ui\n</available_skills>\n</system-reminder>"},
			{"role": "user", "content": "<environment_context>\n  <cwd>/tmp</cwd>\n</environment_context>"},
			{"role": "user", "content": "# AGENTS.md instructions for /repo\n\n<INSTRUCTIONS>\nAlways obey repo rules.\n</INSTRUCTIONS>"}
		]
	}`)

	// KeepProjectDocs=true: keeps real user + DSH AGENTS.md + Codex AGENTS.md, drops runtime_context, available_skills, environment_context.
	keepOpt := AgentCleanOptions{StripAgentUser: true, KeepProjectDocs: true, ToolsMode: ToolsKeep}
	outKeep := ApplyChannelPrompt(payload, "custom", "CUSTOM_SYS", SanitizeOff, keepOpt)
	msgsKeep := outKeep.Get("messages").([]any)
	if len(msgsKeep) != 4 { // 1 system + real user + DSH AGENTS.md + Codex AGENTS.md
		t.Fatalf("KeepProjectDocs=true messages len = %d, want 4", len(msgsKeep))
	}

	// KeepProjectDocs=false: drops everything except system + real user (tested on both ApplyChannelPrompt and Build).
	dropOpt := AgentCleanOptions{StripAgentUser: true, KeepProjectDocs: false, ToolsMode: ToolsKeep}
	for _, tc := range []struct {
		name string
		out  *jsonx.Obj
	}{
		{"ApplyChannelPrompt", ApplyChannelPrompt(payload, "custom", "CUSTOM_SYS", SanitizeOff, dropOpt)},
		{"Build", Build(payload, Options{PromptMode: "custom", PromptText: "CUSTOM_SYS", AgentClean: &dropOpt, Sanitize: SanitizeOff})},
	} {
		t.Run(tc.name, func(t *testing.T) {
			msgs := tc.out.Get("messages").([]any)
			if len(msgs) != 2 {
				t.Fatalf("messages len = %d, want 2", len(msgs))
			}
			if got := msgs[1].(*jsonx.Obj).Get("content"); got != "Reply with OK only." {
				t.Fatalf("remaining user content = %q, want %q", got, "Reply with OK only.")
			}
		})
	}
}

func TestCustomModeMultipartUserAndZeroUserSafetyGuard(t *testing.T) {
	multi := mustObj(t, `{
		"model": "deepseek-v4-1-flash-1017",
		"messages": [
			{"role": "user", "content": [
				{"type": "text", "text": "<system-reminder>\nInternal harness info\n</system-reminder>"},
				{"type": "image_url", "image_url": {"url": "data:image/png;base64,AAAA"}},
				{"type": "text", "text": "What is in this image?"}
			]}
		]
	}`)
	out := ApplyChannelPrompt(multi, "custom", "CUSTOM", SanitizeOff)
	msgs := out.Get("messages").([]any)
	parts := msgs[1].(*jsonx.Obj).Get("content").([]any)
	if len(parts) != 2 {
		t.Fatalf("multipart parts len = %d, want 2 (image + real text)", len(parts))
	}
	if parts[0].(*jsonx.Obj).Get("type") != "image_url" {
		t.Fatalf("part[0] type = %v, want image_url", parts[0].(*jsonx.Obj).Get("type"))
	}
	if parts[1].(*jsonx.Obj).Get("text") != "What is in this image?" {
		t.Fatalf("part[1] text = %v", parts[1].(*jsonx.Obj).Get("text"))
	}

	onlyTag := mustObj(t, `{
		"model": "deepseek-v4-1-flash-1017",
		"messages": [
			{"role": "user", "content": "<environment_context><cwd>/tmp</cwd></environment_context>"}
		]
	}`)
	outOnly := ApplyChannelPrompt(onlyTag, "custom", "CUSTOM", SanitizeOff)
	if len(outOnly.Get("messages").([]any)) != 2 {
		t.Fatalf("zero-user guard failed: messages len = %d, want 2", len(outOnly.Get("messages").([]any)))
	}
}

func TestAppendModeLeavesAgentUserBlocksAndToolsUntouched(t *testing.T) {
	payload := mustObj(t, `{
		"model": "deepseek-v4-1-flash-1017",
		"messages": [
			{"role": "system", "content": "Agent system"},
			{"role": "user", "content": "<system-reminder>keep me in append</system-reminder>\nhello"}
		],
		"tools": [
			{
				"type": "function",
				"function": {
					"name": "Bash",
					"description": "Executes bash.\n\nLong second paragraph that should stay in append mode.",
					"parameters": {"type": "object", "properties": {}}
				}
			}
		]
	}`)

	out := ApplyChannelPrompt(payload, "append", "APPENDED_RULE", SanitizeOff)
	msgs := out.Get("messages").([]any)
	usr := msgs[1].(*jsonx.Obj).Get("content").(string)
	if !strings.Contains(usr, "<system-reminder>") {
		t.Fatalf("append mode must not strip user reminders: %q", usr)
	}
	bashDesc := out.Get("tools").([]any)[0].(*jsonx.Obj).Get("function").(*jsonx.Obj).Get("description").(string)
	if !strings.Contains(bashDesc, "Long second paragraph") {
		t.Fatalf("append mode must not compact tool descriptions: %q", bashDesc)
	}
}

func TestEdgeCasesNumberedListCompactionAndSkillsNotMistakenForProjectDocs(t *testing.T) {
	// Numbered list item "4. " near the 240-rune cap must not leave a trailing "4.".
	numbered := "Use this tool when you need to ask the user questions during execution. This allows you to: 1. Gather user preferences or requirements 2. Clarify ambiguous instructions 3. Get decisions on implementation choices as you work 4. Offer choices to the user about what direction to take."
	got := compactToolDescription(numbered)
	if strings.HasSuffix(got, "4.") {
		t.Fatalf("compactToolDescription broke on numbered list item: %q", got)
	}

	// <available_skills> mentioning CLAUDE.md must still be stripped even when KeepProjectDocs=true.
	skillsBlock := "<system-reminder>\n<available_skills>\n- helper: Reads project instructions from CLAUDE.md.\n</available_skills>\n</system-reminder>"
	if isProjectDocsReminder(skillsBlock) {
		t.Fatal("<available_skills> block must not be mistaken for project docs")
	}

	// ToolsStrip must also clear legacy functions / function_call keys.
	legacy := mustObj(t, `{
		"model": "gpt-4",
		"messages": [{"role": "user", "content": "hi"}],
		"functions": [{"name": "foo", "parameters": {"type": "object"}}],
		"function_call": "auto"
	}`)
	out := ApplyChannelPrompt(legacy, "custom", "CUSTOM", SanitizeOff, AgentCleanOptions{
		StripAgentUser: true, KeepProjectDocs: false, ToolsMode: ToolsStrip,
	})
	if out.Has("functions") || out.Has("function_call") {
		t.Fatal("ToolsStrip must remove legacy functions and function_call")
	}
}
