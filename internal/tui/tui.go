// Package tui is avairy's operator UI (DESIGN.md §3). It renders the event-sourced journal
// live — fleet/progress, conversation, and the handover timeline — and gives the human a
// command line to inject messages onto the bus (interrupt/steer). Single operator in v1.
package tui

import (
	"fmt"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"

	"charm.land/bubbles/v2/spinner"
	"charm.land/bubbles/v2/textarea"
	"charm.land/bubbles/v2/viewport"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/glamour"

	"avairy/internal/agent"
	"avairy/internal/board"
	"avairy/internal/bus"
	"avairy/internal/journal"
)

// Deps are the services the TUI observes and drives. They're all interface-level (functions + the
// journal Log), never concrete bus/board pointers, so the same TUI runs either in-process (closures
// over the live services) or remotely (closures over an operator-API client) — DESIGN.md §3, #18.
type Deps struct {
	// Journal feeds the event-sourced views (backfill via Records, live via Subscribe). The remote
	// client supplies a Log fed by the operator stream, so the TUI can't tell local from remote.
	Journal journal.Log
	Control *ControlInfo    // non-nil when serving the node control API
	Roster  func() []string // current agent ids, so agents appear before their first message

	// Inject publishes a human message onto the bus: target "" broadcasts, else it's an agent id.
	// Interrupt stops whatever agents are running (broadcast interrupt). Both nil-safe via guards.
	Inject    func(target, body string)
	Interrupt func()
	// React attaches quick feedback to the agent message at journal seq: "up"/"down" reach the agent
	// as context (no interrupt), "reject" hard-stops it and asks it to reconsider. Nil disables it.
	React func(seq uint64, kind string)
	// Tasks returns the current task board (the Tasks view). Nil → empty.
	Tasks func() []board.Task
	// Notes returns the shared blackboard (the Notes view, #27). Nil → empty.
	Notes func() []board.Note

	// PendingApprovals/ResolveApproval drive the human-in-the-loop gating view (DESIGN.md §7):
	// agents block on a gated action, the operator allows/denies it here. Nil disables the view.
	PendingApprovals func() []ApprovalItem
	ResolveApproval  func(id, decision string)

	// PendingConflicts/ResolveConflict drive the Conflicts view (DESIGN.md §9, item #19): owner-less
	// conflicts (the operator's seed workspace diverging from a node's edit, or a git conflict) the
	// human resolves themselves or delegates to an agent. target is the agent id when delegating.
	// Nil disables the view.
	PendingConflicts func() []ConflictItem
	ResolveConflict  func(id, decision, target string)

	// Commit signs a commit of the canonical repo on the operator's behalf (DESIGN.md §9, the
	// human-commits-via-TUI path). Returns the new short hash. Nil when core has no git repo.
	Commit func(message string) (string, error)

	// Consult spawns a disposable ephemeral consult agent (#24) — target "" / "core" on core, else a
	// node id — returning its bus id. CloseConsult tears one down. Nil disables the /consult command.
	Consult      func(target, family string) (string, error)
	CloseConsult func(id string) bool

	// Reconfigure changes a running agent's model/effort (live where the family supports it, else a
	// respawn on the next idle boundary). Nil disables the reconfigure command.
	Reconfigure func(agentID, model, effort string)
	// Configs returns each agent's reconfigure options (modes, model list, current values) for the
	// reconfigure dialog. Nil disables it.
	Configs func() []AgentConfig
	// Compact asks a running agent to compact its context now. Nil disables the /compact command.
	// The error names an unknown target instead of letting the command vanish.
	Compact func(agentID string) error
	// ClearSession discards a running agent's session and respawns it fresh. Nil disables /clear.
	ClearSession func(agentID string) error

	// Project is the project this console shows ("" for a core without projects); it's in the
	// header. Projects lists the projects core runs; nil disables /project. Switching projects
	// ends Run with the chosen id (see RunSwitch) so the caller reopens the console on it.
	Project  string
	Projects func() []string
	// AgentProjects maps node agents to all the projects they work in; the fleet line badges an
	// agent with the others. Nil → no badges.
	AgentProjects func() map[string][]string
}

// AgentConfig is one agent's reconfigure surface for the dialog: whether model/effort can change
// (and how), the choices to offer, and the current values.
type AgentConfig struct {
	Agent         string
	ModelMode     string // "live" | "respawn" | "" (none)
	EffortMode    string
	Efforts       []string          // family effort levels (fallback when a model has none)
	Models        []agent.ModelInfo // available models (empty → free-text)
	CurrentModel  string
	CurrentEffort string
}

// ApprovalItem is one pending gated action awaiting the operator's verdict.
type ApprovalItem struct {
	ID      string
	AgentID string
	Kind    string
	Summary string
	Reason  string
	Diff    string // unified diff for a file edit (empty otherwise), shown on demand
}

// ConflictItem is one owner-less conflict awaiting the operator (resolve themselves or delegate).
type ConflictItem struct {
	ID         string
	Path       string
	HubVersion uint64
	Source     string
	Detail     string
}

// Decision strings passed to Deps.ResolveApproval / Deps.ResolveConflict.
const (
	decisionAllow        = "allow"
	decisionDeny         = "deny"
	decisionAllowSession = "allow_for_session"
	decisionMine         = "mine"
	decisionDelegate     = "delegate"
	decisionResync       = "resync"  // node-startup conflict: checksum-manifest reconcile (#21)
	decisionResolve      = "resolve" // node-startup conflict: write markers, agent reconciles
)

// conflictSourceNodeStartup marks a per-node startup conflict (resync/resolve/overview) vs. a
// per-file seed conflict (mine/delegate).
const conflictSourceNodeStartup = "node-startup"

// ControlInfo surfaces node-enrollment details in the TUI (the alt-screen hides stdout, so
// printing the token wouldn't be visible).
type ControlInfo struct {
	ControlURL   string
	BusBase      string
	Warn         string
	CurrentToken func() string // the operator-facing token for the next node (auto-regenerates on use)
	NewToken     func() string // rotate to a fresh token (ctrl+e)
	JoinFile     string        // path to the one-string join bundle (core URL + CA + token) for a new node
	OperatorJoin string        // path to the operator-join bundle (for a remote TUI to attach, #18)
	WebURL       string        // browser operator console URL, with token (#17)
	MTLSOnly     bool          // token enrollment is disabled — nodes join by mTLS client cert only
}

const (
	tabConversation = iota
	tabHandovers
	tabTasks
	tabNotes
	tabApprovals
	tabConflicts
	numTabs
)

var tabNames = []string{"Conversation", "Handovers", "Tasks", "Notes", "Approvals", "Conflicts"}

// inputHeight is the number of rows the multi-line command input occupies.
const inputHeight = 3

// newlineKey is the modifier+Enter combo labeled for the host OS (Option on macOS, Alt elsewhere).
var newlineKey = func() string {
	if runtime.GOOS == "darwin" {
		return "option+enter"
	}
	return "alt+enter"
}()

type agentState struct {
	id         string
	status     string  // working | idle | blocked
	cost       float64 // accumulated spend in USD (#26)
	overBudget bool    // crossed its budget cap (#26)
}

// convEntry is one rendered conversation row plus the metadata needed to hang clickable per-message
// affordances off it (#37): reactions on an agent's own utterances, a diff link on an edit. Meta /
// system lines carry only text.
type convEntry struct {
	text      string // rendered display (may be multi-line); for markdown, a cache of `md` at width `mdW`
	header    string // the author line above a markdown body (re-prepended on re-wrap)
	md        string // markdown source (non-empty ⇒ text is re-rendered when the width changes)
	mdW       int    // the width `text` was rendered at, so a resize can re-wrap it
	seq       uint64 // journal seq — reaction/diff target (0 for meta lines)
	agent     string // author, for reactable entries
	reactable bool   // an agent utterance → offer 👍/👎/❌
	diff      string // an edit's diff → offer a diff link
}

// reactWindow is how many of an agent's most recent utterances show reaction buttons — mirrors
// operator.ReactWindow (can't import it: operator imports tui).
const reactWindow = 5

// Model is the Bubble Tea model.
type Model struct {
	deps     Deps
	switchTo string // set by /project <id>: Run returns it so the caller reopens on that project
	sub      <-chan journal.Record

	width, height int
	tab           int
	input         textarea.Model

	conv       []convEntry
	handovers  []string
	agents     map[string]*agentState
	agentOrder []string
	// colorIdx assigns each participant id a stable palette slot the first time it's seen, in
	// appearance order (nextColor is the next slot to hand out). Distinct per agent up to the
	// palette size, then wraps — see authorLabel.
	colorIdx  map[string]int
	nextColor int
	cost      float64

	// /react targets: the journal seq of each agent's most recent reactable text message, plus the
	// latest agent overall (the default target when no @agent is given).
	lastReactSeq   map[string]uint64
	lastReactAgent string

	// diff viewing (#7): the latest edit diff per agent (for /diff) + the latest agent that edited.
	// The diff itself opens in a scrollable overlay modal (lipgloss Canvas/Layer + a viewport).
	lastEditDiff  map[string]string
	lastEditAgent string
	diffOpen      bool
	diffTitle     string
	diffVP        viewport.Model

	control     *ControlInfo
	token       string
	approvalSel int             // selected row in the Approvals view
	conflictSel int             // selected row in the Conflicts view
	conflictExp map[string]bool // node-startup conflicts whose overview is expanded
	scroll      int             // scrollback: visual lines above the bottom (0 = following the tail)
	quitArmed   bool            // first ctrl+c arms; second (in succession) quits

	md      *glamour.TermRenderer // markdown renderer for agent text (#23); rebuilt on width change
	mdWidth int
	dark    bool // terminal has a dark background (from Bubble Tea's RequestBackgroundColor); default true
	mdDark  bool // the dark/light the cached renderer was built for, so a change rebuilds it

	zones *zones        // click regions recorded on each render, for mouse hit-testing (#37)
	spin  spinner.Model // animated spinner shown next to a working agent (like the web, #37)

	seen map[uint64]bool
}

// markdown renders agent text (which is markdown — headers, lists, fenced code) to styled terminal
// output, wrapped to the current width. The renderer is cached and rebuilt only when the width
// changes; on any failure it falls back to the raw text, so rendering never loses content.
func (m *Model) markdown(s string) string {
	w := max(m.width-4, 20)
	if m.md == nil || m.mdWidth != w || m.mdDark != m.dark {
		// Pick the style explicitly — NOT glamour.WithAutoStyle(), which queries the terminal
		// background (OSC 11) itself, behind Bubble Tea's back while it owns stdin in raw mode; the
		// reply ("…rgb:0000/0000/0000") then leaks into the input box. We learn dark/light from Bubble
		// Tea's own background query instead (see RequestBackgroundColor in Init).
		style := "dark"
		if !m.dark {
			style = "light"
		}
		r, err := glamour.NewTermRenderer(glamour.WithStandardStyle(style), glamour.WithWordWrap(w))
		if err != nil {
			return s
		}
		m.md, m.mdWidth, m.mdDark = r, w, m.dark
	}
	out, err := m.md.Render(s)
	if err != nil {
		return s
	}
	return strings.Trim(out, "\n")
}

// recordMsg carries a journal record into the Bubble Tea update loop.
type recordMsg journal.Record

// commitResultMsg carries the outcome of an operator-initiated /commit back into the loop.
type commitResultMsg struct {
	hash string
	err  error
}

// consultResultMsg carries the outcome of an operator-initiated /consult back into the loop.
type consultResultMsg struct {
	id  string
	err error
}

var (
	titleStyle  = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("12"))
	activeTab   = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("15")).Underline(true)
	dimTab      = lipgloss.NewStyle().Foreground(lipgloss.Color("244"))
	workingDot  = lipgloss.NewStyle().Foreground(lipgloss.Color("10")).Render("●")
	idleDot     = lipgloss.NewStyle().Foreground(lipgloss.Color("244")).Render("○")
	blockedDot  = lipgloss.NewStyle().Foreground(lipgloss.Color("9")).Render("●")
	offlineDot  = lipgloss.NewStyle().Foreground(lipgloss.Color("240")).Render("⊘")
	sleepingDot = lipgloss.NewStyle().Foreground(lipgloss.Color("39")).Render("◐")
	helpStyle   = lipgloss.NewStyle().Foreground(lipgloss.Color("244"))
	sepStyle    = lipgloss.NewStyle().Foreground(lipgloss.Color("238"))
	ctrlStyle   = lipgloss.NewStyle().Foreground(lipgloss.Color("13"))
	warnStyle   = lipgloss.NewStyle().Foreground(lipgloss.Color("11"))
	// reasoningStyle dims agent thinking/reasoning so it reads as background to the actual reply (#23).
	reasoningStyle = lipgloss.NewStyle().Foreground(lipgloss.Color("245")).Italic(true)
	// mentionStyle highlights an @<agent> mention so it stands out in any message (user or agent).
	mentionStyle = lipgloss.NewStyle().Foreground(lipgloss.Color("39")).Bold(true)
)

// mentionRe matches an @<id> token (the id charset agents use as bus identities).
var mentionRe = regexp.MustCompile(`@[A-Za-z0-9_.-]+`)

// agentPalette are 25 maximally-distinct colors handed out per participant id in first-seen order
// (not by hash — hashing collides for even a few agents; see authorLabel). Golden-angle hue spacing
// with cycled lightness so consecutively-assigned agents look as different as possible, at a mid
// lightness that reads on a dark terminal and the web's light mode alike. KEEP IN SYNC with the
// identical palette in internal/operator/web/index.html (colorFor).
var agentPalette = []string{
	"#d85a5a", "#73de92", "#9641d2", "#d8c85a", "#73ccde",
	"#d24190", "#79d85a", "#7773de", "#d27241", "#5ad8a9",
	"#d573de", "#b4d241", "#5a99d8", "#de7389", "#41d24d",
	"#895ad8", "#deba73", "#41d2cd", "#d85ab8", "#a4de73",
	"#4159d2", "#d86a5a", "#73dea0", "#a841d2", "#d8d85a",
}

// authorLabel renders a participant id as a bold, per-id-colored label for a message header. Each id
// gets the next free palette slot the first time it appears (stable thereafter, so an agent keeps its
// color for the whole session); slots wrap with modulo past the palette size — distinct for any
// realistic agent count, gracefully degrading only beyond 25 participants.
func (m *Model) authorLabel(id string) string {
	idx, ok := m.colorIdx[id]
	if !ok {
		idx = m.nextColor
		m.colorIdx[id] = idx
		m.nextColor++
	}
	c := lipgloss.Color(agentPalette[idx%len(agentPalette)])
	return lipgloss.NewStyle().Foreground(c).Bold(true).Render(id)
}

// NewModel builds the model, backfilling existing journal records and subscribing to new ones.
func NewModel(deps Deps) *Model {
	ta := textarea.New()
	ta.Placeholder = "message… (@<id> to address an agent; " + newlineKey + " for a newline)"
	ta.Prompt = "▎ "
	ta.ShowLineNumbers = false
	ta.CharLimit = 0 // no limit (paste long, multi-line prompts)
	ta.SetHeight(inputHeight)
	ta.SetWidth(98)
	ta.Focus()

	sub, _ := deps.Journal.Subscribe()
	m := &Model{
		deps:         deps,
		sub:          sub,
		width:        100,
		height:       30,
		dark:         true, // assume a dark terminal until RequestBackgroundColor says otherwise
		input:        ta,
		agents:       make(map[string]*agentState),
		colorIdx:     make(map[string]int),
		control:      deps.Control,
		seen:         make(map[uint64]bool),
		conflictExp:  make(map[string]bool),
		lastReactSeq: make(map[string]uint64),
		lastEditDiff: make(map[string]string),
		diffVP:       viewport.New(),
		zones:        newZones(),
		spin:         spinner.New(spinner.WithSpinner(spinner.MiniDot)),
	}
	m.spin.Style = lipgloss.NewStyle().Foreground(lipgloss.Color("10")) // green, matches the working dot
	if m.control != nil && m.control.CurrentToken != nil {
		m.token = m.control.CurrentToken()
	}
	for _, rec := range deps.Journal.Records() {
		m.apply(rec)
	}
	m.refreshRoster()
	return m
}

// refreshRoster ensures every currently-registered agent has a fleet entry, so agents show
// up as soon as they're known — not only after their first message.
func (m *Model) refreshRoster() {
	if m.deps.Roster == nil {
		return
	}
	for _, id := range m.deps.Roster() {
		m.touchAgent(id)
	}
}

func (m *Model) Init() tea.Cmd {
	// Ask Bubble Tea (which owns stdin and parses the reply correctly) for the terminal background,
	// so glamour doesn't have to query it itself and leak the response into the input.
	return tea.Batch(m.input.Focus(), listen(m.sub), m.spin.Tick, tea.RequestBackgroundColor)
}

func listen(sub <-chan journal.Record) tea.Cmd {
	return func() tea.Msg {
		rec, ok := <-sub
		if !ok {
			return nil
		}
		return recordMsg(rec)
	}
}

func (m *Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
		m.input.SetWidth(msg.Width - 2)
		if m.diffOpen {
			m.sizeDiffVP()
		}
		return m, nil

	case spinner.TickMsg:
		var cmd tea.Cmd
		m.spin, cmd = m.spin.Update(msg) // advances the frame and reschedules the next tick
		return m, cmd

	case tea.BackgroundColorMsg:
		if dark := msg.IsDark(); dark != m.dark {
			m.dark = dark
			m.md = nil // rebuild the markdown renderer with the matching light/dark style
		}
		return m, nil

	case tea.MouseClickMsg:
		if m.diffOpen || msg.Button != tea.MouseLeft {
			return m, nil // the modal captures clicks; only left-click acts
		}
		m.handleClick(m.zones.hit(msg.X, msg.Y))
		return m, nil

	case tea.MouseWheelMsg:
		const step = 3
		if m.diffOpen { // scroll the modal
			if msg.Button == tea.MouseWheelUp {
				m.diffVP.ScrollUp(step)
			} else if msg.Button == tea.MouseWheelDown {
				m.diffVP.ScrollDown(step)
			}
			return m, nil
		}
		switch msg.Button { // scroll the body (clamped in render)
		case tea.MouseWheelUp:
			m.scroll += step
		case tea.MouseWheelDown:
			m.scroll = max(0, m.scroll-step)
		}
		return m, nil

	case recordMsg:
		before := len(m.visualLines())
		m.apply(journal.Record(msg))
		m.refreshRoster() // pick up newly-enrolled agents (enrollment journals a record)
		// If the operator has scrolled up, grow the offset by the new rows so their viewport stays
		// anchored on what they're reading instead of drifting toward the tail.
		if m.scroll > 0 {
			if delta := len(m.visualLines()) - before; delta > 0 {
				m.scroll += delta
			}
		}
		return m, listen(m.sub)

	case commitResultMsg:
		if msg.err != nil {
			m.addConversation(warnStyle.Render("⚠ commit failed: " + msg.err.Error()))
		} else {
			m.addConversation("✓ committed " + msg.hash)
		}
		return m, nil

	case consultResultMsg:
		// Success is journaled (consult_opened) so it shows in the TUI and web alike; only the error
		// — which isn't an event — is surfaced locally here.
		if msg.err != nil {
			m.addConversation(warnStyle.Render("⚠ consult: " + msg.err.Error()))
		}
		return m, nil

	case tea.KeyPressMsg:
		// The diff modal is modal: it captures input. Esc/q close it; everything else scrolls the
		// viewport. (ctrl+c still quits so the operator is never trapped.)
		if m.diffOpen {
			switch s := msg.String(); s {
			case "esc", "q":
				m.diffOpen = false
				return m, nil
			case "ctrl+c":
				return m, tea.Quit
			default:
				var cmd tea.Cmd
				m.diffVP, cmd = m.diffVP.Update(msg)
				return m, cmd
			}
		}
		// Ctrl+C twice in succession quits; the first press just arms (hint in the footer).
		// Any other key disarms. Esc stops running agents; it no longer quits.
		s := msg.String()
		if s == "ctrl+c" {
			if m.quitArmed {
				return m, tea.Quit
			}
			m.quitArmed = true
			return m, nil
		}
		m.quitArmed = false
		// On the Approvals tab, navigation/verdict keys are consumed here (not typed into the
		// message input). Global keys (tab, esc, ctrl+*) fall through to the switch below.
		if m.tab == tabApprovals && m.handleApprovalKey(s) {
			return m, nil
		}
		if m.tab == tabConflicts && m.handleConflictKey(s) {
			return m, nil
		}
		switch s {
		case "esc":
			if m.deps.Interrupt != nil {
				m.deps.Interrupt() // stop whatever agents are running
			}
			return m, nil
		case "tab":
			m.tab = (m.tab + 1) % numTabs
			m.scroll = 0 // each view follows its own tail
			return m, nil
		case "pgup":
			m.scroll += m.pageStep()
			return m, nil
		case "pgdown":
			m.scroll = max(0, m.scroll-m.pageStep())
			return m, nil
		case "home":
			m.scroll = 1 << 30 // clamped to the top in render
			return m, nil
		case "end":
			m.scroll = 0 // back to following the tail
			return m, nil
		case "ctrl+e":
			if m.control != nil && m.control.NewToken != nil {
				m.token = m.control.NewToken()
			}
			return m, nil
		case "ctrl+t":
			m.cycleTarget(1) // cycle the recipient (broadcast / agent)
			return m, nil
		case "shift+enter", "alt+enter", "ctrl+j": // newline (shift+enter needs a Kitty-protocol terminal)
			m.input.InsertRune('\n')
			return m, nil
		case "enter":
			target := m.selectedTarget() // sticky: keep addressing the same recipient after send
			cmd := m.submit()
			m.input.Reset()
			if target != "broadcast" {
				m.setTarget(target)
			}
			return m, cmd
		}
	}

	var cmd tea.Cmd
	m.input, cmd = m.input.Update(msg)
	return m, cmd
}

// submit handles the input line: a "/commit <msg>" slash command commits the canonical repo;
// anything else is published to the bus as a human injection. Returns a tea.Cmd for async work
// (the commit, which may block on signing), or nil.
func (m *Model) submit() tea.Cmd {
	text := strings.TrimSpace(m.input.Value())
	if text == "" {
		return nil
	}
	if rest, ok := strings.CutPrefix(text, "/commit"); ok {
		return m.commitCmd(strings.TrimSpace(rest))
	}
	if rest, ok := strings.CutPrefix(text, "/consult"); ok {
		return m.consultCmd(strings.TrimSpace(rest))
	}
	if rest, ok := strings.CutPrefix(text, "/end"); ok {
		m.closeConsult(strings.TrimSpace(rest))
		return nil
	}
	if rest, ok := strings.CutPrefix(text, "/react"); ok {
		m.react(strings.TrimSpace(rest))
		return nil
	}
	if rest, ok := strings.CutPrefix(text, "/diff"); ok {
		m.showDiff(strings.TrimSpace(rest))
		return nil
	}
	if rest, ok := strings.CutPrefix(text, "/model"); ok {
		m.reconfigureCmd(strings.TrimSpace(rest))
		return nil
	}
	if rest, ok := strings.CutPrefix(text, "/compact"); ok {
		m.compactCmd(strings.TrimSpace(rest))
		return nil
	}
	if rest, ok := strings.CutPrefix(text, "/clear"); ok {
		m.clearSessionCmd(strings.TrimSpace(rest))
		return nil
	}
	if rest, ok := strings.CutPrefix(text, "/project"); ok {
		return m.projectCmd(strings.TrimSpace(rest))
	}
	// A slash command we don't know is a TYPO, not a message: injecting it ships the operator's
	// mistake to an agent as a prompt, which burns a turn answering it while the intended command
	// never runs (live: "/cleat @agent" reached claude, which replied "Unknown command: /cleat").
	if name, suggestion, ok := unknownCommand(text); ok {
		msg := "unknown command: /" + name
		if suggestion != "" {
			msg += " — did you mean /" + suggestion + "?"
		}
		m.addConversation(helpStyle.Render(msg))
		return nil
	}
	if m.deps.Inject == nil {
		return nil
	}
	if mention, body := splitMention(text); mention != "" && body != "" {
		m.deps.Inject(mention, body)
		return nil
	}
	m.deps.Inject("", text)
	return nil
}

// commands are the operator slash commands submit dispatches, in the order they're tried above.
// KEEP IN SYNC with the identical list in internal/operator/web/index.html (send).
// ("project" is TUI-only: the web console picks its project in the page instead.)
var commands = []string{"commit", "consult", "end", "react", "diff", "model", "compact", "clear", "project"}

// projectCmd handles "/project" (list the projects core runs) and "/project <id>" (switch this
// console to that project: the program quits with switchTo set and the caller reopens it there).
func (m *Model) projectCmd(arg string) tea.Cmd {
	if m.deps.Projects == nil {
		m.addConversation(helpStyle.Render("/project: this core doesn't run projects"))
		return nil
	}
	ids := m.deps.Projects()
	if arg == "" {
		var parts []string
		for _, id := range ids {
			if id == m.deps.Project {
				id += " (this console)"
			}
			parts = append(parts, id)
		}
		m.addConversation(helpStyle.Render("projects: " + strings.Join(parts, ", ") + " — switch with /project <id>"))
		return nil
	}
	switch {
	case arg == m.deps.Project:
		m.addConversation(helpStyle.Render("/project: already on " + arg))
		return nil
	case !slices.Contains(ids, arg):
		m.addConversation(helpStyle.Render("/project: no running project " + arg + " (running: " + strings.Join(ids, ", ") + ")"))
		return nil
	}
	m.switchTo = arg
	return tea.Quit
}

// unknownCommand reports a leading token that looks like a slash command but isn't one, with the
// closest real command as a suggestion. Only a single bare segment counts ("/cleat", not
// "/tmp/x.log"), so a message that merely opens with a path is still a message.
func unknownCommand(text string) (name, suggestion string, ok bool) {
	if !strings.HasPrefix(text, "/") {
		return "", "", false
	}
	word := text[1:]
	if i := strings.IndexAny(word, " \t\n"); i >= 0 {
		word = word[:i]
	}
	if word == "" || strings.ContainsAny(word, "/.") || slices.Contains(commands, word) {
		return "", "", false
	}
	return word, closestCommand(word), true
}

// closestCommand names the command a typo most likely meant — within one edit of it, or sharing its
// first three letters — else "" (no guess is better than a wrong one).
func closestCommand(word string) string {
	best, bestDist := "", 3
	for _, c := range commands {
		d := editDistance(word, c)
		if d < bestDist || (d == bestDist && strings.HasPrefix(c, word[:min(3, len(word))])) {
			best, bestDist = c, d
		}
	}
	if bestDist > 2 {
		return ""
	}
	return best
}

// editDistance is Levenshtein over two short command words (one row, rolled).
func editDistance(a, b string) int {
	prev := make([]int, len(b)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(a); i++ {
		cur := make([]int, len(b)+1)
		cur[0] = i
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			cur[j] = min(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
		}
		prev = cur
	}
	return prev[len(b)]
}

// showDiff opens the most recent edit diff for an agent in the modal. Args: "[@agent]" — defaults
// to the agent that edited most recently.
func (m *Model) showDiff(args string) {
	target := m.lastEditAgent
	if f := strings.Fields(args); len(f) > 0 {
		target = strings.TrimPrefix(f[0], "@")
	}
	diff := m.lastEditDiff[target]
	if target == "" || diff == "" {
		m.addConversation(helpStyle.Render("/diff: no recent edit to show"))
		return
	}
	m.openDiff(target+" · latest edit", diff)
}

// reconfigureCmd handles "/model @agent [model] [effort]": change an agent's model/effort. With just
// "@agent" (or nothing) it prints the agent's current values, the available choices, and how each
// change applies (live vs restarts-when-idle).
func (m *Model) reconfigureCmd(arg string) {
	if m.deps.Reconfigure == nil {
		m.addConversation(helpStyle.Render("reconfigure unavailable"))
		return
	}
	mention, rest := splitMention(arg)
	if mention == "" {
		m.addConversation(helpStyle.Render("usage: /model @agent [model] [effort]"))
		return
	}
	cfg := m.agentConfig(mention)
	fields := strings.Fields(rest)
	if len(fields) == 0 {
		m.addConversation(helpStyle.Render(reconfigHelp(mention, cfg)))
		return
	}
	model := fields[0]
	effort := ""
	if len(fields) > 1 {
		effort = fields[1]
	}
	m.deps.Reconfigure(mention, model, effort)
	msg := fmt.Sprintf("→ %s: model=%s", mention, model)
	if effort != "" {
		msg += " effort=" + effort
	}
	if cfg != nil && ((model != "" && cfg.ModelMode == "respawn") || (effort != "" && cfg.EffortMode == "respawn")) {
		msg += " (restarts when idle)"
	}
	m.addConversation(helpStyle.Render(msg))
}

// compactCmd handles "/compact @agent": ask an agent to compact its context now.
func (m *Model) compactCmd(arg string) {
	if m.deps.Compact == nil {
		m.addConversation(helpStyle.Render("compact unavailable"))
		return
	}
	mention, _ := splitMention(arg)
	if mention == "" {
		m.addConversation(helpStyle.Render("usage: /compact @agent"))
		return
	}
	if err := m.deps.Compact(mention); err != nil {
		m.addConversation(helpStyle.Render("/compact: " + err.Error()))
		return
	}
	m.addConversation(helpStyle.Render("→ compacting " + mention + "…"))
}

// clearSessionCmd handles "/clear @agent": discard the agent's session and respawn it fresh.
func (m *Model) clearSessionCmd(arg string) {
	if m.deps.ClearSession == nil {
		m.addConversation(helpStyle.Render("clear unavailable"))
		return
	}
	mention, _ := splitMention(arg)
	if mention == "" {
		m.addConversation(helpStyle.Render("usage: /clear @agent (discards its session — fresh context)"))
		return
	}
	if err := m.deps.ClearSession(mention); err != nil {
		m.addConversation(helpStyle.Render("/clear: " + err.Error()))
		return
	}
	m.addConversation(helpStyle.Render("→ clearing " + mention + "'s session (respawns fresh when idle)…"))
}

func (m *Model) agentConfig(id string) *AgentConfig {
	if m.deps.Configs == nil {
		return nil
	}
	for _, c := range m.deps.Configs() {
		if c.Agent == id {
			cc := c
			return &cc
		}
	}
	return nil
}

func reconfigHelp(id string, cfg *AgentConfig) string {
	if cfg == nil {
		return "no reconfigure options for @" + id
	}
	dash := func(s string) string {
		if s == "" {
			return "-"
		}
		return s
	}
	var b strings.Builder
	fmt.Fprintf(&b, "@%s — model=%s effort=%s\n", id, dash(cfg.CurrentModel), dash(cfg.CurrentEffort))
	if cfg.ModelMode != "" {
		ids := make([]string, 0, len(cfg.Models))
		for _, mo := range cfg.Models {
			ids = append(ids, mo.ID)
		}
		list := strings.Join(ids, ", ")
		if list == "" {
			list = "(free text)"
		}
		fmt.Fprintf(&b, "models (%s): %s\n", cfg.ModelMode, list)
	}
	if cfg.EffortMode != "" {
		fmt.Fprintf(&b, "effort (%s): %s\n", cfg.EffortMode, strings.Join(cfg.Efforts, ", "))
	}
	b.WriteString("usage: /model @" + id + " <model> [effort]")
	return b.String()
}

// openDiff shows a diff in the scrollable overlay modal.
func (m *Model) openDiff(title, diff string) {
	m.diffTitle = title
	m.diffOpen = true
	m.sizeDiffVP()
	m.diffVP.SetContent(colorizeDiff(diff))
	m.diffVP.GotoTop()
}

// sizeDiffVP fits the modal viewport to the current terminal (leaving room for the border + chrome).
func (m *Model) sizeDiffVP() {
	m.diffVP.SetWidth(clampInt(m.width-8, 20, 100))
	m.diffVP.SetHeight(clampInt(m.height-8, 5, 30))
}

func clampInt(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

// colorizeDiff colors a unified diff for the terminal: additions green, removals red, hunk headers
// dimmed.
func colorizeDiff(diff string) string {
	lines := strings.Split(diff, "\n")
	for i, s := range lines {
		switch {
		case strings.HasPrefix(s, "+"):
			lines[i] = lipgloss.NewStyle().Foreground(lipgloss.Color("2")).Render(s)
		case strings.HasPrefix(s, "-"):
			lines[i] = lipgloss.NewStyle().Foreground(lipgloss.Color("1")).Render(s)
		case strings.HasPrefix(s, "@@"):
			lines[i] = helpStyle.Render(s)
		}
	}
	return strings.Join(lines, "\n")
}

// handleClick dispatches a mouse click on a recorded zone id: switch tabs, or act on an approval's
// button row. Ids are "tab:<n>" and "ap:<approvalID>:<allow|sess|deny|diff>".
func (m *Model) handleClick(id string) {
	if id == "" {
		return
	}
	if rest, ok := strings.CutPrefix(id, "react:"); ok { // "react:<kind>:<seq>"
		if kind, s, found := strings.Cut(rest, ":"); found && m.deps.React != nil {
			if seq, err := strconv.ParseUint(s, 10, 64); err == nil {
				m.deps.React(seq, kind)
			}
		}
		return
	}
	if s, ok := strings.CutPrefix(id, "cdiff:"); ok { // "cdiff:<seq>" — open that edit's diff
		if seq, err := strconv.ParseUint(s, 10, 64); err == nil {
			for _, e := range m.conv {
				if e.seq == seq && e.diff != "" {
					m.openDiff(e.agent+" · edit", e.diff)
				}
			}
		}
		return
	}
	if n, ok := strings.CutPrefix(id, "tab:"); ok {
		if i, err := strconv.Atoi(n); err == nil && i >= 0 && i < numTabs {
			m.tab = i
			m.scroll = 0
		}
		return
	}
	if rest, ok := strings.CutPrefix(id, "ap:"); ok {
		apID, action, found := strings.Cut(rest, ":")
		if !found {
			return
		}
		switch action {
		case "allow":
			if m.deps.ResolveApproval != nil {
				m.deps.ResolveApproval(apID, decisionAllow)
			}
		case "sess":
			if m.deps.ResolveApproval != nil {
				m.deps.ResolveApproval(apID, decisionAllowSession)
			}
		case "deny":
			if m.deps.ResolveApproval != nil {
				m.deps.ResolveApproval(apID, decisionDeny)
			}
		case "diff":
			for _, ap := range m.pendingApprovals() {
				if ap.ID == apID && ap.Diff != "" {
					m.openDiff(ap.AgentID+" · "+ap.Kind, ap.Diff)
				}
			}
		}
	}
}

// noteReactTarget remembers an agent's most recent reactable message (its journal seq), so /react
// can address it without the operator typing a seq.
func (m *Model) noteReactTarget(agentID string, seq uint64) {
	if agentID == "" {
		return
	}
	m.lastReactSeq[agentID] = seq
	m.lastReactAgent = agentID
}

// react handles "/react <up|down|reject> [@agent]": quick feedback on an agent's latest message. 👍
// up / 👎 down reach the agent without interrupting; ❌ reject stops it and asks it to reconsider.
// With no @agent it targets the most recent agent message overall.
func (m *Model) react(args string) {
	if m.deps.React == nil {
		return
	}
	kind, target := "", ""
	for _, f := range strings.Fields(args) {
		if strings.HasPrefix(f, "@") {
			target = strings.TrimPrefix(f, "@")
		} else if kind == "" {
			kind = f
		}
	}
	switch kind {
	case "up", "+", "👍":
		kind = "up"
	case "down", "-", "👎":
		kind = "down"
	case "reject", "x", "stop", "❌":
		kind = "reject"
	default:
		m.addConversation(helpStyle.Render("usage: /react <up|down|reject> [@agent]"))
		return
	}
	if target == "" {
		target = m.lastReactAgent
	}
	seq := m.lastReactSeq[target]
	if target == "" || seq == 0 {
		m.addConversation(helpStyle.Render("/react: no recent agent message to react to"))
		return
	}
	m.deps.React(seq, kind)
}

// commitCmd runs an operator-initiated signed commit off the UI thread (signing can block).
func (m *Model) commitCmd(message string) tea.Cmd {
	if m.deps.Commit == nil {
		m.addConversation(helpStyle.Render("(commit unavailable — core has no git repo)"))
		return nil
	}
	if message == "" {
		m.addConversation(helpStyle.Render("usage: /commit <message>"))
		return nil
	}
	commit := m.deps.Commit
	return func() tea.Msg {
		hash, err := commit(message)
		return commitResultMsg{hash: hash, err: err}
	}
}

// consultCmd spawns an ephemeral consult agent (#24). Args: "[@node] [family]" — e.g. "/consult",
// "/consult @linux", "/consult @linux codex". Runs off-thread (spawning a session can block).
func (m *Model) consultCmd(arg string) tea.Cmd {
	if m.deps.Consult == nil {
		m.addConversation(helpStyle.Render("(consult unavailable)"))
		return nil
	}
	target, _ := splitMention(arg) // leading @node → target; else core
	family := strings.TrimSpace(strings.TrimPrefix(arg, "@"+target))
	consult := m.deps.Consult
	return func() tea.Msg {
		id, err := consult(target, family)
		return consultResultMsg{id: id, err: err}
	}
}

// closeConsult tears down a consult by id (leading @ optional).
func (m *Model) closeConsult(arg string) {
	id := strings.TrimPrefix(arg, "@")
	if id == "" || m.deps.CloseConsult == nil {
		m.addConversation(helpStyle.Render("usage: /end <consult-id>"))
		return
	}
	if !m.deps.CloseConsult(id) { // success is journaled (consult_closed); only report the miss
		m.addConversation(helpStyle.Render("(no consult named " + id + ")"))
	}
}

// splitMention separates a leading "@name" recipient from the rest of the text.
func splitMention(s string) (mention, rest string) {
	if !strings.HasPrefix(s, "@") {
		return "", s
	}
	body := s[1:]
	if i := strings.IndexByte(body, ' '); i >= 0 {
		return body[:i], strings.TrimLeft(body[i:], " ")
	}
	return body, ""
}

// --- recipient selector (the "dropdown") ---

// targets is the recipient list: broadcast, then the known agents (sorted).
func (m *Model) targets() []string {
	ag := append([]string(nil), m.agentOrder...)
	sort.Strings(ag)
	// broadcast = everyone answers; team = one claims it; facilitator = triage + assign one.
	return append([]string{"broadcast", "team", "facilitator"}, ag...)
}

// selectedTarget derives the current recipient from the input's @mention (broadcast if none
// or unknown) — this is what keeps the selector in sync when you type "@name".
func (m *Model) selectedTarget() string {
	if mention, _ := splitMention(m.input.Value()); mention != "" {
		if mention == "team" || mention == "facilitator" {
			return mention
		}
		for _, id := range m.agentOrder {
			if id == mention {
				return mention
			}
		}
	}
	return "broadcast"
}

// setTarget rewrites the input's recipient prefix to name (or strips it for broadcast).
func (m *Model) setTarget(name string) {
	_, rest := splitMention(m.input.Value())
	if name == "broadcast" {
		m.input.SetValue(rest)
		return
	}
	m.input.SetValue("@" + name + " " + rest)
}

// cycleTarget advances the recipient selection by dir (+1/-1).
func (m *Model) cycleTarget(dir int) {
	ts := m.targets()
	cur := m.selectedTarget()
	i := 0
	for idx, t := range ts {
		if t == cur {
			i = idx
			break
		}
	}
	m.setTarget(ts[(i+dir+len(ts))%len(ts)])
}

func (m *Model) selectorLine() string {
	sel := m.selectedTarget()
	parts := make([]string, 0, 4)
	for _, t := range m.targets() {
		if t == sel {
			parts = append(parts, activeTab.Render("‹"+t+"›"))
		} else {
			parts = append(parts, dimTab.Render(t))
		}
	}
	return helpStyle.Render("to ") + strings.Join(parts, " ")
}

// --- approvals (human-in-the-loop gating) ---

func (m *Model) pendingApprovals() []ApprovalItem {
	if m.deps.PendingApprovals == nil {
		return nil
	}
	return m.deps.PendingApprovals()
}

// handleApprovalKey processes a keystroke on the Approvals tab; it reports whether it consumed
// the key (so it isn't also typed into the message input).
func (m *Model) handleApprovalKey(s string) bool {
	pend := m.pendingApprovals()
	switch s {
	case "up", "k":
		if m.approvalSel > 0 {
			m.approvalSel--
		}
		return true
	case "down", "j":
		if m.approvalSel < len(pend)-1 {
			m.approvalSel++
		}
		return true
	case "y", "enter":
		m.resolveSelected(pend, decisionAllow)
		return true
	case "a":
		m.resolveSelected(pend, decisionAllowSession)
		return true
	case "n":
		m.resolveSelected(pend, decisionDeny)
		return true
	case "d", "v":
		if m.approvalSel >= 0 && m.approvalSel < len(pend) && pend[m.approvalSel].Diff != "" {
			ap := pend[m.approvalSel]
			m.openDiff(ap.AgentID+" · "+ap.Kind, ap.Diff) // review the edit in the scrollable modal
		}
		return true
	}
	return false
}

func (m *Model) resolveSelected(pend []ApprovalItem, decision string) {
	if m.approvalSel < 0 || m.approvalSel >= len(pend) || m.deps.ResolveApproval == nil {
		return
	}
	m.deps.ResolveApproval(pend[m.approvalSel].ID, decision)
	if m.approvalSel > 0 {
		m.approvalSel-- // keep selection in range as the list shrinks
	}
}

// --- conflicts (owner-less file conflicts the operator resolves or delegates) ---

func (m *Model) pendingConflicts() []ConflictItem {
	if m.deps.PendingConflicts == nil {
		return nil
	}
	return m.deps.PendingConflicts()
}

// handleConflictKey processes a keystroke on the Conflicts tab; it reports whether it consumed
// the key. 'm' takes it on yourself (the file already holds markers — fix it in your editor); 'd'
// delegates it to the currently-selected recipient agent (ctrl+t to pick who).
func (m *Model) handleConflictKey(s string) bool {
	pend := m.pendingConflicts()
	switch s {
	case "up", "k":
		if m.conflictSel > 0 {
			m.conflictSel--
		}
		return true
	case "down", "j":
		if m.conflictSel < len(pend)-1 {
			m.conflictSel++
		}
		return true
	}
	if m.conflictSel < 0 || m.conflictSel >= len(pend) {
		return false
	}
	cf := pend[m.conflictSel]
	if cf.Source == conflictSourceNodeStartup {
		// Per-node startup conflict: full resync, resolve (markers + agent), or toggle the overview.
		switch s {
		case "r":
			m.resolveConflictSelected(pend, decisionResync, "")
			return true
		case "x":
			m.resolveConflictSelected(pend, decisionResolve, "")
			return true
		case "o", "enter":
			m.conflictExp[cf.ID] = !m.conflictExp[cf.ID]
			return true
		}
		return false
	}
	switch s { // per-file seed conflict
	case "m", "enter":
		m.resolveConflictSelected(pend, decisionMine, "")
		return true
	case "d":
		m.resolveConflictSelected(pend, decisionDelegate, m.selectedTarget())
		return true
	}
	return false
}

func (m *Model) resolveConflictSelected(pend []ConflictItem, decision, target string) {
	if m.conflictSel < 0 || m.conflictSel >= len(pend) || m.deps.ResolveConflict == nil {
		return
	}
	m.deps.ResolveConflict(pend[m.conflictSel].ID, decision, target)
	if m.conflictSel > 0 {
		m.conflictSel-- // keep selection in range as the list shrinks
	}
}

// apply folds a journal record into view state.
func (m *Model) apply(rec journal.Record) {
	if m.seen[rec.Seq] {
		return
	}
	m.seen[rec.Seq] = true

	switch rec.Kind {
	case journal.KindMessage:
		if msg, ok := rec.Data.(bus.Message); ok {
			if msg.Interrupt || msg.NoWake {
				return // control / context-only reaction delivery — not shown in the transcript
			}
			author := msg.From
			if msg.From == bus.SenderHuman && msg.By != "" && msg.By != "owner" {
				author = msg.By // another operator (a cert user) on a shared core
			}
			header := m.authorLabel(author) + helpStyle.Render(" → "+addrStr(msg.To))
			e := convEntry{header: header, md: msg.Body, mdW: m.width,
				text: header + "\n" + m.highlightMentions(m.markdown(msg.Body)), seq: rec.Seq}
			if msg.From != "human" && msg.From != "facilitator" {
				e.agent, e.reactable = msg.From, true
				m.noteReactTarget(msg.From, rec.Seq)
			}
			m.pushEntry(e)
		}
	case journal.KindAgentEvent:
		if ev, ok := rec.Data.(agent.Event); ok {
			a := m.touchAgent(rec.Actor)
			switch ev.Type {
			case agent.EventTurnStart:
				a.status = "working" // the agent is on it — show activity before the first token
			case agent.EventText:
				a.status = "working"
				// Keep the markdown source so convLines can re-wrap it when the width changes (a
				// backfilled entry is first rendered at the default width, before the real size #23).
				header := m.authorLabel(rec.Actor)
				m.pushEntry(convEntry{
					header: header, md: ev.Text, mdW: m.width,
					text: header + "\n" + m.highlightMentions(m.markdown(ev.Text)), seq: rec.Seq, agent: rec.Actor, reactable: true})
				m.noteReactTarget(rec.Actor, rec.Seq)
			case agent.EventReasoning:
				a.status = "working"
				if t := strings.TrimSpace(ev.Text); t != "" {
					m.addConversation(reasoningStyle.Render(fmt.Sprintf("%s 💭 %s", rec.Actor, t)))
				}
			case agent.EventToolUse:
				a.status = "working"
				e := convEntry{text: fmt.Sprintf("%s ⚙ %s", m.authorLabel(rec.Actor), agent.ToolSummary(ev.Tool)), seq: rec.Seq, agent: rec.Actor}
				if df := agent.ToolDiff(ev.Tool); df != "" {
					m.lastEditDiff[rec.Actor], m.lastEditAgent = df, rec.Actor
					e.diff = df // → a clickable diff link on this row (#7/#37)
				}
				m.pushEntry(e)
			case agent.EventTurnDone:
				a.status = "idle"
				if ev.Usage != nil {
					m.cost += ev.Usage.CostUSD
					a.cost += ev.Usage.CostUSD
				}
			case agent.EventError:
				m.addConversation(fmt.Sprintf("%s ⚠ %s", rec.Actor, ev.Text))
			}
		}
	case journal.KindHandover:
		if t, ok := rec.Data.(board.Task); ok {
			m.handovers = append(m.handovers, fmt.Sprintf("%s claimed %s — %q", t.Claimant, t.ID, t.Title))
		}
	case journal.KindSystem:
		if d, ok := rec.Data.(map[string]any); ok {
			m.applySystem(rec.Actor, d)
		}
	}
}

// applySystem folds a KindSystem record (a {"event": …} payload) into the model: agent/node
// lifecycle status and the operator-facing notices shown in the conversation.
func (m *Model) applySystem(actor string, d map[string]any) {
	switch d["event"] {
	case "reaction":
		kind, _ := d["kind"].(string)
		emoji := map[string]string{"up": "👍", "down": "👎", "reject": "❌"}[kind]
		who, _ := d["agent"].(string)
		if emoji != "" {
			m.addConversation(helpStyle.Render(fmt.Sprintf("%s reacted to %s", emoji, who)))
		}
	case "report_status":
		// Only agent self-reports affect the fleet (node-lifecycle records carry a node id as
		// actor, not an agent — they must not create a phantom fleet entry).
		if a := m.touchAgent(actor); a != nil {
			switch s, _ := d["status"].(string); s {
			case "blocked", "low_confidence":
				a.status = "blocked"
			case "done":
				a.status = "idle"
			default:
				a.status = "working"
			}
		}
	case "node_enrolled", "node_rejoined":
		// A node consumed the enrollment token → refresh the displayed (regenerated) one.
		if m.control != nil && m.control.CurrentToken != nil {
			m.token = m.control.CurrentToken()
		}
		// A node that drives an agent (reports a "family" cap) is on the bus the moment it
		// enrolls — surface it as online/idle right away instead of waiting for its first turn. A
		// proxy-only node (no family) gets no fleet entry, same as before.
		if capString(d["caps"], "family") != "" {
			if a := m.touchAgent(actor); a != nil {
				a.status = "idle"
			}
		}
	case "node_offline":
		// Heartbeats lapsed (node id == agent id). Mark an existing fleet entry offline;
		// don't create one (avoid a phantom for a node that never had an agent).
		if a := m.agents[actor]; a != nil {
			a.status = "offline"
		}
	case "node_online":
		if a := m.agents[actor]; a != nil && a.status == "offline" {
			a.status = "idle" // back in contact; real status follows on its next event
		}
	case "node_forgotten":
		// An ephemeral (token-joined) node disconnected — drop it from the fleet entirely.
		if _, ok := m.agents[actor]; ok {
			delete(m.agents, actor)
			for i, id := range m.agentOrder {
				if id == actor {
					m.agentOrder = append(m.agentOrder[:i], m.agentOrder[i+1:]...)
					break
				}
			}
			m.addConversation(helpStyle.Render("⊘ " + actor + " left (ephemeral node forgotten)"))
		}
	case "consult_opened":
		if id, _ := d["id"].(string); id != "" {
			m.addConversation(helpStyle.Render("✓ opened " + id + " (ephemeral) — talk to it with @" + id + " · /end " + id + " when done"))
		}
	case "consult_closed":
		if id, _ := d["id"].(string); id != "" {
			m.addConversation(helpStyle.Render("✓ closed " + id + " — gone (capture anything kept to the blackboard/tasks)"))
		}
	case "response_claimed":
		if thread, _ := d["thread"].(string); thread != "" {
			m.addConversation(helpStyle.Render("✋ " + actor + " claimed the team request " + thread + " — others stand down"))
		}
	case "facilitator_dispatch":
		to, _ := d["to"].(string)
		rule, _ := d["rule"].(string)
		if to == "" {
			m.addConversation(helpStyle.Render("⇢ facilitator: no agents available to take it"))
		} else {
			m.addConversation(helpStyle.Render("⇢ facilitator routed to " + to + " (" + rule + ")"))
		}
	case "facilitator_decision":
		// The facilitator's call on a stuck agent (waits stay silent).
		agentID, _ := d["agent"].(string)
		action, _ := d["action"].(string)
		msg, _ := d["message"].(string)
		reason, _ := d["reason"].(string)
		to, _ := d["to"].(string)
		switch action {
		case "escalate":
			m.addConversation(warnStyle.Render("⚑ facilitator needs you: " + agentID + " — " + reason))
		case "handoff":
			m.addConversation(helpStyle.Render("⚑ facilitator handed " + agentID + "'s problem to " + to + ": " + reason))
		case "hint", "unblock":
			m.addConversation(helpStyle.Render("⚑ facilitator → " + agentID + ": " + msg))
		}
	case "agent_sleeping":
		// Idle teardown (#28): the subprocess is gone; the fleet entry persists as sleeping
		// and the next directed message respawns it.
		if a := m.agents[actor]; a != nil {
			a.status = "sleeping"
		}
	case "agent_awake":
		if a := m.touchAgent(actor); a != nil && a.status == "sleeping" {
			a.status = "idle" // real status follows on its next event
		}
	case "agent_interrupted":
		// Stop cancelled an interruptible agent's turn in-band (stays awake, doesn't sleep).
		m.addConversation(helpStyle.Render("✋ " + actor + " interrupted — turn cancelled"))
	case "budget_exceeded":
		scope, _ := d["scope"].(string)
		spent, _ := d["spent"].(float64)
		agentID, _ := d["agent"].(string)
		if scope == "agent" && agentID != "" {
			if a := m.agents[agentID]; a != nil {
				a.overBudget = true
			}
			m.addConversation(warnStyle.Render(fmt.Sprintf("⚠ %s exceeded its budget ($%.2f) — interrupted", agentID, spent)))
		} else {
			m.addConversation(warnStyle.Render(fmt.Sprintf("⚠ fleet exceeded its budget ($%.2f) — all agents interrupted", spent)))
		}
	}
}

// highlightMentions styles @<id> tokens that name a known agent (or @all/@everyone) so mentions
// pop in any message. Restricted to known ids so it doesn't false-match @media/@param in prose/code.
func (m *Model) highlightMentions(s string) string {
	return mentionRe.ReplaceAllStringFunc(s, func(tok string) string {
		id := tok[1:]
		if _, ok := m.agents[id]; ok || id == "all" || id == "everyone" {
			return mentionStyle.Render(tok)
		}
		return tok
	})
}

// addConversation appends a plain (meta/system) line — no per-message affordances.
func (m *Model) addConversation(line string) { m.pushEntry(convEntry{text: line}) }

func (m *Model) pushEntry(e convEntry) {
	m.conv = append(m.conv, e)
	if len(m.conv) > 500 {
		m.conv = m.conv[len(m.conv)-500:]
	}
}

// capString reads a capability from a system record's "caps" value, which is a map[string]string
// when applied in-process but a map[string]any once it has round-tripped through JSON (remote TUI).
func capString(caps any, key string) string {
	switch c := caps.(type) {
	case map[string]string:
		return c[key]
	case map[string]any:
		s, _ := c[key].(string)
		return s
	}
	return ""
}

func (m *Model) touchAgent(id string) *agentState {
	if id == "" || id == "human" {
		return nil
	}
	if a, ok := m.agents[id]; ok {
		return a
	}
	a := &agentState{id: id, status: "idle"}
	m.agents[id] = a
	m.agentOrder = append(m.agentOrder, id)
	return a
}

func addrStr(a bus.Addr) string {
	switch a.Kind {
	case bus.ToBroadcast:
		return "all"
	case bus.ToTeam:
		return "team"
	case bus.ToFacilitator:
		return "facilitator"
	default:
		return string(a.Kind) + ":" + a.Value
	}
}

func (m *Model) View() tea.View {
	v := tea.NewView(m.composed())
	v.AltScreen = true
	v.MouseMode = tea.MouseModeCellMotion // mouse wheel scrolls the body / the diff modal (#37)
	// Request enhanced keyboard reporting (Kitty protocol) so shift+enter is distinguishable
	// where the terminal supports it.
	v.KeyboardEnhancements = tea.KeyboardEnhancements{ReportAlternateKeys: true}
	return v
}

// composed renders the screen, overlaying the diff modal on top when open via lipgloss compositing
// (Canvas + Layers) so the background stays visible around the centered box.
func (m *Model) composed() string {
	m.zones.reset()
	if m.diffOpen {
		// A centered modal dialog. (lipgloss v2's Canvas/Layer draws every layer at the origin —
		// Layer.X/Y are ignored there — so place the box directly instead.) No click zones while open.
		return lipgloss.Place(m.width, m.height, lipgloss.Center, lipgloss.Center, m.diffModalBox())
	}
	// Record click zones from the marked render, stripping the markers before display.
	return m.zones.scan(m.render())
}

// diffModalBox is the bordered modal: a title, the scrollable diff viewport, and a key hint.
func (m *Model) diffModalBox() string {
	head := activeTab.Render(truncate(m.diffTitle, m.diffVP.Width()))
	foot := helpStyle.Render("↑/↓ pgup/pgdn scroll · esc/q close")
	body := head + "\n" + m.diffVP.View() + "\n" + foot
	return lipgloss.NewStyle().
		Border(lipgloss.RoundedBorder()).
		BorderForeground(lipgloss.Color("4")).
		Background(lipgloss.Color("236")). // subtle raised panel vs. the backdrop
		Padding(0, 1).
		Render(body)
}

func (m *Model) render() string {
	var b strings.Builder

	b.WriteString(titleStyle.Render("avairy") + helpStyle.Render("  single-machine collaboration"))
	if m.deps.Project != "" {
		b.WriteString(helpStyle.Render("  ·  project: ") + titleStyle.Render(m.deps.Project))
	}
	b.WriteString("\n")

	controlLines := 0
	if m.control != nil {
		// Spread the control info over a few lines so long values (notably the web URL) stay fully
		// visible instead of being truncated off the end of one packed line.
		var ls []string
		ls = append(ls, fmt.Sprintf("control %s · bus %s", m.control.ControlURL, m.control.BusBase))
		// Under mTLS there's no enroll token (nodes join by client cert — see docs), so show
		// nothing. Otherwise show the token + node-join path.
		if !m.control.MTLSOnly {
			e := "enroll token: " + m.token
			if m.control.JoinFile != "" {
				e += " · node join: " + m.control.JoinFile
			}
			ls = append(ls, e)
		}
		if m.control.WebURL != "" {
			ls = append(ls, "web console: "+m.control.WebURL)
		}
		for _, l := range ls {
			b.WriteString(ctrlStyle.Render(truncate(l, m.width)) + "\n")
			controlLines++
		}
		if m.control.Warn != "" {
			b.WriteString(warnStyle.Render(truncate("⚠ "+m.control.Warn, m.width)) + "\n")
			controlLines++
		}
	}

	b.WriteString(m.tabBar() + "\n")
	b.WriteString(m.fleetLine() + "\n")
	b.WriteString(sep(m.width) + "\n")

	// Flatten entries into visual lines — an agent message can be multi-line, and the row
	// budget must count actual rows (else a multi-line message overflows and gets clipped).
	all := m.visualLines()
	// Reserve rows: title + tabs + fleet + 2 seps + selector + help (+1 slack) + control + input.
	avail := max(m.height-8-controlLines-inputHeight, 1)
	// Scrollback: m.scroll is lines above the bottom (0 = following the tail). Clamp to range here so
	// resizes / new content can't strand the viewport past the top.
	maxScroll := max(0, len(all)-avail)
	m.scroll = min(m.scroll, maxScroll)
	end := len(all) - m.scroll
	lines := all[max(0, end-avail):end]
	for _, l := range lines {
		b.WriteString(truncate(l, m.width) + "\n")
	}
	for i := len(lines); i < avail; i++ {
		b.WriteString("\n")
	}

	b.WriteString(sep(m.width) + "\n")
	b.WriteString(m.selectorLine() + "\n")
	b.WriteString(m.input.View() + "\n")
	if m.quitArmed {
		b.WriteString(warnStyle.Render("press ctrl+c again to quit"))
	} else if m.scroll > 0 {
		b.WriteString(warnStyle.Render("⇡ scrolled back — PgUp/PgDn: scroll · End: jump to latest"))
	} else {
		help := "tab: view · ctrl+t: recipient · enter: send · pgup/pgdn: scroll · esc: stop · ctrl+c ×2: quit"
		if m.tab == tabApprovals {
			help = "tab: view · ↑/↓ (j/k): select · y: allow · a: allow kind this session · n: deny · esc: stop · ctrl+c ×2: quit"
		}
		if m.tab == tabConflicts {
			pend := m.pendingConflicts()
			if m.conflictSel >= 0 && m.conflictSel < len(pend) && pend[m.conflictSel].Source == conflictSourceNodeStartup {
				help = "tab: view · ↑/↓ (j/k): select · r: resync (take canonical) · x: resolve (markers) · o: overview · ctrl+c ×2: quit"
			} else {
				help = "tab: view · ↑/↓ (j/k): select · m: I'll resolve · d: delegate to ‹" + m.selectedTarget() + "› (ctrl+t) · ctrl+c ×2: quit"
			}
		}
		if m.control != nil {
			help += " · ctrl+e: new enroll token"
		}
		b.WriteString(helpStyle.Render(help))
	}
	return b.String()
}

func (m *Model) tabBar() string {
	parts := make([]string, numTabs)
	for i, name := range tabNames {
		if i == tabApprovals {
			if n := len(m.pendingApprovals()); n > 0 {
				name = fmt.Sprintf("%s (%d)", name, n)
			}
		}
		if i == tabConflicts {
			if n := len(m.pendingConflicts()); n > 0 {
				name = fmt.Sprintf("%s (%d)", name, n)
			}
		}
		if i == m.tab {
			parts[i] = activeTab.Render(name)
		} else {
			parts[i] = dimTab.Render(name)
		}
		parts[i] = mark(fmt.Sprintf("tab:%d", i), parts[i]) // click a tab to switch (#37)
	}
	return strings.Join(parts, dimTab.Render("  |  "))
}

// elsewhere renders the other projects agent id also works in (" +web,docs"), or "".
func (m *Model) elsewhere(id string) string {
	if m.deps.AgentProjects == nil {
		return ""
	}
	var others []string
	for _, p := range m.deps.AgentProjects()[id] {
		if p != m.deps.Project {
			others = append(others, p)
		}
	}
	if len(others) == 0 {
		return ""
	}
	return helpStyle.Render(" +" + strings.Join(others, ","))
}

func (m *Model) fleetLine() string {
	if len(m.agentOrder) == 0 {
		return helpStyle.Render("fleet: (no agents yet)") + fmt.Sprintf("   cost $%.2f", m.cost)
	}
	var parts []string
	for _, id := range m.agentOrder {
		a := m.agents[id]
		dot := idleDot
		switch a.status {
		case "working":
			dot = m.spin.View() // animated spinner while working (like the web, #37)
		case "blocked":
			dot = blockedDot
		case "offline":
			dot = offlineDot
		case "sleeping":
			dot = sleepingDot
		}
		tag := ""
		if strings.HasPrefix(id, "consult-") {
			tag = helpStyle.Render("⟳") // ephemeral consult (#24)
		}
		spend := helpStyle.Render(fmt.Sprintf(" $%.2f", a.cost)) // per-agent spend (#26)
		if a.overBudget {
			spend = warnStyle.Render(fmt.Sprintf(" $%.2f⚠", a.cost)) // over budget
		}
		parts = append(parts, fmt.Sprintf("%s%s %s[%s]%s%s", tag, dot, id, a.status, spend, m.elsewhere(id)))
	}
	return "fleet: " + strings.Join(parts, "  ") + fmt.Sprintf("   cost $%.2f", m.cost)
}

// pageStep is how many rows PageUp/PageDown move — about half the visible body.
func (m *Model) pageStep() int { return max(1, (m.height-10)/2) }

// visualLines flattens the current tab's body entries into terminal rows (a multi-line message
// counts as its actual rows), so scroll math and clipping operate on real rows.
func (m *Model) visualLines() []string {
	var lines []string
	for _, e := range m.bodyLines() {
		lines = append(lines, strings.Split(e, "\n")...)
	}
	return lines
}

// bodyLines renders the rows for the active tab. Each non-trivial tab has its own builder.
func (m *Model) bodyLines() []string {
	switch m.tab {
	case tabHandovers:
		if len(m.handovers) == 0 {
			return []string{helpStyle.Render("(no handovers yet)")}
		}
		return m.handovers
	case tabApprovals:
		return m.approvalLines()
	case tabConflicts:
		return m.conflictLines()
	case tabTasks:
		return m.taskLines()
	case tabNotes:
		return m.noteLines()
	default:
		return m.convLines()
	}
}

// convLines renders the conversation entries into rows, appending a clickable affordance row (👍/👎/❌
// on an agent's recent utterances, a diff link on edits) where applicable (#37).
func (m *Model) convLines() []string {
	if len(m.conv) == 0 {
		return []string{helpStyle.Render("(no messages yet — type below to inject)")}
	}
	// Re-wrap markdown entries whose stored render was at a different width (e.g. backfilled before
	// the terminal size was known). Only touches markdown rows, and only when the width actually
	// changed, so steady-state rendering does no extra work.
	for i := range m.conv {
		if e := &m.conv[i]; e.md != "" && e.mdW != m.width {
			e.text = e.header + "\n" + m.highlightMentions(m.markdown(e.md))
			e.mdW = m.width
		}
	}
	// The last reactWindow utterances per agent get reaction buttons (mirrors the server limit).
	perAgent := map[string][]uint64{}
	for _, e := range m.conv {
		if e.reactable && e.agent != "" {
			perAgent[e.agent] = append(perAgent[e.agent], e.seq)
		}
	}
	recent := map[uint64]bool{}
	for _, seqs := range perAgent {
		for _, s := range seqs[max(0, len(seqs)-reactWindow):] {
			recent[s] = true
		}
	}
	var lines []string
	for i, e := range m.conv {
		if i > 0 {
			lines = append(lines, "") // a blank line between messages, so they read as distinct
		}
		lines = append(lines, e.text)
		if aff := m.affordanceLine(e, recent[e.seq]); aff != "" {
			lines = append(lines, aff)
		}
	}
	// A transient "typing" hint at the tail while agents are mid-answer (recomputed each render, so
	// it animates via the spinner and clears when they go idle).
	if working := m.workingAgents(); len(working) > 0 {
		verb := " is working…"
		if len(working) > 1 {
			verb = " are working…"
		}
		lines = append(lines, "", m.spin.View()+" "+helpStyle.Render(strings.Join(working, ", ")+verb))
	}
	return lines
}

// workingAgents lists the agents currently mid-turn, in fleet order.
func (m *Model) workingAgents() []string {
	var out []string
	for _, id := range m.agentOrder {
		if a := m.agents[id]; a != nil && a.status == "working" {
			out = append(out, id)
		}
	}
	return out
}

// affordanceLine builds the clickable row under a conversation entry (empty if it has none).
func (m *Model) affordanceLine(e convEntry, inWindow bool) string {
	var parts []string
	if e.reactable && inWindow {
		s := strconv.FormatUint(e.seq, 10)
		parts = append(parts, mark("react:up:"+s, "👍"), mark("react:down:"+s, "👎"), mark("react:reject:"+s, "❌"))
	}
	if e.diff != "" {
		parts = append(parts, mark("cdiff:"+strconv.FormatUint(e.seq, 10), clickBtn("diff")))
	}
	if len(parts) == 0 {
		return ""
	}
	return "   " + strings.Join(parts, " ")
}

func (m *Model) approvalLines() []string {
	pend := m.pendingApprovals()
	if len(pend) == 0 {
		return []string{helpStyle.Render("(no pending approvals — gated actions appear here for allow/deny)")}
	}
	if m.approvalSel >= len(pend) {
		m.approvalSel = len(pend) - 1
	}
	out := make([]string, 0, len(pend))
	for i, ap := range pend {
		marker := "  "
		if i == m.approvalSel {
			marker = activeTab.Render("▸ ")
		}
		line := fmt.Sprintf("%s%s wants [%s]: %s", marker, ap.AgentID, ap.Kind, ap.Summary)
		if ap.Reason != "" {
			line += helpStyle.Render("  — " + ap.Reason)
		}
		out = append(out, line)
		// A clickable button row (mouse parity with the keyboard y/a/n/d). Zones resolve to actions
		// in handleClick; keyboard shortcuts still work.
		btns := "   " + mark("ap:"+ap.ID+":allow", clickBtn("allow")) +
			" " + mark("ap:"+ap.ID+":sess", clickBtn("session")) +
			" " + mark("ap:"+ap.ID+":deny", clickBtn("deny"))
		if ap.Diff != "" {
			btns += " " + mark("ap:"+ap.ID+":diff", clickBtn("diff"))
		}
		out = append(out, btns)
	}
	return out
}

// clickBtn renders a small bracketed, clickable-looking button.
func clickBtn(label string) string {
	return lipgloss.NewStyle().Foreground(lipgloss.Color("4")).Render("[" + label + "]")
}

func (m *Model) conflictLines() []string {
	pend := m.pendingConflicts()
	if len(pend) == 0 {
		return []string{helpStyle.Render("(no conflicts — seed/git conflicts with no owning agent appear here to resolve or delegate)")}
	}
	if m.conflictSel >= len(pend) {
		m.conflictSel = len(pend) - 1
	}
	out := make([]string, 0, len(pend))
	for i, cf := range pend {
		marker := "  "
		if i == m.conflictSel {
			marker = activeTab.Render("▸ ")
		}
		if cf.Source == conflictSourceNodeStartup {
			out = append(out, fmt.Sprintf("%snode %s — startup conflict %s", marker, cf.Path, helpStyle.Render("(r: resync · x: resolve · o: overview)")))
			if m.conflictExp[cf.ID] && cf.Detail != "" {
				for _, dl := range strings.Split(cf.Detail, "\n") {
					out = append(out, helpStyle.Render("      "+dl))
				}
			}
			continue
		}
		line := fmt.Sprintf("%s%s (hub v%d, %s) — has git-style markers; edit to resolve", marker, cf.Path, cf.HubVersion, cf.Source)
		if cf.Detail != "" {
			line += helpStyle.Render("  — " + cf.Detail)
		}
		out = append(out, line)
	}
	return out
}

func (m *Model) taskLines() []string {
	var tasks []board.Task
	if m.deps.Tasks != nil {
		tasks = m.deps.Tasks()
	}
	if len(tasks) == 0 {
		return []string{helpStyle.Render("(no tasks yet)")}
	}
	out := make([]string, 0, len(tasks))
	for _, t := range tasks {
		claim := t.Claimant
		if claim == "" {
			claim = "-"
		}
		out = append(out, fmt.Sprintf("%s [%s] %q  requires=%v  claimant=%s", t.ID, t.State, t.Title, t.Requires, claim))
	}
	return out
}

func (m *Model) noteLines() []string {
	var notes []board.Note
	if m.deps.Notes != nil {
		notes = m.deps.Notes()
	}
	if len(notes) == 0 {
		return []string{helpStyle.Render("(blackboard empty — agents write durable shared memory here via note(key, text))")}
	}
	out := make([]string, 0, len(notes)*2)
	for _, n := range notes {
		out = append(out, fmt.Sprintf("%s %s", titleStyle.Render(n.Key), helpStyle.Render("· "+n.Author)))
		out = append(out, "  "+n.Text)
	}
	return out
}

func sep(w int) string {
	if w < 1 {
		w = 1
	}
	return sepStyle.Render(strings.Repeat("─", w))
}

func truncate(s string, w int) string {
	if w <= 0 || lipgloss.Width(s) <= w {
		return s
	}
	return s[:max(0, w-1)] + "…"
}

// Run starts the TUI against the live core services. It blocks until the user quits.
// (Alt-screen is requested per-View in v2; see View().)
func Run(deps Deps) error {
	_, err := RunSwitch(deps)
	return err
}

// RunSwitch runs the console like Run, and also returns the project the operator switched to with
// /project <id> ("" when they quit) — the caller reopens the console on that project.
func RunSwitch(deps Deps) (string, error) {
	p := tea.NewProgram(NewModel(deps))
	final, err := p.Run()
	if fm, ok := final.(*Model); ok && err == nil {
		return fm.switchTo, nil
	}
	return "", err
}
