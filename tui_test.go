package main

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/bubbles/textinput"
	"github.com/charmbracelet/bubbles/viewport"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

func fakeModel(t *testing.T) (*model, *app) {
	t.Helper()
	a := &app{chats: map[types.JID]*chatState{},
		groupNames: map[types.JID]string{}, groupLookups: map[types.JID]bool{}}
	now := time.Date(2026, 12, 21, 14, 0, 0, 0, time.Local)
	alice := types.NewJID("491701234567", types.DefaultUserServer)
	bob := types.NewJID("14155550123", types.DefaultUserServer)
	a.mu.Lock()
	ca := a.chat(alice)
	ca.name = "Alice"
	ca.last = now
	ca.add(chatLine{at: now.Add(-2 * time.Minute), who: "Alice", text: "Are we still on for tonight?"})
	ca.add(chatLine{at: now.Add(-time.Minute), who: "me", fromMe: true, text: "Yes! " + strings.Repeat("This is a long line that has to wrap inside the message pane. ", 3)})
	cb := a.chat(bob)
	cb.name = "Bob with a really long display name here"
	cb.last = now.Add(-time.Hour)
	cb.unread = 3
	a.mu.Unlock()

	ti := textinput.New()
	ti.Prompt = "› "
	ti.Focus()
	m := &model{a: a, ctx: context.Background(), input: ti, vp: viewport.New(0, 0)}
	m.Update(tea.WindowSizeMsg{Width: 90, Height: 20})
	m.openChat(alice)
	m.Update(refreshMsg{})
	return m, a
}

func checkFits(t *testing.T, view string, w, h int) {
	t.Helper()
	lines := strings.Split(view, "\n")
	if len(lines) != h {
		t.Errorf("view has %d lines, want %d", len(lines), h)
	}
	for i, l := range lines {
		if lw := lipgloss.Width(l); lw > w {
			t.Errorf("line %d is %d cols wide, max %d", i, lw, w)
		}
	}
}

func TestViewFitsAndRenders(t *testing.T) {
	m, _ := fakeModel(t)
	v := m.View()
	checkFits(t, v, 90, 20)
	for _, want := range []string{"Alice", "Are we still on", "Bob with", "3"} {
		if !strings.Contains(v, want) {
			t.Errorf("view missing %q", want)
		}
	}
	if os.Getenv("SHOW") != "" {
		fmt.Println(v)
	}
}

func TestFocusSwitchAndSystemLog(t *testing.T) {
	m, a := fakeModel(t)
	m.Update(tea.KeyMsg{Type: tea.KeyTab})
	if m.focus != focusList {
		t.Fatal("tab should focus the chat list")
	}
	m.Update(tea.KeyMsg{Type: tea.KeyDown})
	m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	a.mu.Lock()
	active, unread := a.active, a.chats[a.active].unread
	a.mu.Unlock()
	if active.User != "14155550123" || unread != 0 {
		t.Fatalf("enter should open Bob and clear unread; got %s unread=%d", active, unread)
	}
	m.Update(tea.KeyMsg{Type: tea.KeyEsc})
	m.submit("/help")
	m.Update(refreshMsg{})
	v := m.View()
	checkFits(t, v, 90, 20)
	if !strings.Contains(v, "System log") {
		t.Error("esc should return to the system log")
	}
}

func TestConcurrentEventsAndRender(t *testing.T) {
	m, a := fakeModel(t)
	done := make(chan struct{})
	go func() {
		for i := 0; i < 200; i++ {
			a.logf("event %d", i)
			a.rawlog("raw")
			a.mu.Lock()
			a.chat(types.NewJID(fmt.Sprint(1000+i%7), types.DefaultUserServer)).unread++
			a.mu.Unlock()
		}
		close(done)
	}()
	for i := 0; i < 200; i++ {
		m.Update(refreshMsg{})
		_ = m.View()
	}
	<-done
}

func TestGroupNames(t *testing.T) {
	m, a := fakeModel(t)
	family := types.NewJID("120363000000000001", types.GroupServer)
	work := types.NewJID("120363000000000002", types.GroupServer)
	work2 := types.NewJID("120363000000000003", types.GroupServer)

	// A group chat seen before its name is known shows a placeholder...
	a.mu.Lock()
	a.chat(family).last = time.Now()
	a.mu.Unlock()
	if !strings.Contains(m.View(), "(group)") {
		t.Error("unnamed group should show a placeholder")
	}
	// ...and picks up the name when it arrives (JoinedGroup / GetGroupInfo / GetJoinedGroups).
	a.handleEvent(&events.JoinedGroup{GroupInfo: types.GroupInfo{JID: family, GroupName: types.GroupName{Name: "Family 🏡"}}})
	a.setGroupName(work, "Work: Platform team")
	a.setGroupName(work2, "Work: Hiring")
	m.Update(refreshMsg{})
	if v := m.View(); !strings.Contains(v, "Family 🏡") {
		t.Errorf("sidebar should show the group name:\n%s", v)
	}

	// A chat created after the name is known uses it straight away.
	a.mu.Lock()
	if got := a.chat(work).name; got != "Work: Platform team" {
		t.Errorf("new chat name = %q", got)
	}
	a.mu.Unlock()

	// Renames are followed live.
	a.handleEvent(&events.GroupInfo{JID: family, Name: &types.GroupName{Name: "Family (renamed)"}})
	a.mu.Lock()
	if got := a.chats[family].name; got != "Family (renamed)" {
		t.Errorf("rename not applied, got %q", got)
	}
	a.mu.Unlock()

	// /open by name: exact, unique substring, ambiguous, unknown, and numbers still work.
	cases := []struct {
		in      string
		want    types.JID
		wantErr string
	}{
		{"family (renamed)", family, ""},
		{"platform", work, ""},
		{"work", types.EmptyJID, "matches several groups"},
		{"nonexistent", types.EmptyJID, "not a phone number or a known group"},
		{"+49 170 1234567", types.NewJID("491701234567", types.DefaultUserServer), ""},
		{work2.String(), work2, ""},
	}
	for _, c := range cases {
		got, err := a.resolveTarget(c.in)
		if c.wantErr != "" {
			if err == nil || !strings.Contains(err.Error(), c.wantErr) {
				t.Errorf("resolveTarget(%q) err = %v, want %q", c.in, err, c.wantErr)
			}
			continue
		}
		if err != nil || got != c.want {
			t.Errorf("resolveTarget(%q) = %v, %v; want %v", c.in, got, err, c.want)
		}
	}

	// /groups lists names alphabetically in the system log; the group title shows "group".
	m.submit("/groups")
	m.Update(refreshMsg{})
	v := m.View()
	checkFits(t, v, 90, 20)
	iF, iH := strings.Index(v, "Family (renamed)"), strings.Index(v, "Work: Hiring")
	if iF < 0 || iH < 0 || iF > iH {
		t.Errorf("/groups should list groups sorted by name:\n%s", v)
	}
	m.submit("/open platform")
	m.Update(refreshMsg{})
	if v := m.View(); !strings.Contains(v, "Work: Platform team  group") {
		t.Errorf("title should show the group name:\n%s", v)
	}
	if os.Getenv("SHOW") != "" {
		m.submit("/groups")
		m.Update(refreshMsg{})
		fmt.Println(m.View())
	}
}

func TestJoinedGroupsListAndScroll(t *testing.T) {
	m, a := fakeModel(t)
	g := func(i int) types.JID { return types.NewJID(fmt.Sprintf("1203630000%08d", i), types.GroupServer) }

	// 40 joined groups with no activity, plus one community parent that must be skipped.
	for i := 0; i < 40; i++ {
		a.handleEvent(&events.JoinedGroup{GroupInfo: types.GroupInfo{JID: g(i), GroupName: types.GroupName{Name: fmt.Sprintf("Group %02d", i)}}})
	}
	a.handleEvent(&events.JoinedGroup{GroupInfo: types.GroupInfo{JID: g(99), GroupName: types.GroupName{Name: "Community"}, GroupParent: types.GroupParent{IsParent: true}}})
	a.mu.Lock()
	if _, ok := a.chats[g(99)]; ok {
		t.Error("community parent should not be listed")
	}
	order := m.sortedChats()
	a.mu.Unlock()
	// Chats with activity first (Alice, Bob), then quiet groups alphabetically.
	if order[0].name != "Alice" || order[2].name != "Group 00" || order[41].name != "Group 39" {
		t.Errorf("bad order: %q %q %q", order[0].name, order[2].name, order[41].name)
	}

	// Walk to the bottom of the list: the highlight must stay visible and the view must still fit.
	m.Update(tea.KeyMsg{Type: tea.KeyTab})
	for i := 0; i < 45; i++ {
		m.Update(tea.KeyMsg{Type: tea.KeyDown})
	}
	v := m.View()
	checkFits(t, v, 90, 20)
	if m.selJID != g(39) || !strings.Contains(v, "Group 39") {
		t.Errorf("bottom of list not visible / selected (sel=%v):\n%s", m.selJID, v)
	}
	if strings.Contains(v, "│Alice ") {
		t.Error("list should have scrolled past the top entries")
	}
	m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("g")})
	if v := m.View(); m.selJID.User != "491701234567" || !strings.Contains(v, "│Alice ") {
		t.Error("g should jump back to the top")
	}

	// Highlight follows the chat, not the row, when a message re-sorts the list.
	m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("G")})
	a.mu.Lock()
	a.chat(g(39)).last = time.Now().Add(time.Hour)
	a.mu.Unlock()
	m.Update(refreshMsg{})
	if v := m.View(); m.selJID != g(39) || !strings.Contains(v, "Group 39") {
		t.Error("selection should stay on the same chat after re-sorting")
	}

	// Leaving/deleting a group removes it and closes it if it was open.
	m.openChat(g(5))
	a.handleEvent(&events.GroupInfo{JID: g(5), Delete: &types.GroupDelete{}})
	a.mu.Lock()
	_, still := a.chats[g(5)]
	active := a.active
	a.mu.Unlock()
	if still || !active.IsEmpty() {
		t.Error("deleted group should be removed and closed")
	}
	checkFits(t, m.View(), 90, 20)
	if os.Getenv("SHOW") != "" {
		m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("g")})
		fmt.Println(m.View())
	}
}

func TestRenderWhileChatsChange(t *testing.T) {
	m, a := fakeModel(t)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 300; i++ {
			a.mu.Lock()
			for _, c := range a.chats {
				c.unread++
				c.name = fmt.Sprint("renamed ", i)
				c.last = time.Now()
			}
			a.mu.Unlock()
			a.setGroupName(types.NewJID(fmt.Sprint(5000+i%5), types.GroupServer), fmt.Sprint("g", i))
		}
	}()
	for i := 0; i < 300; i++ {
		_ = m.View()
		m.Update(tea.KeyMsg{Type: tea.KeyDown})
	}
	<-done
}
