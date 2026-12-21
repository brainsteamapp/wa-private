package main

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/charmbracelet/bubbles/textinput"
	"github.com/charmbracelet/bubbles/viewport"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"go.mau.fi/whatsmeow/types"
)

// refreshMsg is sent by WhatsApp event handlers whenever app state changes.
type refreshMsg struct{}

// quitMsg ends the UI after a background action (e.g. /logout).
type quitMsg struct{}

type focus int

const (
	focusInput focus = iota
	focusList
)

const sidebarWidth = 30

var (
	accent      = lipgloss.Color("42")
	dim         = lipgloss.Color("245")
	headerStyle = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("230")).Background(lipgloss.Color("29")).Padding(0, 1)
	paneStyle   = lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).BorderForeground(dim)
	activePane  = paneStyle.BorderForeground(accent)
	selStyle    = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("0")).Background(accent)
	openStyle   = lipgloss.NewStyle().Bold(true).Foreground(accent)
	dimStyle    = lipgloss.NewStyle().Foreground(dim)
	meStyle     = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("39"))
	themStyle   = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("214"))
	unreadStyle = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("0")).Background(lipgloss.Color("214")).Padding(0, 1)
)

const helpText = `Keys
  Tab          switch focus between the chat list and the input
  ↑/↓  j/k     move in the chat list, Home/End or g/G jump (Enter opens)
  PgUp/PgDn    scroll messages
  Esc          close the open chat (back to this log)
  Ctrl+C       quit

Commands (type in the input)
  /open <number|group>  open a chat: phone number (international format),
                        group name (or a unique part of it), or JID
  /groups               list your groups
  /send <number> <msg>  send without switching chats
  /close                close the open chat
  /harden               set server-side privacy settings to the strictest values
  /logout               unlink this device and wipe the local session
  /quit                 exit
  /help                 show this

Nothing you see here is written to disk. Read receipts and typing
indicators are never sent.`

type model struct {
	a        *app
	ctx      context.Context
	width    int
	height   int
	vp       viewport.Model
	input    textinput.Model
	focus    focus
	selJID   types.JID // highlighted chat in the list (by identity, so re-sorting doesn't move it)
	listTop  int       // first visible row of the chat list
	lastOpen string    // to detect chat switches (for scrolling to the bottom)
}

func (a *app) runTUI(ctx context.Context) error {
	ti := textinput.New()
	ti.Placeholder = "message, or /help"
	ti.Prompt = "› "
	ti.CharLimit = 4096
	ti.Focus()

	m := &model{a: a, ctx: ctx, input: ti, vp: viewport.New(0, 0)}
	a.logf("Privacy defaults: no read receipts, no typing, no presence, no history, no media.")

	p := tea.NewProgram(m, tea.WithAltScreen(), tea.WithContext(ctx))
	a.mu.Lock()
	a.prog = p
	a.mu.Unlock()

	_, err := p.Run()
	if err == tea.ErrProgramKilled && ctx.Err() != nil {
		return nil // Ctrl+C / SIGTERM via context
	}
	return err
}

func (m *model) Init() tea.Cmd { return textinput.Blink }

// sortedChats returns chats newest first. Caller must hold a.mu.
func (m *model) sortedChats() []*chatState {
	list := make([]*chatState, 0, len(m.a.chats))
	for _, c := range m.a.chats {
		list = append(list, c)
	}
	sort.Slice(list, func(i, j int) bool {
		// Active chats first (newest on top), then quiet ones alphabetically.
		if !list[i].last.Equal(list[j].last) {
			return list[i].last.After(list[j].last)
		}
		ni, nj := strings.ToLower(list[i].name), strings.ToLower(list[j].name)
		if ni != nj {
			return ni < nj
		}
		return list[i].jid.String() < list[j].jid.String()
	})
	return list
}

func (m *model) openChat(j types.JID) {
	m.a.mu.Lock()
	m.a.active = j
	m.a.chat(j).unread = 0
	m.a.mu.Unlock()
	m.selJID = j
}

func (m *model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	var cmds []tea.Cmd

	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
		m.layout()

	case refreshMsg:
		// state changed; re-render below

	case quitMsg:
		return m, tea.Quit

	case tea.KeyMsg:
		switch msg.String() {
		case "ctrl+c":
			return m, tea.Quit
		case "tab", "shift+tab":
			if m.focus == focusInput {
				m.focus = focusList
				m.input.Blur()
			} else {
				m.focus = focusInput
				cmds = append(cmds, m.input.Focus())
			}
			return m, tea.Batch(cmds...)
		case "esc":
			m.a.mu.Lock()
			m.a.active = types.EmptyJID
			m.a.mu.Unlock()
		case "pgup", "pgdown":
			var cmd tea.Cmd
			m.vp, cmd = m.vp.Update(msg)
			return m, cmd
		}

		if m.focus == focusList {
			m.a.mu.Lock()
			var jids []types.JID
			for _, c := range m.sortedChats() {
				jids = append(jids, c.jid)
			}
			m.a.mu.Unlock()
			idx := indexOf(jids, m.selJID)
			switch msg.String() {
			case "up", "k":
				idx--
			case "down", "j":
				idx++
			case "home", "g":
				idx = 0
			case "end", "G":
				idx = len(jids) - 1
			}
			if len(jids) > 0 {
				idx = min(max(idx, 0), len(jids)-1)
				m.selJID = jids[idx]
			}
			if msg.String() == "enter" {
				if len(jids) > 0 {
					m.openChat(m.selJID)
					m.focus = focusInput
					cmds = append(cmds, m.input.Focus())
				}
			}
			break
		}

		if msg.String() == "enter" {
			line := strings.TrimSpace(m.input.Value())
			m.input.SetValue("")
			if cmd := m.submit(line); cmd != nil {
				cmds = append(cmds, cmd)
			}
			break
		}
		var cmd tea.Cmd
		m.input, cmd = m.input.Update(msg)
		cmds = append(cmds, cmd)

	default:
		var cmd tea.Cmd
		m.input, cmd = m.input.Update(msg)
		cmds = append(cmds, cmd)
	}

	m.renderMessages()
	return m, tea.Batch(cmds...)
}

// submit handles a line typed into the input. Network work runs in a tea.Cmd
// so the UI never blocks.
func (m *model) submit(line string) tea.Cmd {
	if line == "" {
		return nil
	}
	a := m.a
	if !strings.HasPrefix(line, "/") {
		a.mu.Lock()
		to := a.active
		a.mu.Unlock()
		if to.IsEmpty() {
			a.logf("No chat open. Pick one with Tab, or /open <number>.")
			return nil
		}
		return func() tea.Msg { a.send(m.ctx, to, line); return refreshMsg{} }
	}

	cmd, rest, _ := strings.Cut(line, " ")
	rest = strings.TrimSpace(rest)
	switch cmd {
	case "/help":
		a.mu.Lock()
		a.active = types.EmptyJID
		a.mu.Unlock()
		a.rawlog(strings.Split(helpText, "\n")...)
	case "/quit", "/exit":
		return tea.Quit
	case "/open":
		j, err := a.resolveTarget(rest)
		if err != nil {
			a.logf("%v", err)
			return nil
		}
		if j.Server == types.GroupServer {
			a.lookupGroup(j)
		}
		m.openChat(j)
	case "/groups":
		a.mu.Lock()
		a.active = types.EmptyJID
		a.mu.Unlock()
		list := a.groupList()
		if len(list) == 0 {
			a.logf("No group names loaded (yet).")
		} else {
			a.logf("Your groups (open one with /open <name>):")
			a.rawlog(list...)
		}
	case "/close":
		a.mu.Lock()
		a.active = types.EmptyJID
		a.mu.Unlock()
	case "/send":
		target, text, ok := strings.Cut(rest, " ")
		text = strings.TrimSpace(text)
		if !ok || text == "" {
			a.logf("usage: /send <number> <message>")
			return nil
		}
		j, err := a.resolveTarget(target)
		if err != nil {
			a.logf("%v", err)
			return nil
		}
		return func() tea.Msg { a.send(m.ctx, j, text); return refreshMsg{} }
	case "/harden":
		a.logf("Applying strict privacy settings…")
		return func() tea.Msg { a.harden(m.ctx); return refreshMsg{} }
	case "/logout":
		return func() tea.Msg {
			if err := a.cli.Logout(m.ctx); err != nil {
				a.logf("Logout failed: %v", err)
				return refreshMsg{}
			}
			return quitMsg{}
		}
	default:
		a.logf("Unknown command %s. /help lists them.", cmd)
	}
	return nil
}

// rawlog adds untimestamped lines to the system log.
func (a *app) rawlog(lines ...string) {
	a.mu.Lock()
	a.syslog = append(a.syslog, lines...)
	if len(a.syslog) > maxSyslog {
		a.syslog = a.syslog[len(a.syslog)-maxSyslog:]
	}
	a.mu.Unlock()
	a.refresh()
}

func (m *model) layout() {
	// header(1) + panes(border 2) + input pane(3) ; sidebar/messages share the middle.
	bodyH := m.height - 1 - 3 - 2
	if bodyH < 3 {
		bodyH = 3
	}
	m.vp.Width = max(10, m.width-sidebarWidth-2) // each pane adds a 2-col border
	m.vp.Height = bodyH
	m.input.Width = max(10, m.width-6)
}

// renderMessages refreshes the viewport for the open chat (or the system log).
func (m *model) renderMessages() {
	a := m.a
	a.mu.Lock()
	var lines []string
	key := ""
	w := m.vp.Width
	if c, ok := a.chats[a.active]; ok && !a.active.IsEmpty() {
		key = c.jid.String()
		c.unread = 0
		for _, l := range c.messages {
			name := themStyle.Render(l.who)
			if l.fromMe {
				name = meStyle.Render(l.who)
			}
			head := dimStyle.Render(l.at.Local().Format("15:04")) + " " + name
			body := lipgloss.NewStyle().Width(w).PaddingLeft(2).Render(l.text)
			lines = append(lines, head, body)
		}
		if len(c.messages) == 0 {
			lines = append(lines, dimStyle.Render("No messages yet this session. History is never loaded."))
		}
	} else {
		for _, l := range a.syslog {
			lines = append(lines, lipgloss.NewStyle().Width(w).Render(l))
		}
	}
	a.mu.Unlock()

	atBottom := m.vp.AtBottom()
	m.vp.SetContent(strings.Join(lines, "\n"))
	if atBottom || key != m.lastOpen {
		m.vp.GotoBottom()
	}
	m.lastOpen = key
}

func (m *model) View() string {
	if m.width == 0 {
		return "starting…"
	}
	a := m.a
	a.mu.Lock()
	// Snapshot everything we render while holding the lock.
	type rowData struct {
		jid    types.JID
		name   string
		unread int
		quiet  bool
	}
	var chats []rowData
	for _, c := range m.sortedChats() {
		chats = append(chats, rowData{c.jid, c.name, c.unread, c.last.IsZero()})
	}
	active := a.active
	title := "System log"
	if c, ok := a.chats[active]; ok && !active.IsEmpty() {
		title = c.name
		if c.jid.Server == types.GroupServer {
			title += "  " + dimStyle.Render("group")
		} else if c.name != c.jid.User {
			title += "  " + dimStyle.Render(c.jid.User)
		}
	}
	a.mu.Unlock()

	// Keep the highlighted chat inside the visible window of the list.
	sel := -1
	for i, c := range chats {
		if c.jid == m.selJID {
			sel = i
		}
	}
	if sel < 0 && len(chats) > 0 {
		sel = 0
		m.selJID = chats[0].jid
	}
	h := m.vp.Height
	if sel >= 0 {
		if sel < m.listTop {
			m.listTop = sel
		} else if sel >= m.listTop+h {
			m.listTop = sel - h + 1
		}
	}
	m.listTop = min(max(m.listTop, 0), max(0, len(chats)-h))

	// Sidebar
	inner := sidebarWidth - 2
	var rows []string
	if len(chats) == 0 {
		rows = append(rows, dimStyle.Render("No chats yet.\nIncoming messages\nappear here, or\n/open <number>."))
	}
	for i := m.listTop; i < len(chats) && i < m.listTop+h; i++ {
		c := chats[i]
		label := truncate(c.name, inner-6)
		badge := ""
		if c.unread > 0 {
			badge = unreadStyle.Render(fmt.Sprint(c.unread))
		}
		gap := max(1, inner-lipgloss.Width(label)-lipgloss.Width(badge))
		row := label + strings.Repeat(" ", gap) + badge
		switch {
		case i == sel && m.focus == focusList:
			row = selStyle.Width(inner).Render(label + strings.Repeat(" ", gap) + fmt.Sprint(nonZero(c.unread)))
		case c.jid == active:
			row = openStyle.Render(label) + strings.Repeat(" ", gap) + badge
		case c.quiet:
			row = dimStyle.Render(label) // no activity this session
		}
		rows = append(rows, row)
	}
	listStyle := paneStyle
	if m.focus == focusList {
		listStyle = activePane
	}
	sidebar := listStyle.Width(inner).Height(m.vp.Height).Render(
		lipgloss.NewStyle().MaxHeight(m.vp.Height).Render(strings.Join(rows, "\n")))

	msgPane := paneStyle.Width(m.vp.Width).Height(m.vp.Height).Render(m.vp.View())

	inputStyle := paneStyle
	if m.focus == focusInput {
		inputStyle = activePane
	}
	input := inputStyle.Width(m.width - 2).Render(m.input.View())

	header := headerStyle.Width(m.width).Render(
		truncate("wa-private · "+title, m.width-2))

	return lipgloss.JoinVertical(lipgloss.Left,
		header,
		lipgloss.JoinHorizontal(lipgloss.Top, sidebar, msgPane),
		input,
	)
}

func nonZero(n int) string {
	if n == 0 {
		return ""
	}
	return fmt.Sprint(n)
}

func truncate(s string, n int) string {
	if n <= 1 {
		return ""
	}
	if lipgloss.Width(s) <= n {
		return s
	}
	r := []rune(s)
	for len(r) > 0 && lipgloss.Width(string(r)) > n-1 {
		r = r[:len(r)-1]
	}
	return string(r) + "…"
}

func indexOf(list []types.JID, j types.JID) int {
	for i, x := range list {
		if x == j {
			return i
		}
	}
	return 0
}
