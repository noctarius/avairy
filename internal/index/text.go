package index

import (
	"encoding/json"
	"path/filepath"
)

// textFromAny extracts searchable text from a live record's typed Data by round-tripping it through
// JSON, so live and backfilled records index identically.
func textFromAny(data any) string {
	b, err := json.Marshal(data)
	if err != nil {
		return ""
	}
	return extractText(b)
}

// extractText pulls the human-searchable content out of a record's JSON payload: a message body,
// agent text, note/task title, or system detail. For a tool-use event (no text) it falls back to the
// tool name; for a system event, the event label. Best-effort — search, not the source of truth.
func extractText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var m map[string]any
	if json.Unmarshal(raw, &m) != nil {
		return ""
	}
	for _, k := range []string{"Body", "body", "Text", "text", "Title", "title", "detail", "summary"} {
		if s, ok := m[k].(string); ok && s != "" {
			return s
		}
	}
	if tool, ok := m["Tool"].(map[string]any); ok {
		if name, _ := tool["Name"].(string); name != "" {
			return name
		}
	}
	if ev, ok := m["event"].(string); ok {
		return ev
	}
	return ""
}

func baseName(path string) string { return filepath.Base(path) }
