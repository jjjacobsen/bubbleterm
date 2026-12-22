package main

import (
	"fmt"
	"strings"
	"time"
	"unicode"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"
	"github.com/rivo/uniseg"
)

const (
	chatEntryHeight = 3
	chatNameRow     = chatEntryHeight / 2
	chatMarkerWidth = 4
	avatarWidth     = 6
	avatarBatchSize = 24
)

type avatarRows [chatEntryHeight]string

type chatAvatar struct {
	rows avatarRows
	png  []byte
}

type avatarsLoaded struct {
	avatars map[int]chatAvatar
	err     error
}

func (m *ui) sidebarWidth() int {
	if m.width < 72 {
		return 0
	}
	return min(40, max(30, m.width*2/5))
}

func (m *ui) chatPaneVisible() bool {
	return m.sidebarWidth() > 0 || m.focus == uiChats
}

func (m *ui) chatPaneWidth() int {
	if width := m.sidebarWidth(); width > 0 {
		return width
	}
	return m.width
}

func (m *ui) chatRow(index int) int {
	row := index * chatEntryHeight
	if m.pinnedCount > 0 {
		row++ // Pinned header
		if index >= m.pinnedCount {
			row++ // Recent header
		}
	}
	return row
}

func (m *ui) chatListRows() int {
	if len(m.chats) == 0 {
		return 0
	}
	return m.chatRow(len(m.chats)-1) + chatEntryHeight
}

func (m *ui) chatIndexAt(row int) int {
	if row < 0 || row >= m.chatListRows() {
		return -1
	}
	if m.pinnedCount > 0 {
		row--
		recent := m.pinnedCount * chatEntryHeight
		if row == -1 || row == recent {
			return -1
		}
		if row > recent {
			row--
		}
	}
	return row / chatEntryHeight
}

func (m *ui) scrollChats(top, index, height int) int {
	size := m.chatListRows()
	if size == 0 {
		return 0
	}
	start := m.chatRow(index)
	if height < chatEntryHeight {
		return scrollTop(top, start+chatNameRow, height, size)
	}
	end := start + chatEntryHeight - 1
	top = clampTop(max(end-height+1, min(top, start)), height, size)
	if height > chatEntryHeight && m.pinnedCount > 0 && top == start && (index == 0 || index == m.pinnedCount) {
		top--
	}
	return top
}

func (m *ui) chatSelection() (index, top int) {
	if m.focus == uiChats {
		return m.searchSelection(m.chatIndex, m.chatTop)
	}
	return m.chatIndex, m.chatTop
}

func chatMarkerCells(width int) int {
	switch {
	case width >= 8:
		return chatMarkerWidth
	case width >= 3:
		return 2
	default:
		return 1
	}
}

func sidebarMark(width int, selected, unread bool) string {
	if width == chatMarkerWidth {
		return chatMarker(selected, unread)
	}
	left, right := " ", " "
	if selected {
		left = ">"
	}
	if unread {
		right = "•"
	}
	if width == 2 {
		return left + right
	}
	if selected && unread {
		return "\x1b[7m•\x1b[27m"
	}
	if unread {
		return right
	}
	return left
}

func fitsChatAvatar(width int) bool {
	return width >= chatMarkerWidth+avatarWidth+1+5
}

func (m *ui) chatTextWidth() int {
	width := m.chatPaneWidth()
	textWidth := width - chatMarkerCells(width)
	if fitsChatAvatar(width) {
		textWidth -= avatarWidth + 1
	}
	return textWidth
}

func (m *ui) chatLine(row int) string {
	if len(m.chats) == 0 && row == 0 {
		if len(m.hidden.chats) > 0 {
			return "No visible chats"
		}
		if m.chatsBusy {
			return ""
		}
		return "No chats"
	}
	selected, top := m.chatSelection()
	absolute := top + row
	index := m.chatIndexAt(absolute)
	if index < 0 {
		switch {
		case m.pinnedCount > 0 && absolute == 0:
			return "\x1b[2mPinned\x1b[22m"
		case m.pinnedCount > 0 && m.pinnedCount < len(m.chats) && absolute == m.chatRow(m.pinnedCount)-1:
			return "\x1b[2mRecent\x1b[22m"
		}
		return ""
	}
	c := m.chats[index]
	line := absolute - m.chatRow(index)
	width := m.chatPaneWidth()
	markerWidth := chatMarkerCells(width)
	prefix := strings.Repeat(" ", markerWidth)
	if line == chatNameRow {
		prefix = sidebarMark(markerWidth, index == selected, m.chatUnread(c))
	}
	if fitsChatAvatar(width) {
		avatar := m.avatars[c.ID][line]
		if avatar == "" {
			avatar = avatarInitials(c, line)
		}
		prefix += avatar + " "
	}
	textWidth := m.chatTextWidth()
	if line != chatNameRow || textWidth < 1 {
		return prefix
	}
	name := chatLabel(c, m.chats)
	if m.search != nil && m.focus == uiChats {
		if label, ok := m.search.chatLabels[index]; ok {
			return prefix + m.search.highlight(index, label, textWidth)
		}
	}
	name = ansi.Truncate(name, textWidth, "")
	return prefix + m.flash.overlay(flashTarget{uiChats, index}, name, textWidth)
}

func avatarInitials(c chat, line int) string {
	colors := [...]string{"93;69;139", "43;93;128", "57;105;89", "148;66;95", "133;86;62", "77;85;139"}
	color := colors[uint(c.ID)%uint(len(colors))]
	switch line {
	case 0:
		return "\x1b[38;2;" + color + "m▄████▄\x1b[39m"
	case chatNameRow:
		words := strings.Fields(chatName(c))
		initials := "?"
		if len(words) > 0 {
			initials = avatarInitial(words[0])
		}
		if len(words) > 1 {
			initials += avatarInitial(words[len(words)-1])
		}
		left := (avatarWidth - ansi.StringWidth(initials)) / 2
		return "\x1b[48;2;" + color + "m\x1b[38;2;255;255;255;1m" + strings.Repeat(" ", left) + pad(initials, avatarWidth-left) + "\x1b[22;39;49m"
	default:
		return "\x1b[38;2;" + color + "m▀████▀\x1b[39m"
	}
}

func avatarInitial(word string) string {
	word = strings.TrimLeftFunc(word, unicode.IsPunct)
	initial, _, width, _ := uniseg.FirstGraphemeClusterInString(word, -1)
	if width == 0 {
		return "?"
	}
	return strings.ToUpper(initial)
}

func (m *ui) loadAvatars(height int) tea.Cmd {
	if m.avatarsBusy || time.Now().Before(m.avatarRetryAt) || m.overlay != "" || m.newChat != nil || m.focus == uiHidden ||
		!m.chatPaneVisible() || !fitsChatAvatar(m.chatPaneWidth()) {
		return nil
	}
	_, top := m.chatSelection()
	var chats []chat
	for row, end := top, min(top+height, m.chatListRows()); row < end && len(chats) < avatarBatchSize; {
		i := m.chatIndexAt(row)
		if i < 0 {
			row++ // Section header
			continue
		}
		c := m.chats[i]
		if _, cached := m.avatars[c.ID]; !cached {
			chats = append(chats, c)
		}
		row = m.chatRow(i) + chatEntryHeight
	}
	if len(chats) == 0 {
		return nil
	}
	m.avatarsBusy = true
	graphics := m.g.supported
	return func() tea.Msg {
		data, err := m.b.avatars(chats)
		if err != nil {
			return avatarsLoaded{err: err}
		}
		avatars := make(map[int]chatAvatar, len(chats))
		for _, c := range chats {
			avatars[c.ID] = prepareAvatar(data[c.ID], graphics)
		}
		return avatarsLoaded{avatars: avatars}
	}
}

func (m *ui) finishAvatars(msg avatarsLoaded) {
	m.avatarsBusy = false
	if msg.err != nil {
		// The normal catch-up tick can retry the remote lookup.
		m.avatarRetryAt = time.Now().Add(30 * time.Second)
		return
	}
	if m.avatars == nil {
		m.avatars = make(map[int]avatarRows)
	}
	for id, a := range msg.avatars {
		rows := a.rows
		if len(a.png) > 0 {
			if placed, err := m.g.place(fmt.Sprintf("avatar:%d", id), a.png, avatarWidth, chatEntryHeight); err == nil {
				copy(rows[:], placed)
			}
		}
		m.avatars[id] = rows
	}
}
