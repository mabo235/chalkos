// Package console is the console on a machine's screen, a live view of the node. It gets its data
// from chalkd's console socket. A header shows the node's identity and health. Tabs show its
// status, network, storage and logs, and one tab shows the output of the flavor's status hooks.
// Actions help with a node that chalkctl cannot reach.
package console

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	nodev1 "github.com/chalkos-dev/chalkos/pkg/api/node/v1"
	"github.com/chalkos-dev/chalkos/pkg/askpassword"
	"github.com/chalkos-dev/chalkos/pkg/client"
)

// Tab is one tab of the console.
type Tab interface {
	Title() string
	// Applies reports whether to show the tab for a node with this Info, for example because of its
	// flavor.
	Applies(info *nodev1.InfoResponse) bool
	Init(c Client) tea.Cmd
	Update(msg tea.Msg) (Tab, tea.Cmd)
	View(width, height int) string
}

// Capturer is a tab that can take every key, for example while the user types a search.
type Capturer interface {
	Capturing() bool
}

// Source is the last result from a source of data: the value, when it was read, and the error of
// the reads since then. Panels keep showing Value while Err is set.
type Source[T any] struct {
	Value T
	At    time.Time
	Err   error
}

// Set records the result of a read at now. A failed read keeps the previous value.
func (s *Source[T]) Set(v T, err error, now time.Time) {
	if err != nil {
		s.Err = err
		return
	}
	s.Value, s.At, s.Err = v, now, nil
}

// Describe rewords an error of a call to chalkd for the screen, like client.Describe.
func Describe(err error) error { return client.Describe(err, client.Hints{}) }

// Problem says on one line why the source fails and how old its data is. It is empty if the source
// works.
func (s Source[T]) Problem(what string) string {
	switch {
	case s.Err == nil:
		return ""
	case s.At.IsZero():
		return OneLine(fmt.Sprintf("%s: %v", what, Describe(s.Err)))
	}
	return OneLine(fmt.Sprintf("%s: %v; shown as of %s", what, Describe(s.Err), s.At.Local().Format(time.TimeOnly)))
}

// NodeMsg is the result of one read of the node. Every tab gets it after each read.
type NodeMsg struct {
	Info   Source[*nodev1.InfoResponse]
	Status Source[*nodev1.StatusResponse]
	Disks  Source[*nodev1.DisksResponse]
}

// Normal reports whether the node is installed and runs its own image. It is false in maintenance
// mode and on the installer.
func (n NodeMsg) Normal() bool {
	i := n.Info.Value
	return i.GetMode() == nodev1.Mode_MODE_NORMAL && !i.GetInstaller()
}

// TickMsg is sent to every tab at each interval, and to a tab when it is opened. A tab with data of
// its own, such as diagnostics, reads it on ticks while Shown is set. It stops while Idle is set,
// because no key was pressed for a while and nobody may be watching.
type TickMsg struct {
	Shown bool
	Idle  bool
	Now   time.Time
}

// Options configure a Model. Zero fields use the node's real sources.
type Options struct {
	// Actions reports whether the image allows the console's actions.
	Actions bool
	// Interval is the time between two reads of the node. The default is 2 seconds.
	Interval time.Duration
	// Now is the clock, and Uptime returns how long the machine has been running. Tests use fixed
	// values.
	Now    func() time.Time
	Uptime func() (time.Duration, error)
	// Journal follows the journal of the current boot, or only that of unit, without chalkd. It is
	// used while chalkd does not answer.
	Journal func(ctx context.Context, unit string, line func(string)) error
	// Units lists the active units for the filter of the logs.
	Units func(ctx context.Context) ([]string, error)
	// DNSServers lists the DNS servers that the node uses.
	DNSServers func() ([]string, error)
	// Asks reads systemd's password requests, which the console answers.
	Asks askpassword.Agent
}

// withDefaults sets the zero fields to the node's real sources.
func (o Options) withDefaults() Options {
	o.Interval = cmp.Or(o.Interval, 2*time.Second)
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Uptime == nil {
		o.Uptime = uptime
	}
	if o.Journal == nil {
		o.Journal = journal
	}
	if o.Units == nil {
		o.Units = activeUnits
	}
	if o.DNSServers == nil {
		o.DNSServers = dnsServers
	}
	return o
}

// readTimeout limits one read of the node.
const readTimeout = 10 * time.Second

// The console counts as idle after idleAfter without a key. It then reads the node only every
// idleInterval.
const (
	idleAfter    = 5 * time.Minute
	idleInterval = 30 * time.Second
)

// In maintenance mode and on the installer, the header shows the node's addresses. Each read of
// them runs a diagnostic in a transient unit, so they are only read every addressesEvery. Once they
// have not changed for addressesSettle, or while the console is idle, they are read every
// idleInterval.
const (
	addressesEvery  = 5 * time.Second
	addressesSettle = time.Minute
)

// Model is the console.
type Model struct {
	c             Client
	o             Options
	width, height int
	// tabs are all tabs. shown has the indexes of those that apply, and active is the position in
	// shown of the open tab.
	tabs   []Tab
	shown  []int
	active int
	node   NodeMsg
	// addresses are the node's addresses that are not link-local, for the header in maintenance
	// mode and on the installer. The times say when they were last read and when they last changed.
	addresses        Source[[]string]
	addressesRead    time.Time
	addressesChanged time.Time
	// ctx ends with Close, which also ends the watch of the password requests.
	ctx         context.Context
	cancel      context.CancelFunc
	asks        []askpassword.Request // the password requests as last read, oldest first
	asksSeq     int                   // the reads of the requests so far
	asksRead    int                   // the number of the read asks came from
	prompt      *prompt               // the request on screen
	answered    map[string]time.Time  // when each request whose file remains was answered; skipped for answeredFor
	asksChanged <-chan struct{}       // signals a change of the requests' directory; nil without a watch
	askNote     string                // why the last answer did not reach its request
	reading     bool
	// lastKey is the time of the last key. idle is set after idleAfter without one. tickGen numbers
	// the chain of ticks. A key that ends the idle time starts a new chain.
	lastKey time.Time
	idle    bool
	tickGen int
	menu    *menu
	// running is set while an action runs.
	running bool
	// note is the result or error of the last action, or says why the actions are off.
	note string
}

// New returns a console for the node that c talks to.
func New(c Client, o Options) *Model {
	o = o.withDefaults()
	tabs := []Tab{newOverview(), newNetwork(o), newStorage(), newLogs(o), newFlavor()}
	m := &Model{c: c, o: o, tabs: tabs, answered: map[string]time.Time{}}
	m.ctx, m.cancel = context.WithCancel(context.Background())
	m.shown = m.applying()
	return m
}

// Close ends the console's watch of the password requests.
func (m *Model) Close() { m.cancel() }

func (m *Model) Init() tea.Cmd {
	m.lastKey = m.o.Now()
	// There may be no watch yet, because systemd has not created the directory for the requests.
	// The ticks then read the requests and try to watch them again.
	cmds := []tea.Cmd{m.read(), m.tick(), m.readAsks(), m.watchAsks()}
	for _, t := range m.tabs {
		cmds = append(cmds, t.Init(m.c))
	}
	return tea.Batch(cmds...)
}

// tickMsg starts a read of the node. gen is the chain of ticks it belongs to.
type tickMsg struct{ gen int }

func (m *Model) tick() tea.Cmd {
	interval, gen := m.o.Interval, m.tickGen
	if m.idle {
		interval = idleInterval
	}
	return tea.Tick(interval, func(time.Time) tea.Msg { return tickMsg{gen: gen} })
}

// readMsg is the result of one read of the node.
type readMsg struct {
	info          *nodev1.InfoResponse
	infoErr       error
	status        *nodev1.StatusResponse
	statusErr     error
	statusRead    bool
	disks         *nodev1.DisksResponse
	disksErr      error
	addresses     []string
	addressesErr  error
	addressesRead bool
	at            time.Time
}

// addressesInterval is the time between two reads of the addresses.
func (m *Model) addressesInterval(now time.Time) time.Duration {
	if m.idle || now.Sub(m.addressesChanged) >= addressesSettle {
		return idleInterval
	}
	return addressesEvery
}

// read reads Info and Disks, in normal mode also Status, and in maintenance mode and on the
// installer also the addresses. It does nothing if a read is already running.
func (m *Model) read() tea.Cmd {
	if m.reading {
		return nil
	}
	m.reading = true
	c, now := m.c, m.o.Now()
	wantAddresses := now.Sub(m.addressesRead) >= m.addressesInterval(now)
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), readTimeout)
		defer cancel()
		r := readMsg{at: now}
		r.info, r.infoErr = c.Info(ctx)
		if r.infoErr != nil {
			return r
		}
		r.disks, r.disksErr = c.Disks(ctx)
		if (NodeMsg{Info: Source[*nodev1.InfoResponse]{Value: r.info}}).Normal() {
			r.status, r.statusErr = c.Status(ctx)
			r.statusRead = true
		} else if wantAddresses {
			var out []byte
			out, r.addressesErr = c.Diagnostic(ctx, "addresses", nil)
			if r.addressesErr == nil {
				r.addresses, r.addressesErr = globalAddresses(out)
			}
			r.addressesRead = true
		}
		return r
	}
}

func (m *Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
		return m, nil
	case tea.KeyPressMsg, tea.PasteMsg:
		return m, m.key(msg)
	case tickMsg:
		if msg.gen != m.tickGen {
			return m, nil
		}
		m.idle = m.o.Now().Sub(m.lastKey) >= idleAfter
		return m, tea.Batch(m.read(), m.tick(), m.ticks(), m.readAsks(), m.watchAsks())
	case readMsg:
		m.reading = false
		m.node.Info.Set(msg.info, msg.infoErr, msg.at)
		if msg.infoErr == nil {
			m.node.Disks.Set(msg.disks, msg.disksErr, msg.at)
		}
		if msg.statusRead {
			m.node.Status.Set(msg.status, msg.statusErr, msg.at)
		}
		if msg.addressesRead {
			if msg.addressesErr == nil && (m.addresses.At.IsZero() || !slices.Equal(msg.addresses, m.addresses.Value)) {
				m.addressesChanged = msg.at
			}
			m.addresses.Set(msg.addresses, msg.addressesErr, msg.at)
			m.addressesRead = msg.at
		}
		m.reshow()
		return m, m.broadcast(m.node)
	case asksChangedMsg:
		return m, tea.Batch(m.readAsks(), waitAsks(m.asksChanged))
	case asksWatchEndedMsg:
		m.asksChanged = nil
		return m, tea.Batch(m.readAsks(), m.watchAsks())
	case asksMsg:
		if msg.seq > m.asksRead && msg.err == nil {
			m.asksRead = msg.seq
			m.setAsks(msg.reqs)
		}
		return m, nil
	case answeredMsg:
		if msg.err != nil {
			delete(m.answered, msg.path)
			m.askNote = OneLine("the answer did not reach the request: " + msg.err.Error())
		}
		return m, m.readAsks()
	case actionDoneMsg:
		m.running = false
		m.note = msg.note
		return m, nil
	}
	return m, m.broadcast(msg)
}

// broadcast passes msg to every tab.
func (m *Model) broadcast(msg tea.Msg) tea.Cmd {
	cmds := make([]tea.Cmd, len(m.tabs))
	for i, t := range m.tabs {
		m.tabs[i], cmds[i] = t.Update(msg)
	}
	return tea.Batch(cmds...)
}

// ticks sends a TickMsg to every tab. Shown is set for the open tab.
func (m *Model) ticks() tea.Cmd {
	now := m.o.Now()
	cmds := make([]tea.Cmd, len(m.tabs))
	for i, t := range m.tabs {
		m.tabs[i], cmds[i] = t.Update(TickMsg{Shown: i == m.current(), Idle: m.idle, Now: now})
	}
	return tea.Batch(cmds...)
}

// current returns the index in tabs of the open tab.
func (m *Model) current() int { return m.shown[m.active] }

// applying lists the tabs that apply to the node's Info. Before Info is known, these are the
// built-in ones.
func (m *Model) applying() []int {
	var shown []int
	for i, t := range m.tabs {
		if t.Applies(m.node.Info.Value) {
			shown = append(shown, i)
		}
	}
	return shown
}

// reshow updates the shown tabs and keeps the open one if it still applies.
func (m *Model) reshow() {
	current := m.current()
	m.shown = m.applying()
	m.active = max(0, slices.Index(m.shown, current))
}

// show opens the n-th shown tab and tells it.
func (m *Model) show(n int) tea.Cmd {
	if n < 0 || n >= len(m.shown) || n == m.active {
		return nil
	}
	m.active = n
	i := m.current()
	var cmd tea.Cmd
	m.tabs[i], cmd = m.tabs[i].Update(TickMsg{Shown: true, Idle: m.idle, Now: m.o.Now()})
	return cmd
}

// key handles a key (tea.KeyPressMsg) or a paste (tea.PasteMsg) and ends the idle time. The first
// of these that applies gets it: a password request on screen, the open actions menu, a capturing
// tab, the console's own keys, the open tab. Only a password request and a capturing tab accept a
// paste.
func (m *Model) key(msg tea.Msg) tea.Cmd {
	m.lastKey = m.o.Now()
	var resume tea.Cmd
	if m.idle {
		m.idle = false
		m.tickGen++
		resume = tea.Batch(m.read(), m.tick(), m.ticks())
	}
	return tea.Batch(resume, m.handle(msg))
}

func (m *Model) handle(msg tea.Msg) tea.Cmd {
	if m.prompt != nil {
		return m.promptKey(msg)
	}
	k, isKey := msg.(tea.KeyPressMsg)
	if m.menu != nil {
		if !isKey {
			return nil
		}
		return m.menuKey(k)
	}
	i := m.current()
	if c, ok := m.tabs[i].(Capturer); ok && c.Capturing() {
		var cmd tea.Cmd
		m.tabs[i], cmd = m.tabs[i].Update(msg)
		return cmd
	}
	if !isKey {
		return nil
	}
	switch s := k.String(); {
	case s == "tab" || s == "right":
		return m.show((m.active + 1) % len(m.shown))
	case s == "shift+tab" || s == "left":
		return m.show((m.active + len(m.shown) - 1) % len(m.shown))
	case len(s) == 1 && s >= "1" && s <= "9":
		return m.show(int(s[0] - '1'))
	case s == "a" || s == "f10":
		m.openMenu()
		return nil
	}
	var cmd tea.Cmd
	m.tabs[i], cmd = m.tabs[i].Update(k)
	return cmd
}

// View renders the console on the alternate screen, without a cursor.
func (m *Model) View() tea.View {
	v := tea.NewView(m.screen())
	v.AltScreen = true
	return v
}

func (m *Model) screen() string {
	if m.width == 0 {
		return ""
	}
	if m.prompt != nil {
		return m.promptScreen()
	}
	top := append(m.headerLines(), m.tabsLine())
	bottom := []string{m.keysLine()}
	switch {
	case m.note != "":
		bottom = append([]string{fit(m.note, m.width)}, bottom...)
	case m.idle:
		bottom = append([]string{fit(GreyStyle.Render(fmt.Sprintf("idle: the console reads the node every %d s and follows no journal; a key resumes", int(idleInterval.Seconds()))), m.width)}, bottom...)
	}
	height := max(1, m.height-len(top)-len(bottom))
	var body string
	if m.menu != nil {
		body = m.menuView(m.width, height)
	} else {
		body = m.tabs[m.current()].View(m.width, height)
	}
	return strings.Join(slices.Concat(top, []string{block(body, m.width, height)}, bottom), "\n")
}

// tabsLine lists the shown tabs with their numbers. The open one is reversed.
func (m *Model) tabsLine() string {
	titles := make([]string, len(m.shown))
	for n, i := range m.shown {
		title := fmt.Sprintf(" %d %s ", n+1, m.tabs[i].Title())
		if n == m.active {
			title = activeTabStyle.Render(title)
		}
		titles[n] = title
	}
	return fit(strings.Join(titles, " "), m.width)
}

// keysLine lists the console's keys.
func (m *Model) keysLine() string {
	actions := "a actions"
	if !m.o.Actions {
		actions += " (off in this image)"
	}
	return fit(fmt.Sprintf("Tab/Left/Right 1-%d tabs  Up/Down/PgUp/PgDn scroll  %s", len(m.shown), actions), m.width)
}
