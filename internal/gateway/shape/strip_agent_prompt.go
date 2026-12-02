package shape

import (
	"regexp"
	"strings"
	"unicode/utf8"

	"wb2api/internal/jsonx"
)

// Tools handling modes for mode == "custom" (替换).
const (
	// ToolsKeep leaves tools[] and tool_choice completely untouched (safe default).
	ToolsKeep = "keep"
	// ToolsCompact trims bloated multi-paragraph Agent policy manuals from
	// tools[].description while preserving tool names, JSON schemas, and any
	// custom-tool Grammar sections.
	ToolsCompact = "compact"
	// ToolsStrip drops tools, tool_choice, and parallel_tool_calls completely
	// (cleanest option for pure-chat / jailbreak rules with zero tool leakage).
	ToolsStrip = "strip"
)

// AgentCleanOptions configures fine-grained Agent prompt cleanup when a
// "custom" (替换) prompt rule applies.
type AgentCleanOptions struct {
	// StripAgentUser removes known Agent-injected blocks from role="user"
	// messages (<system-reminder>, <environment_context>, DSH runtime context,
	// etc.).
	StripAgentUser bool
	// KeepProjectDocs preserves user-authored AGENTS.md / CLAUDE.md project
	// instructions when StripAgentUser is true.
	KeepProjectDocs bool
	// ToolsMode selects ToolsKeep (default), ToolsCompact, or ToolsStrip.
	ToolsMode string
}

// DefaultAgentCleanOptions returns the safe default cleanup policy for custom
// rules: strip Agent boilerplate from user messages, keep user-authored
// AGENTS.md / CLAUDE.md project instructions, and keep full tools intact.
func DefaultAgentCleanOptions() AgentCleanOptions {
	return AgentCleanOptions{
		StripAgentUser:  true,
		KeepProjectDocs: true,
		ToolsMode:       ToolsKeep,
	}
}

func (o AgentCleanOptions) normalizedToolsMode() string {
	switch strings.ToLower(strings.TrimSpace(o.ToolsMode)) {
	case ToolsCompact:
		return ToolsCompact
	case ToolsStrip:
		return ToolsStrip
	default:
		return ToolsKeep
	}
}

var (
	// Codex CLI AGENTS.md wrapper (header + <INSTRUCTIONS>...</INSTRUCTIONS>).
	codexAgentsMDRe = regexp.MustCompile(`(?is)(?:^|\n)[ \t]*# AGENTS\.md instructions for [^\n]*\n+\s*<INSTRUCTIONS>.*?</INSTRUCTIONS>`)
	// Claude Code / DSH / OpenCode system reminders (may wrap nested tags like <available_skills>).
	systemReminderRe = regexp.MustCompile(`(?is)<system-reminder\b[^>]*>.*?</system-reminder>`)

	// Other known Agent-injected harness wrappers (never user project docs).
	agentAlwaysStripPatterns = []*regexp.Regexp{
		// Codex CLI runtime environment & sandbox profile.
		regexp.MustCompile(`(?is)<environment_context\b[^>]*>.*?</environment_context>`),
		// Codex CLI permission & collaboration mode instructions.
		regexp.MustCompile(`(?is)<permissions\s+instructions\b[^>]*>.*?</permissions\s+instructions>`),
		regexp.MustCompile(`(?is)<collaboration_mode\b[^>]*>.*?</collaboration_mode>`),
		// Codex CLI / Cline / Windsurf user & skill instruction wrappers.
		regexp.MustCompile(`(?is)<user_instructions\b[^>]*>.*?</user_instructions>`),
		regexp.MustCompile(`(?is)<skills_instructions\b[^>]*>.*?</skills_instructions>`),
		// Generic harness prompt wrappers occasionally placed in user messages.
		regexp.MustCompile(`(?is)<system_instruction\b[^>]*>.*?</system_instruction>`),
		regexp.MustCompile(`(?is)<agent_instructions\b[^>]*>.*?</agent_instructions>`),
		regexp.MustCompile(`(?is)<claude_background_info\b[^>]*>.*?</claude_background_info>`),
	}

	multiBlankLinesRe   = regexp.MustCompile(`\n{3,}`)
	toolExampleBlockRe  = regexp.MustCompile(`(?is)<example\b[^>]*>.*?</example>`)
	toolReminderBlockRe = regexp.MustCompile(`(?is)<system-reminder\b[^>]*>.*?</system-reminder>`)
)

const (
	dshRuntimeContextPrefix = "Current runtime context. This snapshot supersedes earlier runtime-context snapshots."
	toolDescCompactTrigger  = 280
	toolDescMaxRunes        = 240
)

var toolDescAgentMarkers = []string{
	"system-reminder",
	"Claude Code",
	"Co-Authored-By",
	"Windows safety rules",
	"DeepSeek Harness",
	"Codex CLI",
	"<example>",
	"IMPORTANT:",
	"DO NOT use",
}

func isDSHRuntimeContext(text string) bool {
	trimmed := strings.TrimSpace(text)
	return strings.HasPrefix(trimmed, dshRuntimeContextPrefix) &&
		strings.Contains(trimmed, "Current working directory:")
}

// isProjectDocsReminder reports whether a <system-reminder> block carries
// user-authored project instructions (AGENTS.md / CLAUDE.md) as injected by
// Claude Code or DSH.
func isProjectDocsReminder(block string) bool {
	low := strings.ToLower(block)
	// A skills catalog block can mention CLAUDE.md inside a skill summary, so
	// never mistake <available_skills> for user project docs.
	if strings.Contains(low, "<available_skills>") {
		return false
	}
	if strings.Contains(low, "codebase and user instructions are shown below") {
		return true
	}
	hasDocName := strings.Contains(low, "claude.md") || strings.Contains(low, "agents.md")
	if !hasDocName {
		return false
	}
	return strings.Contains(low, "contents of ") ||
		strings.Contains(low, "instructions from:") ||
		strings.Contains(low, "project instructions")
}

func stripAgentUserText(text string, keepProjectDocs bool) (string, bool) {
	if text == "" {
		return text, false
	}
	if isDSHRuntimeContext(text) {
		return "", true
	}
	if !strings.Contains(text, "<") {
		return text, false
	}
	out := text
	if !keepProjectDocs && codexAgentsMDRe.MatchString(out) {
		out = codexAgentsMDRe.ReplaceAllString(out, "\n")
	}
	if systemReminderRe.MatchString(out) {
		out = systemReminderRe.ReplaceAllStringFunc(out, func(match string) string {
			if keepProjectDocs && isProjectDocsReminder(match) {
				return match
			}
			return "\n"
		})
	}
	for _, re := range agentAlwaysStripPatterns {
		if re.MatchString(out) {
			out = re.ReplaceAllString(out, "\n")
		}
	}
	if out == text {
		return text, false
	}
	out = strings.ReplaceAll(out, "\r\n", "\n")
	out = multiBlankLinesRe.ReplaceAllString(out, "\n\n")
	out = strings.TrimSpace(out)
	return out, true
}

// stripAgentUserMessages removes known Agent-injected instruction/context
// blocks from role="user" messages according to opt. If a user message becomes
// completely empty it is dropped, unless dropping emptied messages would leave
// the conversation with zero user messages (in which case the original
// messages are preserved).
func stripAgentUserMessages(msgs []any, opt AgentCleanOptions) []any {
	if len(msgs) == 0 || !opt.StripAgentUser {
		return msgs
	}
	origUsers := 0
	keptUsers := 0
	changedAny := false
	out := make([]any, 0, len(msgs))

	for _, m := range msgs {
		o, ok := asObj(m)
		if !ok {
			out = append(out, m)
			continue
		}
		role, _ := o.Get("role").(string)
		if role != "user" {
			out = append(out, m)
			continue
		}
		origUsers++
		content, hasContent := o.Lookup("content")
		if !hasContent {
			keptUsers++
			out = append(out, m)
			continue
		}

		switch c := content.(type) {
		case string:
			cleaned, changed := stripAgentUserText(c, opt.KeepProjectDocs)
			if !changed {
				keptUsers++
				out = append(out, m)
				continue
			}
			changedAny = true
			if cleaned == "" {
				continue // drop empty agent-only user message
			}
			cl := o.Clone()
			cl.Set("content", cleaned)
			keptUsers++
			out = append(out, cl)

		case []any:
			partsOut := make([]any, 0, len(c))
			partsChanged := false
			for _, part := range c {
				p, isPartObj := asObj(part)
				if !isPartObj || p.Get("type") != "text" {
					partsOut = append(partsOut, part)
					continue
				}
				txt, isS := p.Get("text").(string)
				if !isS {
					partsOut = append(partsOut, part)
					continue
				}
				cleaned, changed := stripAgentUserText(txt, opt.KeepProjectDocs)
				if !changed {
					partsOut = append(partsOut, part)
					continue
				}
				partsChanged = true
				if cleaned == "" {
					continue // drop empty agent-only text block
				}
				pcl := p.Clone()
				pcl.Set("text", cleaned)
				partsOut = append(partsOut, pcl)
			}
			if !partsChanged {
				keptUsers++
				out = append(out, m)
				continue
			}
			changedAny = true
			if len(partsOut) == 0 {
				continue // drop empty agent-only user message
			}
			cl := o.Clone()
			cl.Set("content", partsOut)
			keptUsers++
			out = append(out, cl)

		default:
			keptUsers++
			out = append(out, m)
		}
	}

	if !changedAny {
		return msgs
	}
	if origUsers > 0 && keptUsers == 0 {
		// Never leave the conversation without any user turn.
		return msgs
	}
	return out
}

func needsToolDescCompaction(desc string) bool {
	if desc == "" {
		return false
	}
	// Preserve custom freeform tools whose grammar lives inside description
	// (e.g., Codex apply_patch downgraded by responses.ToChat).
	if strings.Contains(desc, "\n\nGrammar:\n") {
		return false
	}
	if utf8.RuneCountInString(desc) > toolDescCompactTrigger {
		return true
	}
	if strings.Contains(desc, "\n\n") {
		return true
	}
	for _, marker := range toolDescAgentMarkers {
		if strings.Contains(desc, marker) {
			return true
		}
	}
	return false
}

func compactToolDescription(desc string) string {
	s := strings.ReplaceAll(desc, "\r\n", "\n")
	if strings.Contains(s, "<") {
		s = toolReminderBlockRe.ReplaceAllString(s, "")
		s = toolExampleBlockRe.ReplaceAllString(s, "")
	}
	chosen := ""
	for _, para := range strings.Split(s, "\n\n") {
		p := strings.TrimSpace(para)
		if p == "" {
			continue
		}
		if strings.HasPrefix(p, "#") && !strings.Contains(p, "\n") {
			continue
		}
		chosen = p
		break
	}
	if chosen == "" {
		chosen = strings.TrimSpace(s)
	}
	fields := strings.Fields(chosen)
	chosen = strings.Join(fields, " ")
	chosen = strings.TrimPrefix(chosen, "- ")
	chosen = strings.TrimSpace(chosen)

	if utf8.RuneCountInString(chosen) <= toolDescMaxRunes {
		return chosen
	}
	runes := []rune(chosen)
	head := string(runes[:toolDescMaxRunes])
	for _, sep := range []string{". ", "。", "! ", "? "} {
		search := head
		for {
			idx := strings.LastIndex(search, sep)
			if idx < 24 {
				break
			}
			// Avoid cutting right after a numbered-list prefix like "4. ".
			if sep == ". " && idx > 0 && search[idx-1] >= '0' && search[idx-1] <= '9' {
				search = search[:idx]
				continue
			}
			return strings.TrimSpace(head[:idx+len(sep)])
		}
	}
	if idx := strings.LastIndex(head, " "); idx >= 24 {
		return strings.TrimSpace(head[:idx]) + "..."
	}
	return strings.TrimSpace(head) + "..."
}

func compactAgentTools(tools []any) ([]any, bool) {
	if len(tools) == 0 {
		return tools, false
	}
	var out []any
	for i, raw := range tools {
		o, ok := asObj(raw)
		if !ok {
			continue
		}
		var updated *jsonx.Obj
		if fn, ok := asObj(o.Get("function")); ok {
			if desc, isS := fn.Get("description").(string); isS && needsToolDescCompaction(desc) {
				compacted := compactToolDescription(desc)
				if compacted != "" && compacted != desc {
					fnCopy := fn.Clone()
					fnCopy.Set("description", compacted)
					updated = o.Clone()
					updated.Set("function", fnCopy)
				}
			}
		} else if desc, isS := o.Get("description").(string); isS && needsToolDescCompaction(desc) {
			compacted := compactToolDescription(desc)
			if compacted != "" && compacted != desc {
				updated = o.Clone()
				updated.Set("description", compacted)
			}
		}
		if updated == nil {
			continue
		}
		if out == nil {
			out = make([]any, len(tools))
			copy(out, tools)
		}
		out[i] = updated
	}
	if out == nil {
		return tools, false
	}
	return out, true
}

// applyAgentToolsPolicy applies ToolsKeep / ToolsCompact / ToolsStrip to a
// cloned request body in custom mode.
func applyAgentToolsPolicy(body *jsonx.Obj, opt AgentCleanOptions) {
	if body == nil {
		return
	}
	switch opt.normalizedToolsMode() {
	case ToolsStrip:
		body.Delete("tools")
		body.Delete("tool_choice")
		body.Delete("parallel_tool_calls")
		body.Delete("functions")
		body.Delete("function_call")
	case ToolsCompact:
		if tools, ok := body.Get("tools").([]any); ok {
			if compacted, changed := compactAgentTools(tools); changed {
				body.Set("tools", compacted)
			}
		}
	default:
		// ToolsKeep: leave tools completely untouched.
	}
}
