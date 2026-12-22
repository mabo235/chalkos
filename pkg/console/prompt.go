package console

import (
	"cmp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/chalkos-dev/chalkos/pkg/askpassword"
	"github.com/chalkos-dev/chalkos/pkg/strs"
)

// A new prompt ignores Enter for enterGuard, so that an Enter meant for the previous screen does
// not send an empty password. An answered request stays hidden for answeredFor while its file still
// exists. After that the asker has not accepted the answer, and the request is shown again.
const (
	enterGuard  = 300 * time.Millisecond
	answeredFor = 5 * time.Second
)

// prompt is the password request on screen and the input typed for it. The input is size bytes of
// UTF-8, at most askpassword.MaxPassword. opened is when the prompt appeared. The console clears
// the input whenever it discards it, so a password is only in memory until it is sent.
type prompt struct {
	req    askpassword.Request
	input  []rune
	size   int
	opened time.Time
}

// add appends r, unless the password would become longer than the asker accepts. A full buffer is
// replaced by one twice as large, and the old one is cleared.
func (p *prompt) add(r rune) {
	n := utf8.RuneLen(r)
	if n < 0 || p.size+n > askpassword.MaxPassword {
		return
	}
	if len(p.input) == cap(p.input) {
		grown := make([]rune, len(p.input), max(64, 2*cap(p.input)))
		copy(grown, p.input)
		clear(p.input)
		p.input = grown
	}
	p.input = append(p.input, r)
	p.size += n
}

// typeText appends the printable characters of text.
func (p *prompt) typeText(text string) {
	for _, r := range text {
		if !isControl(r) {
			p.add(r)
		}
	}
}

// back removes the last character typed.
func (p *prompt) back() {
	if n := len(p.input); n > 0 {
		p.size -= utf8.RuneLen(p.input[n-1])
		p.input[n-1] = 0
		p.input = p.input[:n-1]
	}
}

// erase clears the input.
func (p *prompt) erase() {
	clear(p.input)
	p.input = p.input[:0]
	p.size = 0
}

// Messages about the password requests:
//
//   - asksMsg has the requests from the read numbered seq;
//   - asksChangedMsg says that the directory of the requests has changed;
//   - asksWatchEndedMsg says that the watch has ended because the directory was removed;
//   - answeredMsg has the result of answering or cancelling the request at path.
type (
	asksMsg struct {
		seq  int
		reqs []askpassword.Request
		err  error
	}
	asksChangedMsg    struct{}
	asksWatchEndedMsg struct{}
	answeredMsg       struct {
		path string
		err  error
	}
)

// readAsks reads the pending requests. The reads are numbered, so that a slow read cannot bring
// back a request that a later read no longer found.
func (m *Model) readAsks() tea.Cmd {
	m.asksSeq++
	agent, seq := m.o.Asks, m.asksSeq
	return func() tea.Msg {
		reqs, err := agent.Pending()
		return asksMsg{seq: seq, reqs: reqs, err: err}
	}
}

// watchAsks watches the directory of the requests and then reads them. It does nothing if a watch
// is already running, the console is closed or the directory does not exist. In the last case the
// ticks try again.
func (m *Model) watchAsks() tea.Cmd {
	if m.asksChanged != nil || m.ctx.Err() != nil {
		return nil
	}
	changes, err := m.o.Asks.Watch(m.ctx)
	if err != nil {
		return nil
	}
	m.asksChanged = changes
	return tea.Batch(m.readAsks(), waitAsks(changes))
}

// waitAsks waits until the directory of the requests changes or its watch ends. Without a watch it
// does nothing.
func waitAsks(changes <-chan struct{}) tea.Cmd {
	if changes == nil {
		return nil
	}
	return func() tea.Msg {
		if _, ok := <-changes; !ok {
			return asksWatchEndedMsg{}
		}
		return asksChangedMsg{}
	}
}

// setAsks updates the requests. The prompt closes if its request is gone. If no prompt is on
// screen, the oldest open request is shown.
func (m *Model) setAsks(reqs []askpassword.Request) {
	m.asks = reqs
	pending := map[string]bool{}
	for _, r := range reqs {
		pending[r.Path] = true
	}
	now := m.o.Now()
	for path, at := range m.answered {
		if !pending[path] || now.Sub(at) >= answeredFor {
			delete(m.answered, path)
		}
	}
	if m.prompt != nil && !pending[m.prompt.req.Path] {
		m.prompt.erase()
		m.prompt = nil
	}
	if m.prompt == nil {
		if open := m.open(); len(open) > 0 {
			m.prompt = &prompt{req: open[0], opened: now}
		} else {
			m.askNote = ""
		}
	}
}

// open lists the requests that were not answered recently, oldest first.
func (m *Model) open() []askpassword.Request {
	var open []askpassword.Request
	for _, r := range m.asks {
		if _, ok := m.answered[r.Path]; !ok {
			open = append(open, r)
		}
	}
	return open
}

// promptKey handles a key while a request is on screen. Enter sends the input, Esc cancels,
// Backspace removes a character and Ctrl+U the whole input. Other printable keys and pastes are
// typed.
func (m *Model) promptKey(msg tea.Msg) tea.Cmd {
	p := m.prompt
	k, ok := msg.(tea.KeyPressMsg)
	if !ok {
		paste, _ := msg.(tea.PasteMsg)
		p.typeText(paste.Content)
		return nil
	}
	switch k.Keystroke() {
	case "enter":
		if m.o.Now().Sub(p.opened) < enterGuard {
			return nil
		}
		password := make([]byte, 0, p.size)
		for _, r := range p.input {
			password = utf8.AppendRune(password, r)
		}
		return m.reply(func(r askpassword.Request) error {
			defer clear(password)
			return r.Answer(password)
		})
	case "esc":
		return m.reply(askpassword.Request.Cancel)
	case "backspace", "ctrl+h":
		p.back()
	case "ctrl+u":
		p.erase()
	default:
		p.typeText(k.Text)
	}
	return nil
}

// reply sends the answer or the cancel for the request on screen and shows the next request. The
// answered one stays hidden until its file is removed, or for answeredFor.
func (m *Model) reply(send func(askpassword.Request) error) tea.Cmd {
	req := m.prompt.req
	m.prompt.erase()
	m.prompt = nil
	m.answered[req.Path] = m.o.Now()
	m.askNote = ""
	m.setAsks(m.asks)
	return func() tea.Msg { return answeredMsg{path: req.Path, err: send(req)} }
}

// promptScreen renders the screen with a request: the header, the request in place of the tabs, and
// the prompt's keys.
func (m *Model) promptScreen() string {
	top := m.headerLines()
	bottom := []string{fit("Enter: send   Esc: cancel   Backspace: erase   Ctrl+U: erase all", m.width)}
	if m.askNote != "" {
		bottom = append([]string{fit(ErrorStyle.Render(m.askNote), m.width)}, bottom...)
	}
	height := max(1, m.height-len(top)-len(bottom))
	return strings.Join(slices.Concat(top, []string{m.promptView(m.width, height)}, bottom), "\n")
}

// promptView renders the request: its question, a hint where to find a volume's key, the input, and
// how many more requests are waiting. The input is shown as stars, unless the request asks for echo
// or for silence. A question that is too long is cut, so that the input stays visible.
func (m *Model) promptView(width, height int) string {
	p := m.prompt
	var hint []string
	if strings.HasPrefix(p.req.ID, "cryptsetup:") {
		name := OneLine(cmp.Or(m.node.Info.Value.GetNodeName(), "<node>"))
		hint = []string{GreyStyle.Render("chalkctl recovery-key " + name + " prints the node's recovery key")}
	}
	waiting := len(m.open()) - 1
	// The rows besides the question: the title and a blank row, the hint, a blank row and the
	// input, and a blank row and the number of waiting requests.
	fixed := 4 + len(hint)
	if waiting > 0 {
		fixed += 2
	}
	question := strings.Split(Wrap(OneLine(p.req.Message), width), "\n")
	if room := max(1, height-fixed); len(question) > room {
		question = question[:room]
		question[room-1] = ansi.Truncate(question[room-1], max(0, width-1), "") + "…"
	}
	rows := slices.Concat([]string{TitleStyle.Render("systemd asks for a password"), ""}, question, hint)
	var field string
	switch {
	case p.req.Echo:
		field = OneLine(string(p.input))
	case !p.req.Silent:
		field = strings.Repeat("*", len(p.input))
	}
	// Show the end of a long input, where the user is typing.
	if room := max(1, width-3); ansi.StringWidth(field) > room {
		field = ansi.TruncateLeft(field, ansi.StringWidth(field)-room, "")
	}
	rows = append(rows, "", "> "+field+"_")
	if waiting > 0 {
		verb := " waits"
		if waiting > 1 {
			verb = " wait"
		}
		rows = append(rows, "", GreyStyle.Render(strs.Count(waiting, "more request")+verb))
	}
	return block(strings.Join(rows, "\n"), width, height)
}
