// wa-private: a minimal, privacy-first WhatsApp terminal client.
//
// Design rules:
//   - Nothing is sent to anyone but WhatsApp's own servers (no analytics, no
//     crash reporting, no update checks, no third-party link previews).
//   - Message contents are never written to disk: they live in memory only.
//     The only file on disk is the session/key store (mode 0600).
//   - Read receipts, typing indicators and "online" presence are never sent.
//   - Media is never downloaded automatically.
//   - Chat history from the phone is not requested or stored.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/mdp/qrterminal/v3"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waCompanionReg"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/store/sqlstore"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
	"google.golang.org/protobuf/proto"
	_ "modernc.org/sqlite" // pure-Go SQLite, no cgo
)

type chatLine struct {
	at     time.Time
	who    string
	text   string
	fromMe bool
}

type chatState struct {
	jid      types.JID
	name     string
	last     time.Time
	unread   int
	messages []chatLine // in-memory only, capped
}

// app holds all client state. The TUI reads it under mu; WhatsApp events write it.
type app struct {
	cli    *whatsmeow.Client
	mu     sync.Mutex
	chats  map[types.JID]*chatState
	active types.JID
	syslog []string // status/system lines, memory only
	prog   *tea.Program

	groupNames   map[types.JID]string // memory only
	groupLookups map[types.JID]bool   // groups already asked about, to query each once
}

const (
	maxMessagesPerChat = 200
	maxSyslog          = 100
)

func main() {
	home, _ := os.UserHomeDir()
	dataDir := flag.String("data", filepath.Join(home, ".wa-private"), "directory for the session store")
	proxy := flag.String("proxy", "", "route all traffic through a proxy, e.g. socks5://127.0.0.1:9050 (Tor)")
	debug := flag.Bool("debug", false, "print protocol logs to stderr (never written to disk; garbles the TUI)")
	flag.Parse()

	if err := run(*dataDir, *proxy, *debug); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func run(dataDir, proxy string, debug bool) error {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return err
	}
	_ = os.Chmod(dataDir, 0o700)
	dbPath := filepath.Join(dataDir, "session.db")

	// Present as a generic desktop companion and ask for no history at all.
	store.SetOSInfo("Linux", [3]uint32{0, 1, 0})
	store.DeviceProps.PlatformType = waCompanionReg.DeviceProps_DESKTOP.Enum()
	store.DeviceProps.RequireFullSync = proto.Bool(false)
	store.DeviceProps.HistorySyncConfig = &waCompanionReg.DeviceProps_HistorySyncConfig{
		FullSyncDaysLimit:   proto.Uint32(0),
		FullSyncSizeMbLimit: proto.Uint32(0),
		StorageQuotaMb:      proto.Uint32(0),
	}

	logger := waLog.Noop
	if debug {
		logger = waLog.Stdout("wa", "DEBUG", true)
	}

	container, err := sqlstore.New(ctx, "sqlite",
		"file:"+dbPath+"?_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)&_pragma=secure_delete(1)", logger)
	if err != nil {
		return fmt.Errorf("open store: %w", err)
	}
	_ = os.Chmod(dbPath, 0o600)

	device, err := container.GetFirstDevice(ctx)
	if err != nil {
		return fmt.Errorf("load device: %w", err)
	}

	cli := whatsmeow.NewClient(device, logger)
	// We don't want the phone's history pushed to us; drop it without downloading.
	cli.ManualHistorySyncDownload = true

	if proxy != "" {
		if err := cli.SetProxyAddress(proxy); err != nil {
			return fmt.Errorf("proxy: %w", err)
		}
	}

	a := &app{cli: cli, chats: map[types.JID]*chatState{},
		groupNames: map[types.JID]string{}, groupLookups: map[types.JID]bool{}}
	cli.AddEventHandler(a.handleEvent)

	// Pairing happens in the plain terminal, before the full-screen UI starts.
	if cli.Store.ID == nil {
		if err := pair(ctx, cli); err != nil {
			return err
		}
	} else if err := cli.Connect(); err != nil {
		return fmt.Errorf("connect: %w", err)
	}
	defer cli.Disconnect()

	a.logf("Connected. Type /help for commands.")
	return a.runTUI(ctx)
}

func pair(ctx context.Context, cli *whatsmeow.Client) error {
	qrChan, err := cli.GetQRChannel(ctx)
	if err != nil {
		return err
	}
	if err := cli.Connect(); err != nil {
		return fmt.Errorf("connect: %w", err)
	}
	fmt.Println("Scan this with WhatsApp on your phone: Settings → Linked devices → Link a device")
	for evt := range qrChan {
		switch evt.Event {
		case "code":
			qrterminal.GenerateHalfBlock(evt.Code, qrterminal.L, os.Stdout)
		case "success":
			fmt.Println("Linked.")
			return nil
		case "timeout":
			return errors.New("pairing timed out; run again")
		default:
			if evt.Error != nil {
				return fmt.Errorf("pairing: %w", evt.Error)
			}
		}
	}
	return errors.New("pairing aborted")
}

// refresh tells the UI that state changed. Safe to call from any goroutine.
func (a *app) refresh() {
	a.mu.Lock()
	p := a.prog
	a.mu.Unlock()
	if p != nil {
		go p.Send(refreshMsg{})
	}
}

// logf appends a line to the in-memory system log shown when no chat is open.
func (a *app) logf(format string, args ...any) {
	line := time.Now().Format("15:04") + "  " + fmt.Sprintf(format, args...)
	a.mu.Lock()
	a.syslog = append(a.syslog, line)
	if len(a.syslog) > maxSyslog {
		a.syslog = a.syslog[len(a.syslog)-maxSyslog:]
	}
	a.mu.Unlock()
	a.refresh()
}

func (a *app) handleEvent(evt any) {
	switch v := evt.(type) {
	case *events.Connected:
		// Never appear online. (Server-side "online" visibility is set by /harden.)
		_ = a.cli.SendPresence(context.Background(), types.PresenceUnavailable)
		a.logf("Connected (presence: unavailable).")
		go a.loadGroups()
	case *events.HistorySync:
		// Intentionally ignored: no history is downloaded or kept.
	case *events.Message:
		a.onMessage(v)
	case *events.JoinedGroup:
		if !v.IsParent {
			a.mu.Lock()
			a.chat(v.JID)
			a.applyGroupName(v.JID, v.Name)
			a.mu.Unlock()
			a.logf("Added to group %q.", v.Name)
		}
	case *events.GroupInfo:
		if v.Delete != nil || a.includesMe(v.Leave) {
			a.removeGroup(v.JID)
			break
		}
		if v.Name != nil {
			a.setGroupName(v.JID, v.Name.Name)
		}
	case *events.LoggedOut:
		a.logf("This device was unlinked from your phone. Quit, delete the session store and re-pair.")
	case *events.Disconnected:
		a.logf("Disconnected; reconnecting…")
	}
}

func (a *app) onMessage(m *events.Message) {
	text := describe(m.Message)
	if text == "" {
		return // reactions, protocol messages, etc.
	}
	chat := m.Info.Chat
	who := m.Info.PushName
	if m.Info.IsFromMe {
		who = "me"
	} else if who == "" {
		who = m.Info.Sender.User
	}

	if chat.Server == types.GroupServer {
		a.lookupGroup(chat)
	}

	a.mu.Lock()
	c := a.chat(chat)
	if !m.Info.IsFromMe && m.Info.PushName != "" && chat.Server != types.GroupServer {
		c.name = m.Info.PushName
	}
	c.last = m.Info.Timestamp
	c.add(chatLine{at: m.Info.Timestamp, who: who, text: text, fromMe: m.Info.IsFromMe})
	if chat != a.active && !m.Info.IsFromMe {
		c.unread++
	}
	a.mu.Unlock()
	a.refresh()
	// Note: no MarkRead call — the sender never gets a blue tick from us.
}

// chat must be called with a.mu held.
func (a *app) chat(j types.JID) *chatState {
	c, ok := a.chats[j]
	if !ok {
		c = &chatState{jid: j, name: j.User}
		if j.Server == types.GroupServer {
			c.name = "(group)"
			if n := a.groupNames[j]; n != "" {
				c.name = n
			}
		}
		a.chats[j] = c
	}
	return c
}

func (c *chatState) add(l chatLine) {
	c.messages = append(c.messages, l)
	if len(c.messages) > maxMessagesPerChat {
		c.messages = c.messages[len(c.messages)-maxMessagesPerChat:]
	}
}

func describe(msg *waE2E.Message) string {
	if msg == nil {
		return ""
	}
	switch {
	case msg.GetConversation() != "":
		return msg.GetConversation()
	case msg.GetExtendedTextMessage().GetText() != "":
		return msg.GetExtendedTextMessage().GetText()
	case msg.GetImageMessage() != nil:
		return "[image, not downloaded] " + msg.GetImageMessage().GetCaption()
	case msg.GetVideoMessage() != nil:
		return "[video, not downloaded] " + msg.GetVideoMessage().GetCaption()
	case msg.GetAudioMessage() != nil:
		return "[voice/audio, not downloaded]"
	case msg.GetDocumentMessage() != nil:
		return "[document, not downloaded] " + msg.GetDocumentMessage().GetFileName()
	case msg.GetStickerMessage() != nil:
		return "[sticker]"
	case msg.GetLocationMessage() != nil:
		return "[location]"
	case msg.GetContactMessage() != nil:
		return "[contact card] " + msg.GetContactMessage().GetDisplayName()
	}
	return ""
}

func parseTarget(s string) (types.JID, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return types.EmptyJID, errors.New("missing number or JID")
	}
	if strings.Contains(s, "@") {
		return types.ParseJID(s)
	}
	digits := strings.TrimLeft(strings.NewReplacer(" ", "", "-", "", "(", "", ")", "").Replace(s), "+")
	for _, r := range digits {
		if r < '0' || r > '9' {
			return types.EmptyJID, fmt.Errorf("%q is not a phone number", s)
		}
	}
	return types.NewJID(digits, types.DefaultUserServer), nil
}

// send delivers plain text: no link-preview fetching, no typing indicator first.
func (a *app) send(ctx context.Context, to types.JID, text string) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	resp, err := a.cli.SendMessage(ctx, to, &waE2E.Message{Conversation: proto.String(text)})
	if err != nil {
		a.logf("Send to %s failed: %v", to.User, err)
		return
	}
	a.mu.Lock()
	c := a.chat(to)
	c.last = resp.Timestamp
	c.add(chatLine{at: resp.Timestamp, who: "me", text: text, fromMe: true})
	a.mu.Unlock()
	a.refresh()
}

func (a *app) harden(ctx context.Context) {
	settings := []struct {
		name  types.PrivacySettingType
		value types.PrivacySetting
	}{
		{types.PrivacySettingTypeReadReceipts, types.PrivacySettingNone},
		{types.PrivacySettingTypeLastSeen, types.PrivacySettingNone},
		{types.PrivacySettingTypeOnline, types.PrivacySettingMatchLastSeen},
		{types.PrivacySettingTypeProfile, types.PrivacySettingContacts},
		{types.PrivacySettingTypeStatus, types.PrivacySettingContacts},
		{types.PrivacySettingTypeGroupAdd, types.PrivacySettingContacts},
		{types.PrivacySettingTypeCallAdd, types.PrivacySettingKnown},
	}
	for _, s := range settings {
		if _, err := a.cli.SetPrivacySetting(ctx, s.name, s.value); err != nil {
			a.logf("harden: %s -> %s FAILED: %v", s.name, s.value, err)
		} else {
			a.logf("harden: %s -> %s", s.name, s.value)
		}
	}
}

// loadGroups fetches the names of all joined groups once per connection.
// This is the same query the official clients make; nothing else is sent.
func (a *app) loadGroups() {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	groups, err := a.cli.GetJoinedGroups(ctx)
	if err != nil {
		a.logf("Could not load group names: %v", err)
		return
	}
	n := 0
	a.mu.Lock()
	for _, g := range groups {
		a.groupLookups[g.JID] = true
		if g.IsParent {
			continue // community container: not a chat you can message
		}
		a.chat(g.JID) // show every joined group in the chat list
		a.applyGroupName(g.JID, g.Name)
		n++
	}
	a.mu.Unlock()
	a.logf("Loaded %d groups.", n)
	a.refresh()
}

// lookupGroup asks for one group's name the first time we see it without one.
func (a *app) lookupGroup(j types.JID) {
	a.mu.Lock()
	if a.groupNames[j] != "" || a.groupLookups[j] {
		a.mu.Unlock()
		return
	}
	a.groupLookups[j] = true
	a.mu.Unlock()
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		info, err := a.cli.GetGroupInfo(ctx, j)
		if err != nil {
			a.mu.Lock()
			delete(a.groupLookups, j) // allow a retry on the next message
			a.mu.Unlock()
			return
		}
		a.setGroupName(j, info.Name)
	}()
}

func (a *app) setGroupName(j types.JID, name string) {
	a.mu.Lock()
	a.applyGroupName(j, name)
	a.mu.Unlock()
	a.refresh()
}

// applyGroupName must be called with a.mu held.
func (a *app) applyGroupName(j types.JID, name string) {
	if name == "" {
		return
	}
	a.groupNames[j] = name
	if c, ok := a.chats[j]; ok {
		c.name = name
	}
}

// removeGroup drops a group we left or that was deleted.
func (a *app) removeGroup(j types.JID) {
	a.mu.Lock()
	name := a.groupNames[j]
	delete(a.chats, j)
	delete(a.groupNames, j)
	if a.active == j {
		a.active = types.EmptyJID
	}
	a.mu.Unlock()
	if name == "" {
		name = j.User
	}
	a.logf("Removed group %q (you left, or it was deleted).", name)
}

// includesMe reports whether any JID is this account (phone number or LID).
func (a *app) includesMe(jids []types.JID) bool {
	if a.cli == nil || a.cli.Store == nil {
		return false
	}
	for _, j := range jids {
		if (a.cli.Store.ID != nil && j.User == a.cli.Store.ID.User) ||
			(!a.cli.Store.LID.IsEmpty() && j.User == a.cli.Store.LID.User) {
			return true
		}
	}
	return false
}

// resolveTarget accepts a phone number, a JID, or (part of) a group name.
func (a *app) resolveTarget(s string) (types.JID, error) {
	s = strings.TrimSpace(s)
	if j, err := parseTarget(s); err == nil {
		return j, nil
	} else if s == "" || strings.Contains(s, "@") {
		return types.EmptyJID, err
	}
	q := strings.ToLower(s)
	a.mu.Lock()
	defer a.mu.Unlock()
	var exact, partial []types.JID
	var names []string
	for j, n := range a.groupNames {
		ln := strings.ToLower(n)
		if ln == q {
			exact = append(exact, j)
		} else if strings.Contains(ln, q) {
			partial = append(partial, j)
			names = append(names, n)
		}
	}
	switch {
	case len(exact) == 1:
		return exact[0], nil
	case len(exact) == 0 && len(partial) == 1:
		return partial[0], nil
	case len(exact) > 1:
		return types.EmptyJID, fmt.Errorf("several groups are called %q; use its JID from /groups", s)
	case len(partial) > 1:
		sort.Strings(names)
		return types.EmptyJID, fmt.Errorf("%q matches several groups: %s", s, strings.Join(names, ", "))
	}
	return types.EmptyJID, fmt.Errorf("%q is not a phone number or a known group name", s)
}

// groupList returns "name  jid" lines sorted by name.
func (a *app) groupList() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	type g struct{ name, jid string }
	var gs []g
	for j, n := range a.groupNames {
		gs = append(gs, g{n, j.String()})
	}
	sort.Slice(gs, func(i, k int) bool { return strings.ToLower(gs[i].name) < strings.ToLower(gs[k].name) })
	out := make([]string, 0, len(gs))
	for _, x := range gs {
		out = append(out, "  "+x.name+"  "+x.jid)
	}
	return out
}
