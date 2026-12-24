package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"time"
	"unicode"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"
	"github.com/rivo/uniseg"
)

const (
	uiChats = iota
	uiHidden
	uiHistory
	uiCompose
	uiReact
	uiEdit
)

const (
	historyPageSize = 50
	previewWidth    = 24
	previewHeight   = 6
	previewWorkers  = 2
)

type chatsLoaded struct {
	chats    []chat
	contacts contactChats
	unread   unreadPositions
	err      error
}

type historyLoaded struct {
	limit, version int
	messages       []message
	more           bool
	err            error
}

type readRequest struct {
	target  readTarget
	through unreadPosition
	action  string
}

type readConfirmation struct {
	through       unreadPosition
	chatsRevision int
}

type chatViewed struct {
	through unreadPosition
	err     error
}

type readFailure struct {
	target readTarget
	err    error
}

type draftKey struct {
	chatID   int
	chatGUID string
	address  string
	guid     string
}

type messageDraft struct {
	text     []rune
	cursor   int
	file     *draftFile
	input    string
	inputErr error
}

func (d *messageDraft) insert(text string) {
	runes := []rune(cleanText(text))
	d.text = slices.Insert(d.text, d.cursor, runes...)
	d.cursor += len(runes)
}

type draftInput struct {
	key   draftKey
	text  string
	file  *draftFile
	err   error
	ready chan struct{} // non-nil for a clipboard read
}

type messageEdit struct {
	target   draftKey
	original string
	created  time.Time
	draft    messageDraft
}

type editFinished struct{ err error }

type fileUpload struct {
	size, sent int64
	updates    chan int64
	lastReport time.Time
}

type uploadProgress struct {
	upload *fileUpload
	sent   int64
}

func (u *fileUpload) wait(done <-chan struct{}) tea.Msg {
	select {
	case sent, ok := <-u.updates:
		if ok {
			return uploadProgress{u, sent}
		}
	case <-done:
	}
	return nil
}

func (u *fileUpload) report(sent int64) {
	now := time.Now()
	if sent < u.size && now.Sub(u.lastReport) < 100*time.Millisecond {
		return
	}
	u.lastReport = now
	// Keep the newest update without making the transfer wait for the UI.
	select {
	case u.updates <- sent:
	default:
		select {
		case <-u.updates:
		default:
		}
		u.updates <- sent
	}
}

type photoOpened struct{ err error }
type videoFinished struct{ err error }
type linkOpened struct{ err error }
type clipboardCopied struct{ err error }

type photoPreview struct{ rows []string }

type previewLoaded struct {
	key     string
	preview *photoPreview
	png     []byte
	err     error
}

type watchChanged struct{}
type watchEnded struct{ err error }
type watchRetry struct{}
type catchUp struct{}

type historyRow struct {
	messageIndex    int // -1 for a date label or local send
	outgoing        *outgoingSend
	attachmentIndex int  // -1 for message text or links
	linkNumber      int  // 1-based, zero for non-link rows
	photoRow        int  // 1 through previewHeight for thumbnail rows
	searchStart     int  // byte offset in the unwrapped history search block
	alignBlock      bool // align multiline outgoing text to the pane's shared column
	text            string
}

type ui struct {
	b       *backend
	g       *graphics
	events  chan watchChanged
	done    <-chan struct{}
	accent  themeAccent
	accents chan themeAccent
	started time.Time

	previews      map[string]*photoPreview
	previewsBusy  int
	avatars       map[int]chatAvatar
	avatarRender  avatarRender
	avatarsBusy   bool
	avatarRetryAt time.Time

	width, height                   int
	focus                           int
	pins, hidden                    *chatStore
	latestChats                     []chat
	contactChats                    contactChats
	chats                           []conversation
	unreadChats                     unreadPositions
	chatsRevision                   int
	confirmedReads                  map[readTarget]readConfirmation
	historyChat                     conversation // independent of the chat list cursor
	destination                     draftKey     // an explicit choice for the open conversation
	directoryChat                   *chat        // keep a chat opened outside the recent list
	restoredChats                   []chat       // keep older unhidden chats available for this session
	pinnedCount, chatIndex, chatTop int
	chatScrolled, rowScrolled       bool // Wheel changes the viewport, not the selection.
	hiddenIndex, hiddenTop          int
	viewPending                     bool
	viewing                         readRequest
	queuedReads                     []readRequest
	readFailure                     readFailure
	terminalBlurred                 bool
	messages                        []message
	rows                            []historyRow
	historySearch                   []historySearchBlock
	rowIndex, rowTop                int
	search                          *paneSearch
	flash                           *flashSearch
	newChat                         *newChatModal
	overlay, lastError              string
	overlayTop                      int
	drafts                          map[draftKey]*messageDraft
	composeDraft                    draftKey
	replyContext                    string
	editor                          *messageEdit
	clipboardRead                   *draftInput
	outgoing                        []*outgoingSend
	pendingOutgoing                 []outgoingAction
	sending                         *outgoingSend
	deferredSendHistory             *historyLoaded
	upload                          *fileUpload
	reacting                        *outgoingReaction
	reactionChoice                  reactionTarget
	chatsBusy, chatsAgain           bool
	historyBusy, historyAgain       bool
	historyLimit, historyVersion    int
	historyLatestID                 int
	historyLatestAt                 time.Time
	moreHistory                     bool
	writing, reconnecting           bool
	videoActive                     bool
	chatsFailed, historyFailed      bool // Keep retry and mark-read state after footer dismissal.
	chatsErr, historyErr, actionErr error
	watchErr                        error
	lastWatchID                     int // cursor used only by the watch command
}

func main() {
	host := flag.String("host", "mac", "SSH hostname for Messages")
	flag.Parse()
	b := &backend{host: *host}
	if err := errors.Join(runUI(b), b.close()); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func runUI(b *backend) error {
	pins, err := newChatStore(b.host, "pins")
	if err != nil {
		return fmt.Errorf("load pinned chats: %w", err)
	}
	hidden, err := newChatStore(b.host, "hidden")
	if err != nil {
		return fmt.Errorf("load hidden chats: %w", err)
	}
	done := make(chan struct{})
	g := newGraphics()
	defer g.close()
	m := &ui{b: b, g: g, events: make(chan watchChanged, 1), done: done, started: time.Now().Truncate(time.Millisecond), pins: pins, hidden: hidden, drafts: make(map[draftKey]*messageDraft)}
	defer func() {
		close(done)
		m.cleanupDrafts()
	}()
	m.accents = make(chan themeAccent)
	go watchAccent(done, m.accents)
	_, err = tea.NewProgram(m, tea.WithOutput(frameOutput{os.Stdout}), tea.WithAltScreen(), tea.WithReportFocus(), tea.WithMouseCellMotion(), tea.WithFilter(func(_ tea.Model, msg tea.Msg) tea.Msg {
		switch msg.(type) {
		case tea.QuitMsg, tea.InterruptMsg:
			g.close()
		}
		return terminalKey(msg)
	})).Run()
	return err
}

func (m *ui) cleanupDrafts() {
	// A clipboard read can create a temporary file after the event loop stops.
	if read := m.clipboardRead; read != nil {
		<-read.ready
		if read.file != nil {
			read.file.cleanup()
		}
	}
	for _, draft := range m.drafts {
		draft.file.cleanup()
	}
	for _, send := range m.outgoing {
		send.file.cleanup()
	}
}

func (m *ui) Init() tea.Cmd {
	return tea.Batch(tea.SetWindowTitle("BubbleTerm"), m.loadChats(), m.watch(), m.waitForWatch(), m.waitForAccent, catchUpLater())
}

func (m *ui) watch() tea.Cmd {
	return func() tea.Msg {
		command, _ := exec.LookPath("notify-send")
		notify := m.b.notificationHandler(command, m.hidden)
		startedAt := time.Now().Truncate(time.Millisecond)
		return watchEnded{m.b.watch(func(ctx context.Context, row json.RawMessage) {
			// A queued refresh already covers changes that arrive before it runs.
			select {
			case m.events <- watchChanged{}:
			default:
			}
			var event watchEvent
			if json.Unmarshal(row, &event) == nil && event.newMessage(startedAt, m.lastWatchID) {
				m.lastWatchID = event.ID
				if !*event.FromMe && notify != nil {
					notify(ctx, event)
				}
			}
		})}
	}
}

func (m *ui) waitForWatch() tea.Cmd {
	return func() tea.Msg {
		select {
		case change := <-m.events:
			return change
		case <-m.done:
			return nil
		}
	}
}

// The watch contract has no ready event. Periodic reads cover the gap before it connects.
func catchUpLater() tea.Cmd {
	return tea.Tick(30*time.Second, func(time.Time) tea.Msg { return catchUp{} })
}

func (m *ui) loadChats() tea.Cmd {
	if m.chatsBusy {
		m.chatsAgain = true
		return nil
	}
	m.chatsBusy, m.chatsAgain, m.chatsErr = true, false, nil
	m.chatsRevision++
	return func() tea.Msg {
		chats, contacts, unread, err := m.b.chats()
		return chatsLoaded{chats, contacts, unread, err}
	}
}

func (m *ui) loadHistory() tea.Cmd {
	if m.focus == uiHidden || m.historyChat.ID == 0 {
		return nil
	}
	if m.historyBusy {
		m.historyAgain = true
		return nil
	}
	m.historyBusy, m.historyAgain, m.historyErr = true, false, nil
	if m.historyLimit == 0 {
		m.historyLimit = historyPageSize
	}
	members, limit, version := m.historyChat.members, m.historyLimit, m.historyVersion
	return func() tea.Msg {
		messages, more, err := m.b.history(members, limit)
		return historyLoaded{limit, version, messages, more, err}
	}
}

func (m *ui) refresh() tea.Cmd {
	return tea.Batch(m.loadChats(), m.loadHistory())
}

func (m *ui) openSelectedChat(markViewed bool) tea.Cmd {
	c := m.chats[m.chatIndex]
	changed := !m.historyChat.sameMembers(c)
	if changed {
		m.clearHistory()
	}
	m.historyChat, m.focus = c, uiHistory
	m.chatScrolled, m.rowScrolled = false, false
	if changed {
		m.setHistory(nil, true)
	}
	if markViewed {
		m.requestViewChat()
	}
	return m.loadHistory()
}

func (m *ui) clearHistory() {
	m.historyChat, m.destination = conversation{}, draftKey{}
	m.resetHistory()
	if !m.searchingChats() {
		m.focus, m.search = uiChats, nil
	}
	m.editor = nil
}

func (m *ui) resetHistory() {
	m.viewPending, m.historyAgain = false, false
	m.messages, m.rows, m.historySearch = nil, nil, nil
	m.deferredSendHistory = nil
	clear(m.previews)
	m.historyVersion++
	m.historyLimit, m.moreHistory = 0, false
	m.historyLatestID, m.historyLatestAt = 0, time.Time{}
	m.rowIndex, m.rowTop, m.historyErr, m.historyFailed = 0, 0, nil, false
	m.rowScrolled = false
}

func (m *ui) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch k := msg.(type) {
	case tea.KeyMsg:
		key := k.String()
		if key == "ctrl+c" {
			return m, tea.Quit
		}
		if m.overlay != "" {
			if !k.Paste {
				m.overlayKey(key)
				if m.overlay == "" && m.focus != uiHidden {
					return m, m.loadPaneGraphics(m.layout())
				}
			}
			return m, nil
		}
		if key == "f2" && m.lastError != "" {
			m.overlay, m.overlayTop = "Error details\n↑/↓ or k/j  Scroll   Esc  Close\n\n"+m.lastError, 0
			return m, nil
		}
		if m.flash != nil {
			m.flashKey(k)
			if m.flash == nil && k.Type != tea.KeyEsc {
				m.resumeSelection()
				layout := m.layout()
				m.keepSelectionVisible(layout)
				return m, m.loadPaneGraphics(layout)
			}
			return m, nil
		}
		if !k.Paste && (key == "s" || key == "S") && m.search == nil && m.newChat == nil &&
			(m.focus == uiChats || m.focus == uiHistory) {
			m.flash = &flashSearch{byRow: make(map[flashTarget]int)}
			return m, nil
		}
		if key == "esc" && m.search == nil && m.focus != uiReact && m.height >= 2 {
			if _, err := m.footerError(); err != nil {
				*err = nil
				return m, nil
			}
		}
		if m.focus != uiCompose && m.focus != uiEdit && m.search == nil && m.newChat == nil {
			switch key {
			case "q":
				return m, tea.Quit
			case "?":
				if !k.Paste {
					m.overlay, m.overlayTop = helpText, 0
					return m, nil
				}
			}
		}
	case shiftEnterMsg:
		if m.overlay != "" || m.flash != nil {
			return m, nil
		}
	}
	wasHidden := m.focus == uiHidden
	var cmd tea.Cmd
	if k, ok := msg.(tea.MouseMsg); ok {
		if tea.MouseEvent(k).IsWheel() {
			return m, m.wheel(k)
		}
		var handled bool
		cmd, handled = m.click(k)
		if !handled {
			return m, nil
		}
	} else {
		cmd = m.update(msg)
	}
	outgoing := m.startNextOutgoing()
	view := m.maybeViewChat()
	if prefix, err := m.footerError(); err != nil {
		m.lastError = prefix + cleanText((*err).Error())
	}
	layout := m.layout()
	m.keepSelectionVisible(layout)
	if m.flash != nil {
		m.updateFlash(layout)
	}
	if wasHidden || m.focus == uiHidden {
		return m, tea.Batch(cmd, outgoing, view, m.loadAvatars(layout.bodyHeight))
	}
	return m, tea.Batch(cmd, outgoing, view, m.loadPaneGraphics(layout))
}

func (m *ui) loadPaneGraphics(layout paneLayout) tea.Cmd {
	return tea.Batch(m.loadAvatars(layout.bodyHeight), m.loadPreviews(layout.historyHeight))
}

func (m *ui) mousePane(k tea.MouseMsg, layout paneLayout) (pane, row int, ok bool) {
	row = k.Y
	if layout.header {
		row--
	}
	if k.X < 0 || k.X >= m.width || row < 0 || row >= layout.bodyHeight {
		return 0, 0, false
	}
	sidebar := m.sidebarWidth()
	if k.X < sidebar || (sidebar == 0 && m.focus == uiChats) {
		return uiChats, row, true
	}
	if k.X < m.width-m.historyWidth() { // Pane divider.
		return 0, 0, false
	}
	return uiHistory, row, true
}

func (m *ui) wheel(k tea.MouseMsg) tea.Cmd {
	if k.Action != tea.MouseActionPress || k.Shift || k.Alt || k.Ctrl || m.focus == uiHidden ||
		m.overlay != "" || m.newChat != nil || m.search != nil || m.flash != nil {
		return nil
	}
	step := 1
	switch k.Button {
	case tea.MouseButtonWheelUp:
		step = -1
	case tea.MouseButtonWheelDown:
	default:
		return nil
	}
	layout := m.layout()
	pane, row, ok := m.mousePane(k, layout)
	if !ok {
		return nil
	}
	if pane == uiChats {
		height := layout.bodyHeight
		top := clampTop(m.chatTop+step*min(chatEntryHeight, height), height, m.chatListRows())
		if top != m.chatTop {
			m.chatTop, m.chatScrolled = top, true
			return m.loadAvatars(height)
		}
	} else if height := layout.historyHeight; row < height {
		top := clampTop(m.rowTop+step*min(3, height), height, len(m.rows))
		if top != m.rowTop {
			m.rowTop, m.rowScrolled = top, true
			return m.loadPreviews(height)
		}
	}
	return nil
}

func (m *ui) click(k tea.MouseMsg) (tea.Cmd, bool) {
	if k.Action != tea.MouseActionPress || k.Button != tea.MouseButtonLeft || k.Shift || k.Alt || k.Ctrl ||
		m.overlay != "" || m.newChat != nil || m.search != nil || m.flash != nil {
		return nil, false
	}
	switch m.focus {
	case uiHidden, uiReact, uiEdit:
		return nil, false
	}

	layout := m.layout()
	pane, row, ok := m.mousePane(k, layout)
	if !ok {
		return nil, false
	}
	if pane == uiChats {
		index := m.chatIndexAt(m.chatTop + row)
		if index >= 0 {
			m.chatIndex = index
			return m.openSelectedChat(true), true
		}
		return nil, false
	}
	if row >= layout.historyHeight {
		if m.focus == uiCompose {
			return nil, false
		}
		m.startCompose(m.plainDraftKey(), "")
		return nil, true
	}
	index := m.rowTop + row
	if index < len(m.rows) && m.rows[index].messageIndex >= 0 {
		m.rowIndex, m.focus, m.rowScrolled = index, uiHistory, false
		return nil, true
	}
	return nil, false
}

func (m *ui) currentHistory(msg historyLoaded) bool {
	return msg.version == m.historyVersion && msg.limit == m.historyLimit && m.historyChat.ID != 0
}

func (m *ui) applyHistory(msg historyLoaded) {
	m.moreHistory = msg.more
	messages := msg.messages
	follow := m.followHistory(messages)
	// Keep the loaded prefix when newer arrivals shift the window while browsing.
	if msg.more && (m.rowIndex < len(m.rows)-1 || m.historyScrolledAway()) {
		overlap := slices.IndexFunc(m.messages, func(item message) bool { return item.sameRow(messages[0]) })
		if overlap > 0 {
			messages = slices.Concat(m.messages[:overlap], messages)
		}
	}
	if follow {
		m.rowScrolled = false
	}
	m.setHistory(messages, follow)
	if m.search != nil && m.focus == uiHistory {
		m.updateSearch()
	}
}

func (m *ui) followHistory(messages []message) bool {
	// Older pages and reaction updates do not advance the newest message.
	for _, item := range slices.Backward(messages) {
		if item.UnsentAt != nil {
			continue
		}
		if item.ID <= m.historyLatestID || item.CreatedAt.Before(m.historyLatestAt) {
			return false
		}
		m.historyLatestID, m.historyLatestAt = item.ID, item.CreatedAt
		// Use the session start, not the last poll: a message can be
		// created before a refresh but synced to this Mac after it.
		return !item.CreatedAt.Before(m.started)
	}
	return false
}

func (m *ui) historyScrolledAway() bool {
	return m.rowScrolled && m.rowTop+m.layout().historyHeight < len(m.rows)
}

func (m *ui) hasSelectedMessage() bool {
	return len(m.rows) > 0 && m.rows[m.rowIndex].messageIndex >= 0
}

func (m *ui) atLatestMessage() bool {
	return m.hasSelectedMessage() && m.rows[m.rowIndex].messageIndex == len(m.messages)-1
}

func (m *ui) chatUnread(c chat) bool {
	target := c.readTarget()
	position := m.unreadChats[target]
	if position.RowID == 0 || m.confirmedReads[target].through.covers(position) ||
		(m.viewing.target == target && m.viewing.through.covers(position)) {
		return false
	}
	return !slices.ContainsFunc(m.queuedReads, func(request readRequest) bool {
		return request.target == target && request.through.covers(position)
	})
}

func (m *ui) conversationUnread(c conversation) bool {
	return slices.ContainsFunc(c.members, m.chatUnread)
}

func (m *ui) requestViewChat() {
	if m.conversationUnread(m.historyChat) && (len(m.rows) == 0 || m.atLatestMessage()) {
		m.viewPending, m.actionErr = true, nil
	}
}

func (m *ui) queueRead(target readTarget, action string) {
	request := readRequest{target: target, through: m.unreadChats[target], action: action}
	if i := slices.IndexFunc(m.queuedReads, func(read readRequest) bool { return read.target == target }); i >= 0 {
		// An automatic follow-up must not widen an explicit read already in the queue.
		if action == "" || m.queuedReads[i].action != "" {
			m.queuedReads[i] = request
		}
		return
	}
	m.queuedReads = append(m.queuedReads, request)
}

func (m *ui) maybeViewChat() tea.Cmd {
	// Marking read can switch the live Messages transcript.
	if m.outgoingBusy() {
		return nil
	}
	if len(m.queuedReads) > 0 {
		request := m.queuedReads[0]
		m.queuedReads = m.queuedReads[1:]
		// Only the Mac can tell whether the destination is still unread.
		return m.markRead(request)
	}
	if !m.viewPending {
		return nil
	}
	if m.focus != uiHistory || m.search != nil || m.flash != nil || m.terminalBlurred ||
		!m.conversationUnread(m.historyChat) || m.historyScrolledAway() ||
		(len(m.rows) > 0 && !m.atLatestMessage()) {
		m.viewPending = false
		return nil
	}
	// Refreshes may resolve a chat as already read or move the latest message.
	if m.chatsBusy || m.historyBusy {
		return nil
	}
	m.viewPending = false
	if m.chatsFailed || m.historyFailed {
		return nil
	}
	for _, c := range m.historyChat.members {
		if !m.chatUnread(c) {
			continue
		}
		if slices.ContainsFunc(m.messages, func(item message) bool { return item.chat == c.draftKey() }) {
			m.queueRead(c.readTarget(), "")
		} else if len(m.historyChat.members) == 1 {
			m.readFailure = readFailure{c.readTarget(), fmt.Errorf("could not mark chat %d read: latest message is not available", c.ID)}
		}
	}
	return m.maybeViewChat()
}

func (m *ui) markRead(request readRequest) tea.Cmd {
	m.viewing = request
	return func() tea.Msg {
		through, err := m.b.viewChat(request.target, request.through)
		return chatViewed{through, err}
	}
}

func (m *ui) update(msg tea.Msg) tea.Cmd {
	switch msg := msg.(type) {
	case tea.FocusMsg:
		m.terminalBlurred = false
		return m.refresh()
	case tea.BlurMsg:
		m.terminalBlurred = true
	case themeAccent:
		m.accent = msg
		return m.waitForAccent
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
		m.resizeAvatars()
		m.setHistory(m.messages, !m.rowScrolled && m.rowIndex == len(m.rows)-1)
		if m.search != nil && m.focus == uiHistory {
			m.updateSearch()
		}
	case chatsLoaded:
		m.chatsBusy, m.chatsErr, m.chatsFailed = false, msg.err, msg.err != nil
		var history tea.Cmd
		if msg.err == nil {
			m.latestChats, m.contactChats, m.unreadChats = msg.chats, msg.contacts, msg.unread
			for target, confirmed := range m.confirmedReads {
				if m.chatsRevision > confirmed.chatsRevision {
					delete(m.confirmedReads, target)
				}
			}
			if err := m.hidden.refresh(m.latestChats); err != nil {
				m.actionErr = fmt.Errorf("refresh hidden chats: %w", err)
			}
			history = m.reselectChats()
			if m.search != nil && m.searchingChats() {
				m.updateSearch()
			}
		}
		if m.chatsAgain {
			return tea.Batch(m.loadChats(), history)
		}
		return history
	case historyLoaded:
		m.historyBusy = false
		if m.currentHistory(msg) {
			m.historyErr, m.historyFailed = msg.err, msg.err != nil
			if msg.err == nil {
				if m.sending != nil && m.historyChat.contains(m.sending.key) {
					// A watch snapshot can contain the send before its GUID is known.
					m.deferredSendHistory = &msg
				} else {
					m.applyHistory(msg)
				}
			}
		}
		if m.historyAgain {
			return m.loadHistory()
		}
	case chatViewed:
		request := m.viewing
		m.viewing = readRequest{}
		if msg.err == nil {
			if m.readFailure.target == request.target {
				m.readFailure = readFailure{}
			}
			if msg.through.RowID != 0 {
				if m.confirmedReads == nil {
					m.confirmedReads = make(map[readTarget]readConfirmation)
				}
				// A refresh already running may still report the old unread state.
				m.confirmedReads[request.target] = readConfirmation{msg.through, m.chatsRevision}
			}
			return m.loadChats()
		}
		if request.action == "" {
			request.action = fmt.Sprintf("could not mark chat %d read", request.target.id)
		}
		m.readFailure = readFailure{request.target, fmt.Errorf("%s: %w", request.action, msg.err)}
		return m.loadChats()
	case avatarsLoaded:
		m.finishAvatars(msg)
	case previewLoaded:
		m.previewsBusy--
		if msg.err == nil && m.previews[msg.key] == msg.preview {
			rows, err := m.g.place(msg.key, msg.png, previewWidth, previewHeight)
			if err == nil {
				msg.preview.rows = rows
			}
		}
	case photoOpened:
		m.writing, m.actionErr = false, msg.err
	case videoFinished:
		m.videoActive = false
		if msg.err != nil {
			m.actionErr = msg.err
		}
	case linkOpened:
		if msg.err != nil {
			m.actionErr = msg.err
		}
	case clipboardCopied:
		if msg.err != nil {
			m.actionErr = msg.err
		}
	case directoryLoaded:
		m.finishDirectory(msg)
	case newChatStarted:
		return m.finishNewChat(msg)
	case shiftEnterMsg:
		if m.newChat != nil {
			return m.newChatKey(tea.KeyMsg{Type: tea.KeyCtrlJ})
		}
		if m.focus == uiCompose || m.focus == uiEdit {
			return m.key(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'\n'}})
		}
		if m.focus == uiHistory && m.search == nil {
			m.rowScrolled = false
			return m.copy(m.selectedLink())
		}
	case watchChanged:
		m.reconnecting, m.watchErr = false, nil
		return tea.Batch(m.waitForWatch(), m.refresh())
	case watchEnded:
		m.reconnecting, m.watchErr = true, msg.err
		return tea.Tick(2*time.Second, func(time.Time) tea.Msg { return watchRetry{} })
	case watchRetry:
		m.reconnecting, m.watchErr = false, nil
		return tea.Batch(m.watch(), m.refresh())
	case catchUp:
		return tea.Batch(catchUpLater(), m.refresh())
	case draftEdited:
		m.finishDraftEdit(msg)
	case *draftInput:
		m.finishDraftInput(msg)
	case uploadProgress:
		if m.upload == msg.upload {
			m.upload.sent = msg.sent
			return func() tea.Msg { return msg.upload.wait(m.done) }
		}
	case editFinished:
		m.writing, m.actionErr = false, msg.err
		if msg.err != nil {
			return nil
		}
		if m.focus == uiEdit {
			m.focus, m.editor = uiHistory, nil
		}
		return m.refresh()
	case sendFinished:
		return m.finishSend(msg)
	case reactionFinished:
		return m.finishReaction(msg.err)
	case tea.KeyMsg:
		return m.key(msg)
	}
	return nil
}

func (m *ui) key(k tea.KeyMsg) tea.Cmd {
	if m.newChat != nil {
		return m.newChatKey(k)
	}
	if m.search != nil {
		if k.Type == tea.KeyEnter && m.search.active >= 0 {
			m.resumeSelection()
		}
		return m.searchKey(k)
	}
	key := k.String()
	if key == "/" && (m.searchingChats() || m.focus == uiHistory) {
		m.startSearch()
		return nil
	}
	if m.focus == uiHidden {
		return m.hiddenKey(k)
	}
	if m.focus == uiChats && key == "H" && !k.Paste {
		m.focus, m.actionErr, m.historyAgain = uiHidden, nil, false
		return nil
	}
	if key == "ctrl+r" {
		return m.refresh()
	}
	if m.focus == uiChats && (key == "n" || key == "N") {
		return m.openNewChat()
	}
	if len(m.chats) == 0 {
		return nil
	}
	c := m.historyChat
	if m.focus == uiChats {
		c = m.chats[m.chatIndex]
	}
	if (m.focus == uiChats || m.focus == uiHistory) && (key == "m" || key == "M") && !k.Paste {
		m.resumeSelection()
		for _, member := range c.members {
			if m.chatUnread(member) {
				target := member.readTarget()
				if m.readFailure.target == target {
					m.readFailure = readFailure{}
				}
				m.actionErr = nil
				m.queueRead(target, "")
			}
		}
		return nil
	}
	if (m.focus == uiCompose || m.focus == uiHistory) && key == "ctrl+t" && !k.Paste {
		m.switchDestination()
		return nil
	}
	if (m.focus == uiChats || m.focus == uiHistory || m.focus == uiCompose) && (key == "alt+j" || key == "alt+k") {
		m.moveChat(strings.TrimPrefix(key, "alt+"))
		return nil
	}
	if (m.focus == uiChats || m.focus == uiHistory) && (key == "J" || key == "K") {
		m.moveChat(strings.ToLower(key))
		return nil
	}
	switch m.focus {
	case uiCompose:
		return m.compose(k)
	case uiEdit:
		return m.edit(k)
	case uiReact:
		switch {
		case key == "esc":
			m.focus = uiHistory
		case !k.Paste && key == "7" && m.canRemoveReaction():
			m.queueReaction(0)
		case !k.Paste && len(key) == 1 && key[0] >= '1' && key[0] <= '6':
			m.queueReaction(2000 + int(key[0]-'1'))
		}
	case uiChats:
		switch key {
		case "tab", "enter", "right":
			return m.openSelectedChat(true)
		case "i":
			history := m.openSelectedChat(false)
			m.startCompose(m.plainDraftKey(), "")
			return history
		case "p", "P":
			m.chatScrolled = false
			if err := m.pins.togglePin(c); err != nil {
				m.actionErr = fmt.Errorf("toggle pin: %w", err)
				return nil
			}
			m.actionErr = nil
			return m.reselectChats()
		case "h":
			if !k.Paste {
				m.chatScrolled = false
				return m.toggleHidden(c.members...)
			}
		default:
			m.moveChat(key)
		}
	case uiHistory:
		switch key {
		case "R", "e", "c", "C", "shift+enter", "enter", "r":
			m.rowScrolled = false
		}
		switch key {
		case "tab", "esc", "left":
			m.focus = uiChats
		case "i":
			m.startCompose(m.plainDraftKey(), "")
		case "R":
			if m.hasSelectedMessage() {
				m.startReply(m.messages[m.rows[m.rowIndex].messageIndex])
			}
		case "e":
			if !m.writing && m.hasSelectedMessage() {
				m.startEdit(m.messages[m.rows[m.rowIndex].messageIndex])
			}
		case "c", "C":
			if m.hasSelectedMessage() {
				return m.copy(clipboardMessage(m.messages[m.rows[m.rowIndex].messageIndex]))
			}
		case "shift+enter":
			return m.copy(m.selectedLink())
		case "enter":
			a := m.selectedAttachment()
			if a.isPhoto() {
				if !m.writing {
					m.writing, m.actionErr = true, nil
					return func() tea.Msg { return photoOpened{m.b.openPhoto(a)} }
				}
			} else if a.isVideo() {
				if !m.videoActive {
					m.videoActive, m.actionErr = true, nil
					return func() tea.Msg { return videoFinished{m.b.playVideo(a)} }
				}
			} else if link := m.selectedLink(); link != "" {
				m.actionErr = nil
				return func() tea.Msg {
					if err := exec.Command("xdg-open", link).Run(); err != nil {
						return linkOpened{fmt.Errorf("open link: %w", err)}
					}
					return linkOpened{}
				}
			} else if len(m.rows) == 0 || (m.hasSelectedMessage() && m.rows[m.rowIndex].attachmentIndex < 0) {
				m.requestViewChat()
			}
		case "o":
			if m.moreHistory {
				limit := len(m.messages) + historyPageSize
				if limit > m.historyLimit || m.historyFailed {
					m.historyLimit = max(limit, m.historyLimit)
					return m.loadHistory()
				}
			}
		case "r":
			if m.hasSelectedMessage() {
				m.chooseReaction(m.rows[m.rowIndex])
			}
		default:
			m.moveHistory(key)
		}
	}
	return nil
}

func (m *ui) copy(text string) tea.Cmd {
	if text == "" {
		return nil
	}
	m.actionErr = nil
	return func() tea.Msg { return clipboardCopied{copyText(text)} }
}

func (m *ui) selectedAttachment() attachment {
	if !m.hasSelectedMessage() {
		return attachment{}
	}
	row := m.rows[m.rowIndex]
	if row.linkNumber > 0 {
		return attachment{}
	}
	attachments := m.messages[row.messageIndex].Attachments
	if row.attachmentIndex >= 0 {
		return attachments[row.attachmentIndex]
	}
	// Keep the photo shortcut on message text. Videos require selection.
	for _, a := range attachments {
		if a.isPhoto() {
			return a
		}
	}
	return attachment{}
}

func (m *ui) selectedLink() string {
	if !m.hasSelectedMessage() {
		return ""
	}
	row := m.rows[m.rowIndex]
	links := m.messages[row.messageIndex].Links
	if row.linkNumber > 0 {
		return links[row.linkNumber-1]
	}
	if row.attachmentIndex < 0 && len(links) == 1 {
		return links[0]
	}
	return ""
}

func (m *ui) reselectChats() tea.Cmd {
	var selected draftKey
	if len(m.chats) > 0 {
		selected = m.chats[m.chatIndex].draftKey()
	}
	m.rebuildChats()
	if i := m.conversationIndex(selected); i >= 0 {
		m.chatIndex = i
	} else {
		m.chatIndex = min(m.chatIndex, max(0, len(m.chats)-1))
	}
	if m.historyChat.ID == 0 {
		return nil
	}
	preferred := m.plainDraftKey()
	switch m.focus {
	case uiCompose:
		preferred = m.composeDraft
	case uiReact:
		preferred = m.reactionChoice.draftKey
	case uiEdit:
		preferred = m.editor.target
	}
	i := m.conversationIndex(preferred)
	if i < 0 {
		i = m.conversationIndex(m.historyChat.draftKey())
	}
	if i < 0 {
		for _, member := range m.historyChat.members {
			if i = m.conversationIndex(member.draftKey()); i >= 0 {
				break
			}
		}
	}
	if i < 0 {
		m.clearHistory()
		return nil
	}
	c := m.chats[i]
	changed := !m.historyChat.sameMembers(c)
	m.historyChat = c
	if !c.contains(m.destination) {
		m.destination = draftKey{}
	}
	if !changed {
		return nil
	}
	m.resetHistory()
	switch {
	case m.focus == uiCompose && !c.contains(m.composeDraft):
		m.focus = uiHistory
	case m.focus == uiReact && !c.contains(m.reactionChoice.draftKey):
		m.focus = uiHistory
	case m.focus == uiEdit && !c.contains(m.editor.target):
		m.focus, m.editor = uiHistory, nil
	}
	m.setHistory(nil, true)
	if m.search != nil && m.focus == uiHistory {
		m.updateSearch()
	}
	return m.loadHistory()
}

func isMoveKey(key string) bool {
	switch key {
	case "up", "k", "down", "j", "ctrl+u", "ctrl+d", "pgup", "pgdown", "home", "<", "g", "end", ">", "G":
		return true
	}
	return false
}

func (m *ui) moveChat(key string) {
	if !isMoveKey(key) {
		return
	}
	m.chatScrolled = false
	next := moveIndex(key, m.chatIndex, len(m.chats), m.layout().bodyHeight/chatEntryHeight)
	if next != m.chatIndex {
		m.chatIndex, m.focus = next, uiChats
	}
}

func (m *ui) moveHistory(key string) {
	if len(m.rows) == 0 || !isMoveKey(key) {
		return
	}
	m.rowScrolled = false
	index := m.rowIndex
	switch key {
	case "up", "k", "down", "j":
		step := 1
		if key == "up" || key == "k" {
			step = -1
		}
		current := m.rows[index]
		for i := index + step; i >= 0 && i < len(m.rows); i += step {
			next := m.rows[i]
			if next.isDate() || next.sameItem(current) {
				continue
			}
			for i > 0 && next.sameItem(m.rows[i-1]) {
				i--
			}
			m.rowIndex = i
			break
		}
		return
	}
	index = moveIndex(key, index, len(m.rows), m.layout().historyHeight)
	if m.rows[index].isDate() {
		if index > 0 && index < m.rowIndex {
			index--
		} else {
			index++
		}
	}
	m.rowIndex = index
}

func (r historyRow) isDate() bool {
	return r.messageIndex < 0 && r.outgoing == nil
}

func (r historyRow) sameItem(other historyRow) bool {
	return r.messageIndex == other.messageIndex && r.outgoing == other.outgoing && r.attachmentIndex == other.attachmentIndex && r.linkNumber == other.linkNumber
}

func (m *ui) startCompose(key draftKey, replyContext string) {
	m.focus, m.composeDraft, m.replyContext = uiCompose, key, replyContext
	if m.drafts[key] == nil {
		m.drafts[key] = &messageDraft{}
	}
}

func (m *ui) startReply(item message) {
	key := item.draftKey()
	if item.Thread.GUID != "" {
		if !item.Thread.canContinue() {
			m.actionErr = errors.New("reply helper cannot continue this message part")
			return
		}
		// Messages keeps replies under the original message, not the selected reply.
		key.guid = item.Thread.GUID
		var root *message
		if i := slices.IndexFunc(m.messages, func(item message) bool { return item.draftKey() == key }); i >= 0 {
			root = &m.messages[i]
		}
		m.startCompose(key, threadLabel(item.Thread, root))
	} else if key.guid != "" {
		m.startCompose(key, replyMessageLabel(item))
	}
}

func (m *ui) startEdit(item message) {
	if !item.Editable || !item.withinEditWindow() {
		m.actionErr = errors.New("select an editable iMessage you sent in the last 15 minutes")
		return
	}
	text := []rune(item.Text)
	m.editor = &messageEdit{
		target: item.draftKey(), original: item.Text, created: item.CreatedAt,
		draft: messageDraft{text: text, cursor: len(text)},
	}
	m.focus, m.actionErr = uiEdit, nil
}

func (m *ui) edit(k tea.KeyMsg) tea.Cmd {
	if m.writing {
		return nil
	}
	editor := m.editor
	switch k.Type {
	case tea.KeyCtrlG:
		return editInNeovim(&editor.draft)
	case tea.KeyEsc, tea.KeyTab:
		m.focus, m.editor, m.actionErr = uiHistory, nil, nil
	case tea.KeyEnter:
		text := string(editor.draft.text)
		if text == editor.original {
			m.focus, m.editor, m.actionErr = uiHistory, nil, nil
			return nil
		}
		if strings.TrimSpace(text) == "" {
			m.actionErr = errors.New("edited message cannot be empty")
			return nil
		}
		if time.Since(editor.created) >= editWindow {
			m.actionErr = errors.New("the 15-minute edit window has expired")
			return nil
		}
		if m.outgoingBusy() {
			m.actionErr = errors.New("another action is still in progress")
			return nil
		}
		target := editor.target
		m.writing, m.actionErr = true, nil
		return func() tea.Msg { return editFinished{m.b.edit(target.chatID, target.guid, text)} }
	default:
		editor.draft.editText(k)
	}
	return nil
}

var errReplyAttachment = errors.New("thread replies do not support attachments")
var errReplaceAttachment = errors.New("remove the attachment with Ctrl+X first")

func (m *ui) compose(k tea.KeyMsg) tea.Cmd {
	key := m.composeDraft
	draft := m.drafts[key]
	if k.Type == tea.KeyEsc || k.Type == tea.KeyTab {
		m.focus = uiHistory
		return nil
	}
	if draft.input != "" {
		return nil
	}
	switch k.Type {
	case tea.KeyCtrlG:
		return editInNeovim(draft)
	case tea.KeyEnter:
		m.sendDraft(key, draft)
	case tea.KeyCtrlZ:
		m.recoverSend(key, draft)
	case tea.KeyCtrlV:
		m.actionErr = nil
		if m.clipboardRead != nil {
			draft.inputErr = errors.New("clipboard read in progress")
			return nil
		}
		draft.input, draft.inputErr = "Reading clipboard…", nil
		read := &draftInput{key: key, ready: make(chan struct{})}
		m.clipboardRead = read
		go func() {
			defer close(read.ready)
			read.text, read.file, read.err = pasteClipboard()
		}()
		return func() tea.Msg {
			<-read.ready
			return read
		}
	case tea.KeyCtrlO:
		m.actionErr = nil
		if key.guid != "" {
			draft.inputErr = errReplyAttachment
			return nil
		}
		if draft.file != nil {
			draft.inputErr = errReplaceAttachment
			return nil
		}
		draft.input, draft.inputErr = "Choosing file…", nil
		return func() tea.Msg {
			file, err := pickFile()
			return &draftInput{key: key, file: file, err: err}
		}
	case tea.KeyCtrlX:
		if draft.file != nil {
			draft.file.cleanup()
			draft.file, draft.inputErr, m.actionErr = nil, nil, nil
		}
	default:
		draft.editText(k)
	}
	return nil
}

func (draft *messageDraft) editText(k tea.KeyMsg) {
	cursor := draft.cursor
	switch k.Type {
	case tea.KeyLeft:
		draft.cursor = max(0, cursor-1)
	case tea.KeyRight:
		draft.cursor = min(len(draft.text), cursor+1)
	case tea.KeyHome:
		draft.cursor = 0
	case tea.KeyEnd:
		draft.cursor = len(draft.text)
	case tea.KeyBackspace:
		if cursor > 0 {
			draft.text, draft.cursor = slices.Delete(draft.text, cursor-1, cursor), cursor-1
		}
	case tea.KeyDelete:
		if cursor < len(draft.text) {
			draft.text = slices.Delete(draft.text, cursor, cursor+1)
		}
	case tea.KeyRunes, tea.KeySpace:
		if !k.Alt || k.Paste {
			draft.insert(string(k.Runes))
		}
	}
}

func (m *ui) finishDraftInput(msg *draftInput) {
	if msg.ready != nil {
		m.clipboardRead = nil
	}
	draft := m.drafts[msg.key]
	draft.input = ""
	err := msg.err
	if err == nil && msg.file != nil {
		switch {
		case msg.key.guid != "":
			err = errReplyAttachment
		case draft.file != nil:
			err = errReplaceAttachment
		default:
			draft.file = msg.file
		}
	}
	if err != nil {
		if msg.file != nil {
			msg.file.cleanup()
		}
		draft.inputErr = err
		return
	}
	draft.insert(msg.text)
}

func (m *ui) sendDraft(key draftKey, draft *messageDraft) {
	if draft.file != nil && key.guid != "" {
		draft.inputErr = errReplyAttachment
		return
	}
	text := string(draft.text)
	if strings.TrimSpace(text) == "" {
		if draft.file == nil {
			return
		}
		text = ""
	}
	if !m.historyChat.IsGroup {
		label := m.historyChat.destinationLabel(key)
		switch {
		case label == "":
			m.actionErr = errors.New("the selected chat has no exact destination")
			return
		case m.height < 2 || m.width < ansi.StringWidth(label):
			m.actionErr = errors.New("resize the terminal to show the full send destination")
			return
		}
	}
	m.queueSend(key, draft, text)
}

func moveIndex(key string, index, size, page int) int {
	switch key {
	case "up", "k":
		index--
	case "down", "j":
		index++
	case "ctrl+u":
		index -= max(1, page/2)
	case "ctrl+d":
		index += max(1, page/2)
	case "pgup":
		index -= max(1, page-1)
	case "pgdown":
		index += max(1, page-1)
	case "home", "<", "g":
		index = 0
	case "end", ">", "G":
		index = size - 1
	}
	return min(max(0, index), max(0, size-1))
}

func sameDay(a, b time.Time) bool {
	return a.Year() == b.Year() && a.YearDay() == b.YearDay()
}

func historyDateLabel(at, now time.Time) string {
	var date string
	switch {
	case sameDay(at, now):
		date = "Today"
	case sameDay(at, now.AddDate(0, 0, -1)):
		date = "Yesterday"
	case at.Year() == now.Year():
		date = at.Format("Jan 2")
	default:
		date = at.Format("Jan 2, 2006")
	}
	return date + " · " + at.Format("3:04 PM")
}

func historyLinkLabel(i, count int) string {
	if count == 1 {
		return "[Link]"
	}
	return fmt.Sprintf("[Link %d]", i+1)
}

func historyText(text string, links []string) string {
	text = cleanText(text)
	if strings.ContainsRune(text, '\ufffc') {
		text = strings.TrimSpace(strings.ReplaceAll(text, "\ufffc", ""))
	}
	if len(links) == 0 {
		return text
	}
	lines := slices.DeleteFunc(strings.Split(text, "\n"), func(line string) bool {
		return slices.Contains(links, strings.TrimSpace(line))
	})
	// Replace shared URL prefixes in longest-first order.
	order := make([]int, len(links))
	for i := range order {
		order[i] = i
	}
	slices.SortFunc(order, func(i, j int) int { return len(links[j]) - len(links[i]) })
	var pairs []string
	for _, i := range order {
		pairs = append(pairs, links[i], historyLinkLabel(i, len(links)))
	}
	return strings.NewReplacer(pairs...).Replace(strings.TrimSpace(strings.Join(lines, "\n")))
}

func replyLabel(author, text string) string {
	if author != "" {
		text = author + ": " + text
	}
	return ansi.Truncate(strings.Join(strings.Fields(oneLine(text)), " "), 72, "…")
}

func replyMessageLabel(item message) string {
	author := item.SenderName
	if item.FromMe {
		author = "You"
	}
	text := historyText(item.Text, item.Links)
	switch {
	case item.UnsentAt != nil:
		text = "[Unsent message]"
	case strings.TrimSpace(text) != "":
	case len(item.Links) > 0:
		text = "[Link]"
	case len(item.Attachments) > 0:
		text = "[Attachment]"
	default:
		text = "[No text]"
	}
	return replyLabel(author, text)
}

func threadLabel(thread threadOrigin, root *message) string {
	if root != nil {
		return replyMessageLabel(*root)
	}
	text := thread.Text
	if text == "" && thread.UnixDate > 0 {
		text = time.Unix(thread.UnixDate, 0).Local().Format("Jan 2, 2006 3:04 PM")
	}
	if text == "" {
		text = "message " + thread.GUID[:min(8, len(thread.GUID))]
	}
	return replyLabel(thread.Author, text)
}

func (m *ui) setHistory(messages []message, follow bool) {
	follow = follow || len(m.rows) == 0
	var old historyRow
	var selectedMessage message
	var offset int
	if !follow {
		old = m.rows[m.rowIndex]
		if old.messageIndex >= 0 {
			selectedMessage = m.messages[old.messageIndex]
		}
		if old.attachmentIndex < 0 && old.linkNumber == 0 {
			for row := m.rowIndex - 1; row >= 0 && m.rows[row].sameItem(old); row-- {
				offset++
			}
		}
	}
	width := max(1, m.historyBlockWidth()-historyMarkerWidth)
	thumbnails := m.thumbnailSpace()
	m.messages, m.rows = messages, m.rows[:0]
	m.historySearch = m.historySearch[:0]
	selected := -1
	now := time.Now()
	isGroup := m.historyChat.IsGroup
	var prev time.Time
	var prevSender string
	byKey := make(map[draftKey]*message, len(messages))
	for i := range messages {
		byKey[messages[i].draftKey()] = &messages[i]
	}
	for i, item := range messages {
		at := item.CreatedAt.Local()
		if i == 0 || !sameDay(at, prev) || at.Sub(prev) >= time.Hour {
			m.rows = append(m.rows, historyRow{messageIndex: -1, text: historyDateLabel(at, now)})
			prevSender = ""
		}
		prev = at
		start := len(m.rows)
		if item.Thread.GUID != "" {
			root := item.chat
			root.guid = item.Thread.GUID
			label := threadLabel(item.Thread, byKey[root])
			m.rows = append(m.rows, historyRow{messageIndex: i, attachmentIndex: -1, text: ansi.Truncate("↳ "+label, width, "")})
		}
		var sender, senderID string
		if isGroup && !item.FromMe {
			senderID = item.Sender
			if senderID == "" {
				senderID = item.SenderName
			}
			if senderID != prevSender {
				sender = oneLine(item.SenderName)
				if sender == "" {
					sender = oneLine(item.Sender)
				}
			}
		}
		prevSender = senderID
		reaction := m.ownReactionLabel(item)
		if reaction != "" {
			reaction = "[Your " + reaction + "] "
		}
		if others := oneLine(item.OtherReactions); others != "" {
			reaction += "[" + others + "] "
		}
		text := historyText(item.Text, item.Links)
		searchable := text != "" && !(item.UnsentAt != nil && text == "[Unsent message]")
		if text == "" && len(item.Attachments) == 0 && len(item.Links) == 0 {
			text = "[No text]"
		}
		if text != "" {
			prefix := reaction
			if sender != "" {
				prefix += sender + ": "
			}
			m.appendHistoryText(i, 0, prefix, text, width, searchable)
			sender, reaction = "", ""
		}
		restore := !follow && ((old.messageIndex >= 0 && item.sameRow(selectedMessage)) ||
			(old.outgoing != nil && item.chat == old.outgoing.key.chatKey() && item.FromMe && item.GUID != "" && item.GUID == old.outgoingGUID()))
		if restore {
			selected = start + min(offset, max(0, len(m.rows)-start-1))
		}
		for j, link := range item.Links {
			prefix := reaction
			if sender != "" {
				prefix += sender + ": "
			}
			prefix += historyLinkLabel(j, len(item.Links)) + " "
			first := len(m.rows)
			m.appendHistoryText(i, j+1, prefix, link, width, true)
			if restore && j+1 == old.linkNumber {
				selected = first
				for selected+1 < len(m.rows) && m.rows[selected+1].searchStart <= old.searchStart {
					selected++
				}
			}
			sender, reaction = "", ""
		}
		if item.FromMe && len(m.rows)-start > 1 {
			for j := start; j < len(m.rows); j++ {
				m.rows[j].alignBlock = true
			}
		}
		photos, videos := 0, 0
		for _, a := range item.Attachments {
			if a.isPhoto() {
				photos++
			} else if a.isVideo() {
				videos++
			}
		}
		photo, video := 0, 0
		for j, a := range item.Attachments {
			caption, height := "[Attachment]", 0
			if a.isPhoto() {
				photo++
				caption = "[Photo]"
				if photos > 1 {
					caption = fmt.Sprintf("[Photo %d/%d]", photo, photos)
				}
				if thumbnails {
					height = previewHeight
				}
			} else if a.isVideo() {
				video++
				caption = "[Video]"
				if videos > 1 {
					caption = fmt.Sprintf("[Video %d/%d]", video, videos)
				}
			}
			if restore && j == old.attachmentIndex {
				selected = len(m.rows) + min(old.photoRow, height)
			}
			if nameWidth := width - ansi.StringWidth(reaction) - len(caption) - 2; sender != "" && nameWidth > 0 {
				caption = ansi.Truncate(sender, nameWidth, "") + ": " + caption
			}
			m.rows = append(m.rows, historyRow{messageIndex: i, attachmentIndex: j, text: reaction + caption})
			sender, reaction = "", ""
			for k := 1; k <= height; k++ {
				m.rows = append(m.rows, historyRow{messageIndex: i, attachmentIndex: j, photoRow: k})
			}
		}
	}
	for _, send := range m.outgoing {
		if !m.historyChat.contains(send.key) {
			continue
		}
		key := send.key.chatKey()
		key.guid = send.guid
		if item := byKey[key]; send.guid != "" && item != nil && item.FromMe {
			send.body = ""
		}
		key.guid = send.fileGUID
		if item := byKey[key]; send.fileGUID != "" && item != nil && item.FromMe && len(item.Attachments) > 0 {
			send.file = nil
		}
		if send.body != "" && (send.err == nil || send.guid != "") {
			first := len(m.rows)
			if send.key.guid != "" {
				m.rows = append(m.rows, historyRow{messageIndex: -1, attachmentIndex: -1, text: ansi.Truncate("↳ "+send.replyContext, width, "")})
			}
			m.appendHistoryText(-1, 0, "", send.body, width, false)
			for i := first; i < len(m.rows); i++ {
				m.rows[i].outgoing, m.rows[i].alignBlock = send, len(m.rows)-first > 1
			}
			if !follow && old.outgoing == send && old.attachmentIndex < 0 {
				selected = first + min(offset, len(m.rows)-first-1)
			}
		}
		if send.file != nil && (send.err == nil || send.fileGUID != "") {
			if !follow && old.outgoing == send && old.attachmentIndex == 0 {
				selected = len(m.rows)
			}
			m.rows = append(m.rows, historyRow{messageIndex: -1, attachmentIndex: 0, outgoing: send,
				text: ansi.Truncate("[Attachment] "+oneLine(send.file.Name), width, "")})
		}
	}
	m.removeReconciledSends()
	if follow {
		m.rowIndex = max(0, len(m.rows)-1)
	} else if selected >= 0 {
		m.rowTop += selected - m.rowIndex
		m.rowIndex = selected
	} else {
		m.rowIndex = min(m.rowIndex, max(0, len(m.rows)-1))
		if len(m.rows) > 0 && m.rows[m.rowIndex].isDate() {
			m.rowIndex++
		}
	}
}

func (m *ui) appendHistoryText(index, linkNumber int, prefix, text string, width int, searchable bool) {
	source := prefix + text
	first, offset := len(m.rows), 0
	for paragraph := range strings.SplitSeq(source, "\n") {
		start := offset
		offset += len(paragraph) + 1
		for {
			end := historyLineEnd(paragraph, width)
			line := strings.TrimRightFunc(paragraph[:end], historyWrapSpace)
			m.rows = append(m.rows, historyRow{messageIndex: index, attachmentIndex: -1, linkNumber: linkNumber, text: line, searchStart: start})
			if end == len(paragraph) {
				break
			}
			paragraph = paragraph[end:]
			start += end
		}
	}
	if searchable {
		m.historySearch = append(m.historySearch, historySearchBlock{source, len(prefix), first, len(m.rows)})
	}
}

func historyWrapSpace(r rune) bool {
	return unicode.IsSpace(r) && r != '\u00a0' && r != '\u2007' && r != '\u202f'
}

func historyLineEnd(text string, width int) int {
	end, split, cells, state := 0, 0, 0, -1
	for rest := text; rest != ""; {
		cluster, tail, boundary, next := uniseg.StepString(rest, state)
		cells += boundary >> uniseg.ShiftWidth
		// A space at a wrap boundary does not use a cell in the rendered row.
		if cells > width && end > 0 && strings.TrimRightFunc(cluster, historyWrapSpace) != "" {
			if split > 0 {
				return split
			}
			return end // Split a long word at a grapheme boundary.
		}
		end = len(text) - len(tail)
		switch boundary & uniseg.MaskLine {
		case uniseg.LineCanBreak:
			split = end
		case uniseg.LineMustBreak:
			return end
		}
		rest, state = tail, next
	}
	return end
}

func (m *ui) thumbnailSpace() bool {
	return m.g.supported && m.historyWidth() >= previewWidth+historyMarkerWidth && m.height >= previewHeight+4
}

func (m *ui) loadPreviews(height int) tea.Cmd {
	// Keep the cache while a modal or search changes what is visible.
	if m.newChat != nil || m.search != nil {
		return nil
	}
	if !m.thumbnailSpace() || (m.sidebarWidth() == 0 && m.focus == uiChats) {
		clear(m.previews)
		return nil
	}

	// Keep rendered rows only while their thumbnail is visible. A new entry
	// has a new identity, so results from an earlier view are ignored.
	visible := make(map[string]*photoPreview)
	var cmds []tea.Cmd
	end := min(len(m.rows), m.rowTop+height)
	for _, row := range m.rows[m.rowTop:end] {
		if row.photoRow == 0 {
			continue
		}
		a := m.messages[row.messageIndex].Attachments[row.attachmentIndex]
		key := a.key()
		if visible[key] != nil {
			continue
		}
		if p := m.previews[key]; p != nil {
			visible[key] = p
		} else if cached := m.g.images[key]; cached != nil {
			visible[key] = &photoPreview{rows: cached.lines}
		} else if m.previewsBusy < previewWorkers {
			p := &photoPreview{}
			visible[key] = p
			m.previewsBusy++
			cmds = append(cmds, func() tea.Msg {
				png, err := m.b.preview(a)
				return previewLoaded{key, p, png, err}
			})
		}
	}
	m.previews = visible
	return tea.Batch(cmds...)
}

func (m *ui) historyWidth() int {
	if sidebar := m.sidebarWidth(); sidebar > 0 {
		return m.width - sidebar - 3
	}
	return m.width
}

const historyMarkerWidth = 2

func (m *ui) historyBlockWidth() int {
	width := m.historyWidth()
	return min(width, max(historyMarkerWidth+2, width-width/3))
}

func (m *ui) resumeSelection() {
	switch m.focus {
	case uiChats:
		m.chatScrolled = false
	case uiHistory:
		m.rowScrolled = false
	}
}

func (m *ui) keepSelectionVisible(layout paneLayout) {
	bodyHeight := max(1, layout.bodyHeight)
	if m.chatScrolled {
		m.chatTop = clampTop(m.chatTop, bodyHeight, m.chatListRows())
	} else {
		m.chatTop = m.scrollChats(m.chatTop, m.chatIndex, bodyHeight)
	}
	if m.focus == uiHidden {
		m.hiddenTop = scrollTop(m.hiddenTop, m.hiddenIndex, bodyHeight, len(m.hidden.chats))
	}
	height := max(1, layout.historyHeight)
	if m.rowScrolled {
		m.rowTop = clampTop(m.rowTop, height, len(m.rows))
	} else {
		m.rowTop = scrollTop(m.rowTop, m.rowIndex, height, len(m.rows))
		if len(m.rows) > 0 {
			start := m.rowIndex - m.rows[m.rowIndex].photoRow
			end := m.rowIndex
			if height > previewHeight && start+1 < len(m.rows) && m.rows[start+1].photoRow == 1 {
				end = start + previewHeight
				m.rowTop = min(start, max(m.rowTop, end-height+1))
			}
			if start > 0 && m.rowTop == start && m.rows[start-1].isDate() && end-start+2 <= height {
				m.rowTop--
			}
		}
	}
	if m.search != nil {
		if m.searchingChats() {
			height = bodyHeight
		}
		m.keepSearchVisible(height)
	}
}

func clampTop(top, height, size int) int {
	return min(max(0, top), max(0, size-height))
}

func scrollTop(top, index, height, size int) int {
	return clampTop(max(index-height+1, min(top, index)), height, size)
}

func (m *ui) View() string {
	if m.width < 1 || m.height < 1 {
		return ""
	}
	if m.overlay != "" {
		return m.overlayView()
	}
	return m.mainView()
}

func (m *ui) mainView() string {
	if m.newChat != nil {
		return m.newChatView()
	}
	if m.focus == uiHidden {
		return m.hiddenView()
	}
	layout := m.layout()
	historyLine := func(row int) string {
		if row >= layout.historyHeight {
			return layout.composer[row-layout.historyHeight]
		}
		return m.historyLine(row)
	}
	title := "History"
	if c := m.historyChat; c.ID != 0 {
		title = chatLabel(c.chat, m.chats)
		if m.conversationUnread(c) && m.sidebarWidth() == 0 {
			title = "• " + title
		}
	}
	chatsTitle := "Chats"
	switch m.focus {
	case uiChats:
		chatsTitle = "\x1b[7m" + chatsTitle + "\x1b[27m"
	case uiHistory:
		title = "\x1b[7m" + title + "\x1b[27m"
	}
	var lines []string
	if sidebar := m.sidebarWidth(); sidebar > 0 {
		if layout.header {
			lines = append(lines, pad(chatsTitle, sidebar)+" │ "+ansi.Truncate(title, m.historyWidth(), ""))
		}
		for i := range layout.bodyHeight {
			lines = append(lines, pad(m.chatLine(i), sidebar)+" │ "+historyLine(i))
		}
	} else if m.focus == uiChats {
		lines = append(lines, ansi.Truncate(chatsTitle, m.width, ""))
		for i := range layout.bodyHeight {
			lines = append(lines, ansi.Truncate(m.chatLine(i), m.width, ""))
		}
	} else {
		if layout.header {
			lines = append(lines, ansi.Truncate(title, m.width, ""))
		}
		for i := range layout.bodyHeight {
			lines = append(lines, historyLine(i))
		}
	}
	if m.height >= 2 {
		lines = append(lines, m.footer())
	}
	return strings.Join(lines, "\n")
}

func (m *ui) historyLine(row int) string {
	width := m.historyWidth()
	if m.historyLimit > 0 && len(m.rows) == 0 && row == 0 {
		if m.historyBusy {
			return ""
		}
		return ansi.Truncate("No messages", width, "")
	}
	selectedRow, top := m.rowIndex, m.rowTop
	if m.focus == uiHistory {
		selectedRow, top = m.searchSelection(selectedRow, top)
	}
	index := top + row
	if index >= len(m.rows) {
		return ""
	}
	line := m.rows[index]
	if line.isDate() {
		label := ansi.Truncate(line.text, width, "")
		return strings.Repeat(" ", (width-ansi.StringWidth(label))/2) + "\x1b[2m" + label + "\x1b[22m"
	}
	mark, dot := "  ", "·"
	fromMe := true
	if line.outgoing == nil {
		selected := m.focus != uiChats && line.sameItem(m.rows[selectedRow])
		mark = marker(selected)
		fromMe = m.messages[line.messageIndex].FromMe
	} else if line.outgoingGUID() == "" {
		dot = "◌"
	}
	if mark == "  " && (index == 0 || m.rows[index-1].messageIndex != line.messageIndex ||
		m.rows[index-1].outgoing != line.outgoing || (line.outgoing != nil && line.attachmentIndex >= 0)) {
		mark = "\x1b[2m" + dot + "\x1b[22m "
	}
	blockWidth := m.historyBlockWidth()
	var content string
	if textWidth := blockWidth - ansi.StringWidth(mark); m.search != nil && m.focus == uiHistory && textWidth > 0 {
		content = mark + m.search.highlight(index, line.text, textWidth)
	} else {
		text := m.flash.overlay(flashTarget{uiHistory, index}, line.text, textWidth)
		content = ansi.Truncate(mark+text, blockWidth, "")
	}
	cells := ansi.StringWidth(content)
	if line.alignBlock {
		cells = blockWidth
	}
	if line.photoRow > 0 {
		// Keep fixed-size previews even when a text block would be narrower.
		cells = historyMarkerWidth + previewWidth
		a := m.messages[line.messageIndex].Attachments[line.attachmentIndex]
		// Keep the layout but omit graphics placeholders behind overlays.
		if p := m.previews[a.key()]; m.overlay == "" && p != nil && p.rows != nil {
			content = mark + p.rows[line.photoRow-1]
		}
	}
	if fromMe {
		if line.attachmentIndex < 0 && len(content) > len(mark) {
			content = mark + string(m.accent) + content[len(mark):] + "\x1b[39m"
		}
		return strings.Repeat(" ", max(0, width-cells)) + content
	}
	return content
}

type paneLayout struct {
	bodyHeight, historyHeight int
	composer                  []string
	header                    bool
}

func (m *ui) layout() paneLayout {
	header := m.height != 2 || !m.hasComposer() // Keep room for input in two rows.
	bodyHeight := max(0, m.height-2)
	if !header {
		bodyHeight++
	}
	composer := m.composerLines(bodyHeight)
	return paneLayout{bodyHeight, bodyHeight - len(composer), composer, header}
}

func (m *ui) hasComposer() bool {
	return m.historyChat.ID != 0 && m.focus != uiHidden && (m.sidebarWidth() > 0 || m.focus != uiChats)
}

func (m *ui) footer() string {
	if m.search != nil || m.flash != nil {
		return m.footerContent(m.width)
	}
	var destination string
	switch {
	case m.focus == uiCompose:
		destination = m.historyChat.destinationLabel(m.composeDraft)
	case m.focus == uiHistory && len(m.historyChat.members) > 1:
		destination = m.historyChat.destinationLabel(m.plainDraftKey())
	}
	if destination == "" {
		return m.footerContent(m.width)
	}
	room := m.width - ansi.StringWidth(destination) - 2
	if room <= 0 {
		return ansi.Truncate(destination, m.width, "…")
	}
	return destination + "  " + m.footerContent(room)
}

func (m *ui) footerContent(width int) string {
	if m.flash != nil {
		return m.flash.prompt(width)
	}
	if m.search != nil {
		return ansi.Truncate(m.search.prompt(width), width, "")
	}
	if m.focus == uiReact {
		return ansi.Truncate(m.footerKeys(), width, "…")
	}
	if prefix, err := m.footerError(); err != nil {
		firstLine, _, _ := strings.Cut((*err).Error(), "\n")
		hints := "  Esc Dismiss  F2 Details"
		if width < 40 {
			hints = "  Esc  F2"
		}
		if width < 16 {
			hints = ""
		}
		return ansi.Truncate(prefix+oneLine(firstLine), min(64, width-len(hints)), "…") + hints
	}
	text := m.pendingStatus()
	if text == "" {
		text = m.footerKeys()
	}
	return ansi.Truncate(text, width, "…")
}

func (m *ui) footerKeys() string {
	if m.newChat != nil {
		return m.newChat.keys()
	}
	switch m.focus {
	case uiChats:
		return "? Help  Enter Open  / Search  s Flash  i Compose  n New  m Read  p Pin  h Hide  H Hidden"
	case uiHidden:
		if len(m.hidden.chats) > 0 {
			return "? Help  Esc Back  h Unhide  / Search"
		}
		return "? Help  Esc Back"
	case uiHistory:
		keys := "? Help  i Compose  / Search  s Flash  Esc Chats"
		if len(m.historyChat.members) > 1 {
			keys = "Ctrl+T Destination  " + keys
		}
		a, link := m.selectedAttachment(), m.selectedLink()
		switch {
		case a.isPhoto():
			keys += "  Enter Photo"
		case a.isVideo():
			keys += "  Enter Play"
		case link != "":
			keys += "  Enter Link"
		case m.atLatestMessage() && m.conversationUnread(m.historyChat) && m.rows[m.rowIndex].attachmentIndex < 0:
			keys += "  Enter Read"
		}
		if m.moreHistory {
			keys += "  o Older"
		}
		if m.hasSelectedMessage() {
			item := m.messages[m.rows[m.rowIndex].messageIndex]
			if item.Editable && item.withinEditWindow() {
				keys += "  e Edit"
			}
			keys += "  R Reply  r React"
		}
		return keys
	case uiCompose:
		keys := "Enter Send  Esc Back  Ctrl+G Neovim  Shift+Enter New Line  Ctrl+V Paste"
		if m.failedSendIndex(m.composeDraft) >= 0 {
			keys = "Ctrl+Z Recover Send  " + keys
		}
		if m.composeDraft.guid == "" {
			keys += "  Ctrl+O Attach"
			if len(m.historyChat.members) > 1 {
				keys = "Ctrl+T Destination  " + keys
			}
		}
		return keys
	case uiEdit:
		return "Enter Save  Esc Cancel  Shift+Enter New Line"
	case uiReact:
		keys := "? Help  Esc Back"
		if m.canRemoveReaction() {
			keys += "  7 Remove"
		}
		return keys + "  1 Love  2 Like  3 Dislike  4 Laugh  5 Emphasize  6 Question"
	}
	return ""
}

func (m *ui) composerLines(height int) []string {
	if height == 0 || !m.hasComposer() {
		return nil
	}
	width := m.historyWidth()
	inner := width
	if width >= 8 {
		inner -= 4 // reserve the two sides of the box and their padding
	}
	var prefix, context string
	key := m.plainDraftKey()
	if m.focus == uiCompose {
		key = m.composeDraft
	}
	draft := m.drafts[key]
	if m.focus == uiEdit {
		draft, prefix = &m.editor.draft, "Edit> "
	} else if key.guid != "" {
		context = "Reply to " + m.replyContext
	} else if draft != nil && draft.file != nil {
		prefix, context = "Caption> ", "Ctrl+X Remove: "+oneLine(draft.file.Name)
	}
	if draft == nil {
		draft = &messageDraft{}
	}
	if inner <= len(prefix) {
		prefix = ""
	}
	room := max(1, height-1) // leave one history row if there is room
	var lines []string
	if context != "" && room > 1 {
		lines = append(lines, ansi.Truncate(context, width, ""))
		room--
	}
	focused := m.focus == uiCompose || m.focus == uiEdit
	var style, reset string
	if focused {
		style, reset = "\x1b[1m"+string(m.accent), "\x1b[22;39m"
	}
	input := draft.visibleLines(prefix, inner, min(5, room), focused)
	for i, line := range input {
		if inner < width {
			left, right := "[", "]"
			switch {
			case len(input) == 1:
			case i == 0:
				left, right = "┌", "┐"
			case i == len(input)-1:
				left, right = "└", "┘"
			default:
				left, right = "│", "│"
			}
			line = style + left + reset + " " + pad(line, inner) + " " + style + right + reset
		}
		lines = append(lines, ansi.Truncate(line, width, ""))
	}
	return lines
}

func (d *messageDraft) visibleLines(prefix string, width, limit int, focused bool) []string {
	cursor := " " // Reserve the same cell before and after focus.
	if focused {
		cursor = "▏"
	}
	before := prefix + cleanText(string(d.text[:d.cursor])) + cursor
	lines := strings.Split(ansi.Hardwrap(before, width, true), "\n")
	cursorRow := len(lines) - 1
	tail := ansi.Hardwrap(lines[cursorRow]+cleanText(string(d.text[d.cursor:])), width, true)
	lines = append(lines[:cursorRow], strings.Split(tail, "\n")...)
	top := scrollTop(0, cursorRow, limit, len(lines))
	return lines[top:min(top+limit, len(lines))]
}

func (m *ui) footerError() (prefix string, err *error) {
	switch {
	case m.newChat != nil:
		if m.newChat.err != nil {
			return "Error: ", &m.newChat.err
		}
	case m.actionErr != nil:
		return "Error: ", &m.actionErr
	case m.readFailure.err != nil:
		return "Error: ", &m.readFailure.err
	case m.focus == uiHidden:
	case m.focus == uiCompose && m.drafts[m.composeDraft].inputErr != nil:
		return "Error: ", &m.drafts[m.composeDraft].inputErr
	case m.chatsErr != nil:
		return "Chats: ", &m.chatsErr
	case m.historyErr != nil:
		return "History: ", &m.historyErr
	case m.watchErr != nil:
		return "Reconnecting: ", &m.watchErr
	}
	return "", nil
}

func (m *ui) pendingStatus() string {
	switch {
	case m.newChat != nil:
		if m.newChat.sending {
			return "Sending first message…"
		}
		if m.newChat.loading {
			return "Loading recipients…"
		}
	case m.focus == uiHidden:
	case m.upload != nil:
		if m.upload.size > 0 && m.upload.sent >= m.upload.size {
			return "Waiting for send confirmation…"
		}
		return fmt.Sprintf("Uploading: %d / %d bytes", m.upload.sent, m.upload.size)
	case m.focus == uiCompose && m.drafts[m.composeDraft].input != "":
		return m.drafts[m.composeDraft].input
	case m.historyBusy && m.moreHistory && m.historyLimit > len(m.messages):
		return "Loading older messages…"
	case m.writing && m.sending == nil:
		return "Working…"
	case m.chatsBusy && len(m.chats) == 0:
		return "Loading chats…"
	case m.historyBusy && m.historyChat.ID != 0 && len(m.rows) == 0:
		return "Loading messages…"
	case m.reconnecting:
		return "Reconnecting…"
	case m.videoActive:
		return "Video active…"
	}
	return ""
}

func marker(selected bool) string {
	if selected {
		return "> "
	}
	return "  "
}

func chatMarker(selected, unread bool) string {
	if unread {
		return marker(selected) + "• "
	}
	return marker(selected) + "  "
}

func pad(s string, width int) string {
	s = ansi.Truncate(s, width, "")
	return s + strings.Repeat(" ", width-ansi.StringWidth(s))
}

func chatLabel[T interface{ baseChat() chat }](c chat, chats []T) string {
	name := chatName(c)
	if !slices.ContainsFunc(chats, func(item T) bool {
		other := item.baseChat()
		return other.ID != c.ID && chatName(other) == name
	}) {
		return name
	}
	address := oneLine(c.Identifier)
	if address == "" || slices.ContainsFunc(chats, func(item T) bool {
		other := item.baseChat()
		return other.ID != c.ID && chatName(other) == name && oneLine(other.Identifier) == address
	}) {
		return fmt.Sprintf("%s · %d", name, c.ID)
	}
	return name + " · " + address
}

func chatName(c chat) string {
	if name := oneLine(c.ContactName); name != "" {
		return name
	}
	if name := oneLine(c.Name); name != "" {
		return name
	}
	return fmt.Sprintf("Chat %d", c.ID)
}

func oneLine(s string) string {
	return strings.ReplaceAll(cleanText(s), "\n", " ")
}

func cleanText(s string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r == '\t':
			return ' '
		case r == '\n' || !unicode.IsControl(r):
			return r
		default:
			return -1
		}
	}, s)
}
