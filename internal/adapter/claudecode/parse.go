package claudecode

import (
	"bytes"
	"encoding/json"
	"strings"

	"avairy/internal/agent"
)

// rawLine is the discriminated-union envelope for a single stream-json output line.
// Field set verified against Claude Code 2.1.176 (see ADAPTERS.md).
type rawLine struct {
	Type    string `json:"type"`
	Subtype string `json:"subtype"`

	// system/init
	SessionID string `json:"session_id"`
	Model     string `json:"model"`

	// assistant / user. Deliberately undecoded here: a line type we don't handle must not fail the
	// whole line because of a field we were never going to read. Claude has shipped lines carrying a
	// STRING message (seen live: one right after a slow PreToolUse gate returned allow), and decoding
	// eagerly turned those into a bogus "unparseable stream line" error event on an otherwise fine
	// stream. decodeMessage handles the shapes for the types that actually need it.
	Message json.RawMessage `json:"message"`

	// result (turn done)
	IsError      bool      `json:"is_error"`
	Result       string    `json:"result"`
	StopReason   string    `json:"stop_reason"`
	TotalCostUSD float64   `json:"total_cost_usd"`
	Usage        *rawUsage `json:"usage"`
}

type rawMessage struct {
	Role    string    `json:"role"`
	Content blockList `json:"content"`
	Usage   *rawUsage `json:"usage"`
}

// decodeMessage decodes a line's `message`, which claude sends EITHER as the usual object OR — like
// message.content one level down (see blockList) — as a plain string. A bare string becomes a
// message of one text block. Returns (nil, nil) when the line carries no message at all.
func decodeMessage(raw json.RawMessage) (*rawMessage, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return nil, nil
	}
	if raw[0] == '"' {
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return nil, err
		}
		return &rawMessage{Content: blockList{{Type: "text", Text: s}}}, nil
	}
	var m rawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, err
	}
	return &m, nil
}

// blockList decodes message.content, which claude sends EITHER as an array of typed blocks (the
// usual assistant message) OR as a plain string (user echoes and synthetic messages — e.g. slash
// commands and /compact status). A bare string becomes a single text block, so such a line parses
// instead of being dropped with "cannot unmarshal string into []rawBlock".
type blockList []rawBlock

func (bl *blockList) UnmarshalJSON(b []byte) error {
	b = bytes.TrimSpace(b)
	if len(b) > 0 && b[0] == '"' {
		var s string
		if err := json.Unmarshal(b, &s); err != nil {
			return err
		}
		*bl = blockList{{Type: "text", Text: s}}
		return nil
	}
	var blocks []rawBlock
	if err := json.Unmarshal(b, &blocks); err != nil {
		return err
	}
	*bl = blocks
	return nil
}

type rawBlock struct {
	Type string `json:"type"`

	// text
	Text string `json:"text"`

	// thinking (extended thinking blocks; redacted_thinking carries no readable text)
	Thinking string `json:"thinking"`

	// tool_use
	ID    string          `json:"id"`
	Name  string          `json:"name"`
	Input json.RawMessage `json:"input"`

	// tool_result
	ToolUseID string          `json:"tool_use_id"`
	Content   json.RawMessage `json:"content"`
}

type rawUsage struct {
	InputTokens  int `json:"input_tokens"`
	OutputTokens int `json:"output_tokens"`
}

// parseLine maps one stream-json output line to normalized events. It also returns the
// session id when the line carries one (system/init), so the Session can record it. Lines
// that yield no events (e.g. rate_limit_event) return a nil slice.
func parseLine(line []byte) (events []agent.Event, sessionID string) {
	var r rawLine
	if err := json.Unmarshal(line, &r); err != nil {
		return []agent.Event{parseError(err, line)}, ""
	}

	switch r.Type {
	case "system":
		// init carries the session id; emit no event but surface the id.
		return nil, r.SessionID

	case "assistant":
		msg, err := decodeMessage(r.Message)
		if err != nil {
			return []agent.Event{parseError(err, line)}, ""
		}
		if msg == nil {
			return nil, ""
		}
		for _, b := range msg.Content {
			switch b.Type {
			case "text":
				events = append(events, agent.Event{Type: agent.EventText, Text: b.Text, Raw: clone(line)})
			case "thinking":
				events = append(events, agent.Event{Type: agent.EventReasoning, Text: b.Thinking, Raw: clone(line)})
			case "redacted_thinking":
				// Encrypted reasoning the model emitted but we can't read — record that it happened.
				events = append(events, agent.Event{Type: agent.EventReasoning, Text: "[redacted thinking]", Raw: clone(line)})
			case "tool_use":
				events = append(events, agent.Event{
					Type: agent.EventToolUse,
					Tool: &agent.ToolCall{ID: b.ID, Name: b.Name, Input: decodeInput(b.Input)},
					Raw:  clone(line),
				})
			}
		}
		return events, ""

	case "user":
		msg, err := decodeMessage(r.Message)
		if err != nil {
			return []agent.Event{parseError(err, line)}, ""
		}
		if msg == nil {
			return nil, ""
		}
		for _, b := range msg.Content {
			if b.Type == "tool_result" {
				events = append(events, agent.Event{
					Type: agent.EventToolResult,
					Tool: &agent.ToolCall{ID: b.ToolUseID, Result: resultText(b.Content)},
					Raw:  clone(line),
				})
			}
		}
		return events, ""

	case "result":
		ev := agent.Event{Type: agent.EventTurnDone, Raw: clone(line)}
		if r.Usage != nil {
			ev.Usage = &agent.Usage{InputTokens: r.Usage.InputTokens, OutputTokens: r.Usage.OutputTokens, CostUSD: r.TotalCostUSD}
		} else if r.TotalCostUSD != 0 {
			ev.Usage = &agent.Usage{CostUSD: r.TotalCostUSD}
		}
		if r.IsError || r.Subtype == "error" {
			return []agent.Event{{Type: agent.EventError, Text: r.Result, Raw: clone(line)}, ev}, ""
		}
		return []agent.Event{ev}, ""

	default:
		// rate_limit_event and any future/unknown types are dropped (not surfaced as events).
		return nil, ""
	}
}

// parseError reports a line we couldn't read. It embeds a bounded snippet of the line in the text
// because Raw does NOT survive the node→core hop (control.AgentEventReport ships no raw payload), so
// on a remote agent the Go type error was all we ever saw — enough to know something broke, never
// enough to know which line shape did it.
func parseError(err error, line []byte) agent.Event {
	return agent.Event{
		Type: agent.EventError,
		Text: "unparseable stream line: " + err.Error() + ": " + snippet(line),
		Raw:  clone(line),
	}
}

// snippet renders a line for an error message: single-line and length-capped, so a huge assistant
// message or an embedded file body can't flood the transcript.
func snippet(line []byte) string {
	const max = 300
	s := strings.Join(strings.Fields(string(line)), " ")
	if len(s) > max {
		s = s[:max] + "…"
	}
	return s
}

func decodeInput(b json.RawMessage) map[string]any {
	if len(b) == 0 {
		return nil
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		return nil
	}
	return m
}

func clone(b []byte) []byte {
	c := make([]byte, len(b))
	copy(c, b)
	return c
}

// resultText renders a tool_result's content as plain text: Claude sends either a JSON string or a
// list of content blocks ({"type":"text","text":…}); anything else is kept as the raw JSON.
func resultText(raw json.RawMessage) string {
	var str string
	if json.Unmarshal(raw, &str) == nil {
		return str
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &blocks) == nil {
		var parts []string
		for _, b := range blocks {
			if b.Text != "" {
				parts = append(parts, b.Text)
			}
		}
		return strings.Join(parts, "\n")
	}
	return string(raw)
}
