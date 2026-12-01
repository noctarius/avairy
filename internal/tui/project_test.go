package tui

import (
	"strings"
	"testing"

	"avairy/internal/journal"
)

func lastConv(m *Model) string {
	if len(m.conv) == 0 {
		return ""
	}
	return m.conv[len(m.conv)-1].text
}

// /project lists the running projects; /project <id> ends the program with that id so the caller
// reopens the console on it; unknown or current projects just say so.
func TestProjectCommand(t *testing.T) {
	var injected []string
	m := NewModel(Deps{
		Journal: journal.NewMemory(),
		Project: "api",
		Projects: func() []string {
			return []string{"api", "web"}
		},
		Inject: func(_, body string) {
			injected = append(injected, body)
		},
	})
	run := func(text string) bool {
		m.input.SetValue(text)
		return m.submit() != nil
	}

	if run("/project") || !strings.Contains(lastConv(m), "api (this console), web") {
		t.Fatalf("/project listing = %q", lastConv(m))
	}
	if run("/project api") || !strings.Contains(lastConv(m), "already on api") {
		t.Fatalf("/project api = %q", lastConv(m))
	}
	if run("/project nope") || !strings.Contains(lastConv(m), "no running project nope") {
		t.Fatalf("/project nope = %q", lastConv(m))
	}
	if m.switchTo != "" {
		t.Fatal("switched on an invalid /project")
	}
	if !run("/project web") || m.switchTo != "web" {
		t.Fatalf("/project web: quit=%v switchTo=%q", m.switchTo != "", m.switchTo)
	}
	if len(injected) != 0 {
		t.Fatalf("/project leaked to the bus as a message: %v", injected)
	}
}

// The fleet line badges an agent with the other projects it works in.
func TestFleetBadgesOtherProjects(t *testing.T) {
	m := NewModel(Deps{
		Journal: journal.NewMemory(),
		Project: "api",
		AgentProjects: func() map[string][]string {
			return map[string][]string{"box": {"api", "web", "docs"}, "solo": {"api"}}
		},
	})
	if got := m.elsewhere("box"); !strings.Contains(got, "+web,docs") {
		t.Fatalf("box badge = %q, want +web,docs", got)
	}
	if got := m.elsewhere("solo"); got != "" {
		t.Fatalf("an agent only in this project got a badge: %q", got)
	}
}
