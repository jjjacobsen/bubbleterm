package main

import (
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"
)

const (
	chatEntryHeight = 2
	chatNameRow     = 1
	chatMarkerWidth = 4
	avatarWidth     = 4
	avatarBatchSize = 24
)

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

// An entry starts with the shared gap before its name. A section ends with one last gap.
func (m *ui) chatRow(index int) int {
	row := index * chatEntryHeight
	if m.pinnedCount > 0 {
		row++ // Pinned header
		if index >= m.pinnedCount {
			row += 2 // Last avatar edge, then Recent header.
		}
	}
	return row
}

func (m *ui) chatListRows() int {
	if len(m.chats) == 0 {
		return 0
	}
	return m.chatRow(len(m.chats)-1) + chatEntryHeight + 1
}

func (m *ui) chatIndexAt(row int) int {
	if row < 0 || row >= m.chatListRows() {
		return -1
	}
	if m.pinnedCount > 0 {
		row--
		pinnedEnd := m.pinnedCount * chatEntryHeight
		switch {
		case row == -1 || row == pinnedEnd+1:
			return -1
		case row == pinnedEnd:
			return m.pinnedCount - 1 // Last avatar edge.
		case row > pinnedEnd+1:
			row -= 2
		}
	}
	return min(row/chatEntryHeight, len(m.chats)-1)
}

func (m *ui) chatNameIndexAt(row int) int {
	i := m.chatIndexAt(row)
	if i >= 0 && row == m.chatRow(i)+chatNameRow {
		return i
	}
	return -1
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
	if height > chatEntryHeight {
		end++ // Include the bottom of the avatar when it fits.
	}
	top = clampTop(max(end-height+1, min(top, start)), height, size)
	if height > chatEntryHeight+1 && m.pinnedCount > 0 && top == start && (index == 0 || index == m.pinnedCount) {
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
	index := m.chatNameIndexAt(absolute)
	width := m.chatPaneWidth()
	if index < 0 {
		switch {
		case m.pinnedCount > 0 && absolute == 0:
			return "\x1b[2mPinned\x1b[22m"
		case m.pinnedCount > 0 && m.pinnedCount < len(m.chats) && absolute == m.chatRow(m.pinnedCount)-1:
			return "\x1b[2mRecent\x1b[22m"
		case fitsChatAvatar(width):
			return strings.Repeat(" ", chatMarkerWidth) + m.avatarGap(absolute)
		}
		return ""
	}
	c := m.chats[index]
	prefix := sidebarMark(chatMarkerCells(width), index == selected, m.conversationUnread(c))
	if fitsChatAvatar(width) {
		prefix += m.avatarCenter(c.chat) + " "
	}
	textWidth := m.chatTextWidth()
	if textWidth < 1 {
		return prefix
	}
	name := chatLabel(c.chat, m.chats)
	if m.search != nil && m.focus == uiChats {
		if label, ok := m.search.chatLabels[index]; ok {
			return prefix + m.search.highlight(index, label, textWidth)
		}
	}
	name = ansi.Truncate(name, textWidth, "")
	return prefix + m.flash.overlay(flashTarget{uiChats, index}, name, textWidth)
}

func (m *ui) loadAvatars(height int) tea.Cmd {
	if height < 1 || m.overlay != "" || m.newChat != nil || m.focus == uiHidden ||
		!m.chatPaneVisible() || !fitsChatAvatar(m.chatPaneWidth()) {
		return nil
	}
	_, top := m.chatSelection()
	m.placeAvatarStrips(top, height)
	if m.avatarsBusy || time.Now().Before(m.avatarRetryAt) {
		return nil
	}
	var chats []chat
	// A visible gap can contain part of a photo whose name is out of view.
	for row := top - 1; row <= top+height && len(chats) < avatarBatchSize; row++ {
		if i := m.chatNameIndexAt(row); i >= 0 {
			c := m.chats[i]
			if _, cached := m.avatars[c.ID]; !cached {
				chats = append(chats, c.chat)
			}
		}
	}
	if len(chats) == 0 {
		return nil
	}
	m.avatarsBusy = true
	return func() tea.Msg {
		photos, err := m.b.avatars(chats)
		if err != nil {
			return avatarsLoaded{err: err}
		}
		avatars := make(map[int]chatAvatar, len(chats))
		for _, c := range chats {
			avatars[c.ID] = prepareAvatar(photos[c.ID])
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
		m.avatars = make(map[int]chatAvatar)
	}
	for id, a := range msg.avatars {
		m.avatars[id] = a
	}
}
