package openai

import (
	"encoding/json"
	"strings"
	"unicode"
)

const (
	assistantOpen  = "<assistant_response>"
	assistantClose = "</assistant_response>"
	thinkingOpen   = "<thinking>"
	thinkingClose  = "</thinking>"
	thinkOpen      = "<think>"
	thinkClose     = "</think>"
	maxTextPrelude = 128
)

var inlineReasoningTags = [...]string{
	assistantOpen, assistantClose, thinkingOpen, thinkingClose, thinkOpen, thinkClose,
}

// codeArtsInlineReasoning separates DeepSeek's inline protocol markers from
// visible text. Only an ambiguous tag suffix or wrapper prefix is buffered.
type codeArtsInlineReasoning struct {
	pending         string
	answerStarted   bool
	wrapped         bool
	thinkingDepth   int
	thinkingHasText bool
	markdown        reasoningMarkdown
}

func (p *codeArtsInlineReasoning) normalize(delta rawObj, finish bool) bool {
	raw := delta["content"]
	var original string
	if len(raw) > 0 && json.Unmarshal(raw, &original) != nil {
		return false
	}
	answer, reasoning := p.split(original, finish)
	if answer != original {
		if answer == "" {
			delete(delta, "content")
		} else {
			delta["content"], _ = json.Marshal(answer)
		}
	}
	if reasoning != "" {
		native := rawString(delta["reasoning_content"])
		if native == "" {
			native = rawString(delta["reasoning"])
		}
		delete(delta, "reasoning")
		delta["reasoning_content"], _ = json.Marshal(native + reasoning)
	}
	return answer != original || reasoning != ""
}

func (p *codeArtsInlineReasoning) split(text string, finish bool) (string, string) {
	text = p.pending + text
	p.pending = ""
	var answer, reasoning strings.Builder
	for text != "" {
		probe := text
		switch {
		case p.thinkingDepth > 0:
			i := strings.IndexByte(text, '<')
			if i < 0 {
				p.writeThinking(&reasoning, text)
				text = ""
				continue
			}
			p.writeThinking(&reasoning, text[:i])
			probe, text = text[i:], text[i:]
		case !p.answerStarted:
			probe = strings.TrimLeftFunc(text, unicode.IsSpace)
		default:
			n := p.markdown.beforeTag(text)
			answer.WriteString(text[:n])
			probe, text = text[n:], text[n:]
			if probe == "" {
				continue
			}
		}

		tag, size, partial := inlineReasoningTag(probe)
		if tag == assistantOpen && !p.wrapped && p.thinkingDepth == 0 {
			following := strings.TrimLeftFunc(probe[size:], unicode.IsSpace)
			next, _, incomplete := inlineReasoningTag(following)
			switch {
			case next != "":
			case incomplete && !finish && len(text) <= maxTextPrelude:
				p.pending = strings.Clone(text)
				return answer.String(), reasoning.String()
			case incomplete && finish:
				// An unfinished recognized envelope never becomes answer text.
			default:
				tag = ""
			}
		}
		if partial && !finish && len(text) <= maxTextPrelude {
			p.pending = strings.Clone(text)
			break
		}
		if partial && finish && unfinishedReasoningTag(probe) {
			break
		}
		switch tag {
		case thinkingOpen, thinkOpen:
			if p.thinkingDepth == 0 {
				p.thinkingHasText = false
			}
			p.thinkingDepth++
		case thinkingClose, thinkClose:
			if p.thinkingDepth > 0 {
				p.thinkingDepth--
			}
		case assistantOpen:
			p.wrapped = true
		case assistantClose:
			if p.wrapped || !p.answerStarted || p.thinkingDepth > 0 {
				p.wrapped = false
			} else {
				tag = ""
			}
		}
		if tag != "" {
			text = probe[size:]
			continue
		}
		if p.thinkingDepth > 0 {
			p.writeThinking(&reasoning, text[:1])
			text = text[1:]
			continue
		}
		if partial && p.wrapped && strings.HasPrefix(probe, "</assistant") {
			break
		}
		if !p.answerStarted {
			// A prefix of a delimiter such as "<" may be ordinary prose.
			// Let the Markdown scanner process the original leading whitespace.
			p.answerStarted = true
			continue
		}
		p.markdown.consume(text[0])
		answer.WriteByte(text[0])
		text = text[1:]
	}
	return answer.String(), reasoning.String()
}

func (p *codeArtsInlineReasoning) writeThinking(out *strings.Builder, text string) {
	if p.thinkingHasText || strings.TrimSpace(text) != "" {
		p.thinkingHasText = true
		out.WriteString(text)
	}
}

// inlineReasoningTag matches complete protocol delimiters, plus the observed
// malformed opening "<thinkingThe ..." where an English pronoun/article
// follows the missing angle bracket. Longer XML element names stay literal.
func inlineReasoningTag(text string) (tag string, size int, partial bool) {
	for _, tag := range inlineReasoningTags {
		if strings.HasPrefix(text, tag) {
			return tag, len(tag), false
		}
		partial = partial || strings.HasPrefix(tag, text)
	}
	const opening = "<thinking"
	rest, ok := strings.CutPrefix(text, opening)
	if !ok || rest == "" {
		return "", 0, partial
	}
	for _, word := range [...]string{"The", "I", "We"} {
		if strings.HasPrefix(word, rest) {
			partial = true
		}
		if suffix, ok := strings.CutPrefix(rest, word); ok && suffix != "" {
			switch suffix[0] {
			case ' ', '\t', '\r', '\n':
				return thinkingOpen, len(opening), false
			}
		}
	}
	return "", 0, partial
}

func unfinishedReasoningTag(text string) bool {
	switch text {
	case "<think", "</think", "<thinking", "</thinking", "<thinkingThe", "<thinkingI", "<thinkingWe":
		return true
	default:
		return false
	}
}

// reasoningMarkdown tracks Markdown code delimiters across SSE chunks. Tags
// inside a code span or fence, and escaped angle brackets, are literal text.
type reasoningMarkdown struct {
	marker, runMarker byte
	width, run        int
	indent            int
	fenced, atLine    bool
	escaped           bool
}

func (m *reasoningMarkdown) beforeTag(text string) int {
	for i := 0; i < len(text); i++ {
		b := text[i]
		m.endRun(b)
		if b == '<' && m.marker == 0 && !m.escaped {
			return i
		}
		m.consume(b)
	}
	return len(text)
}

func (m *reasoningMarkdown) consume(b byte) {
	codeMarker := b == '\x60' || b == '~'
	if codeMarker && (m.run > 0 || m.marker == b || (m.marker == 0 && !m.escaped && (b == '\x60' || m.indent < 4))) {
		if m.run == 0 {
			m.runMarker, m.atLine = b, m.indent < 4
		}
		m.run++
	}
	switch {
	case b == '\n' || b == '\r':
		m.indent = 0
	case b == ' ' && m.indent < 4:
		m.indent++
	default:
		m.indent = 4
	}
	m.escaped = b == '\\' && !m.escaped
}

func (m *reasoningMarkdown) endRun(next byte) {
	if m.run == 0 || next == m.runMarker {
		return
	}
	switch {
	case m.marker == 0:
		if m.runMarker == '\x60' || m.run >= 3 {
			m.marker, m.width = m.runMarker, m.run
			m.fenced = m.atLine && m.run >= 3
		}
	case m.marker == m.runMarker:
		if (!m.fenced && m.run == m.width) || (m.fenced && m.atLine && m.run >= m.width) {
			m.marker, m.width, m.fenced = 0, 0, false
		}
	}
	m.run = 0
}
