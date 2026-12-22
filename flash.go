package main

import (
	"regexp"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"
	"github.com/rivo/uniseg"
)

type flashTarget struct{ focus, index int }
type flashID struct{ focus, item, attachment, link int }

type flashResult struct {
	flashTarget
	id        flashID
	jump, end int // selection index and match end byte offset in the label row
	label     string
}

type flashSearch struct {
	query, keys string
	targets     []flashResult
	byRow       map[flashTarget]int
}

func (m *ui) flashKey(k tea.KeyMsg) {
	s := m.flash
	switch k.Type {
	case tea.KeyEsc:
		m.flash = nil
		return
	case tea.KeyBackspace:
		if s.keys != "" {
			s.keys = s.keys[:len(s.keys)-1]
			return
		}
		_, size := utf8.DecodeLastRuneInString(s.query)
		s.query = s.query[:len(s.query)-size]
	case tea.KeyRunes, tea.KeySpace:
		text := oneLine(string(k.Runes))
		if k.Paste {
			s.keys = ""
			s.query += text
			break
		}
		if k.Alt {
			return
		}
		layout := m.layout()
		for _, r := range text {
			if m.flashLabelKey(r) {
				if m.flash == nil {
					return
				}
				continue
			}
			s.query += string(r)
			m.updateFlash(layout)
		}
		return
	default:
		return
	}
	m.updateFlash(m.layout())
}

func (m *ui) flashLabelKey(r rune) bool {
	s := m.flash
	keys := s.keys + string(r)
	for _, target := range s.targets {
		label := target.label
		if !strings.HasPrefix(label, keys) {
			continue
		}
		if label == keys {
			m.flash, m.focus = nil, target.focus
			if target.focus == uiChats {
				m.chatIndex = target.jump
			} else {
				m.rowIndex = target.jump
			}
		} else {
			s.keys = keys
		}
		return true
	}
	if s.keys != "" {
		s.keys = ""
		return true
	}
	return false
}

func (m *ui) updateFlash(layout paneLayout) {
	s := m.flash
	previous := make(map[flashID]string, len(s.targets))
	for _, result := range s.targets {
		previous[result.id] = result.label
	}
	s.targets = s.targets[:0]
	clear(s.byRow)
	if s.query == "" {
		return
	}
	pattern := regexp.MustCompile("(?i)" + regexp.QuoteMeta(s.query))
	var blocked [26]bool
	if sidebar := m.sidebarWidth(); sidebar > 0 || m.focus == uiChats {
		width := sidebar
		if width == 0 {
			width = m.width
		}
		if width > chatMarkerWidth {
			for row := range layout.bodyHeight {
				i := m.chatIndexAt(m.chatTop + row)
				if i >= 0 && i < len(m.chats) {
					name := ansi.Truncate(chatLabel(m.chats[i], m.chats), width-chatMarkerWidth, "")
					if spans := flashMatches(pattern, name, &blocked); len(spans) > 0 {
						s.targets = append(s.targets, flashResult{
							flashTarget: flashTarget{uiChats, i}, id: flashID{focus: uiChats, item: m.chats[i].ID},
							jump: i, end: spans[0][1],
						})
					}
				}
			}
		}
	}
	if m.sidebarWidth() > 0 || m.focus == uiHistory {
		m.matchVisibleHistory(pattern, layout.historyHeight, &blocked)
	}
	s.assignLabels(blocked, previous)
	for i, result := range s.targets {
		s.byRow[result.flashTarget] = i
	}
}

func (s *flashSearch) assignLabels(blocked [26]bool, previous map[flashID]string) {
	const home = "asdfghjkl"
	const rest = "qwertyuiopzxcvbnm"
	const letters = home + rest
	// Vary the preferred home-row key by query, not by refresh.
	start := 0
	for _, r := range s.query {
		start = (start*31 + int(unicode.ToLower(r))) % len(home)
	}
	first := make([]byte, 0, len(letters))
	for _, key := range home[start:] + home[:start] + rest {
		if !blocked[key-'a'] {
			first = append(first, byte(key))
		}
	}
	pending := s.keys
	s.keys = ""
	if len(first) == 0 {
		return
	}
	// Only the first key must be safe. Use all letters for the remaining keys.
	labelWidth := 1
	for n := len(s.targets) - 1; n >= len(first); n /= len(letters) {
		labelWidth++
	}
	// Reserve reusable labels before assigning any new ones.
	used := make(map[string]bool, len(s.targets))
	for i := range s.targets {
		result := &s.targets[i]
		old := previous[result.id]
		if len(old) == labelWidth && !blocked[old[0]-'a'] && !used[old] {
			result.label = old
			used[old] = true
			if strings.HasPrefix(old, pending) {
				s.keys = pending
			}
		}
	}
	label := make([]byte, labelWidth)
	next := 0
	for i := range s.targets {
		result := &s.targets[i]
		if result.label != "" {
			continue
		}
		for {
			i := next
			next++
			for j := labelWidth - 1; j > 0; j-- {
				label[j] = letters[i%len(letters)]
				i /= len(letters)
			}
			label[0] = first[i]
			if !used[string(label)] {
				result.label = string(label)
				break
			}
		}
	}
}

func flashMatches(pattern *regexp.Regexp, text string, blocked *[26]bool) (spans [][2]int) {
	for offset := 0; offset < len(text); {
		span := pattern.FindStringIndex(text[offset:])
		if span == nil {
			break
		}
		start, end := offset+span[0], offset+span[1]
		spans = append(spans, [2]int{start, end})
		if end < len(text) {
			next, _ := utf8.DecodeRuneInString(text[end:])
			for key := next; ; {
				if key >= 'a' && key <= 'z' {
					blocked[key-'a'] = true
					break
				}
				key = unicode.SimpleFold(key)
				if key == next {
					break
				}
			}
		}
		// Advance one rune from the start to find overlapping matches.
		_, size := utf8.DecodeRuneInString(text[start:])
		offset = start + size
	}
	return spans
}

func (m *ui) matchVisibleHistory(pattern *regexp.Regexp, height int, blocked *[26]bool) {
	width := m.historyBlockWidth() - historyMarkerWidth
	if width <= 0 {
		return
	}
	end := min(len(m.rows), m.rowTop+height)
	b := sort.Search(len(m.historySearch), func(i int) bool { return m.historySearch[i].end > m.rowTop })
	last := -1
	for i := m.rowTop; i < end; {
		line := m.rows[i]
		if line.messageIndex < 0 || line.photoRow != 0 {
			i++
			continue
		}
		text := ansi.Truncate(line.text, width, "")
		j := i + 1
		for b < len(m.historySearch) && m.historySearch[b].end <= i {
			b++
		}
		// Match across soft wraps only when the adjacent text is in the viewport.
		if b < len(m.historySearch) && i >= m.historySearch[b].first && line.searchStart >= 0 && text == line.text {
			block := m.historySearch[b]
			right := line.searchStart + len(text)
			for ; j < min(end, block.end); j++ {
				next := m.rows[j]
				if next.searchStart < right || ansi.StringWidth(next.text) > width {
					break
				}
				right = next.searchStart + len(next.text)
			}
			text = block.text[line.searchStart:right]
		}
		for _, span := range flashMatches(pattern, text, blocked) {
			if last >= 0 && line.sameItem(m.rows[last]) {
				break
			}
			first, labelRow, labelEnd := i, i, span[1]
			if j > i+1 {
				start, end := line.searchStart+span[0], line.searchStart+span[1]
				first = -1
				for row := i; row < j && m.rows[row].searchStart < end; row++ {
					part := m.rows[row]
					if part.text == "" || part.searchStart+len(part.text) <= start {
						continue
					}
					if first < 0 {
						first = row
					}
					labelRow, labelEnd = row, min(end-part.searchStart, len(part.text))
				}
				if first < 0 {
					continue // whitespace discarded by wrapping
				}
			}
			id := flashID{uiHistory, m.messages[line.messageIndex].ID, line.attachmentIndex, line.linkNumber}
			m.flash.targets = append(m.flash.targets, flashResult{
				flashTarget: flashTarget{uiHistory, labelRow}, id: id, jump: first, end: labelEnd,
			})
			last = first
			break
		}
		i = j
	}
}

func (s *flashSearch) overlay(target flashTarget, text string, width int) string {
	if s == nil {
		return text
	}
	i, ok := s.byRow[target]
	if !ok {
		return text
	}
	result := s.targets[i]
	label := result.label
	if label == "" || !strings.HasPrefix(label, s.keys) {
		return text
	}
	text = ansi.Truncate(text, width, "")
	cells := ansi.StringWidth(text)
	if cells < len(label) {
		// A very short row can show only the next keys that will fit.
		start := len(s.keys)
		label = label[start:min(start+cells, len(label))]
	}
	if label == "" {
		return text
	}
	g := uniseg.NewGraphemes(text)
	left := 0
	for g.Next() {
		left += ansi.StringWidth(g.Str())
		if _, end := g.Positions(); end >= result.end {
			break
		}
	}
	if left+len(label) > cells {
		left = max(0, left-len(label))
	}
	right := left + len(label)
	// Replace whole graphemes, padding any uncovered cells of a wide glyph.
	g.Reset()
	cell, start, end, padLeft, padRight := 0, 0, 0, left, 0
	for g.Next() {
		_, end = g.Positions()
		cell += ansi.StringWidth(g.Str())
		if cell <= left {
			start, padLeft = end, left-cell
		}
		if cell >= right {
			padRight = cell - right
			break
		}
	}
	return text[:start] + strings.Repeat(" ", padLeft) + "\x1b[1;7m" + label + "\x1b[22;27m" + strings.Repeat(" ", padRight) + text[end:]
}

func (s *flashSearch) prompt(width int) string {
	hint := ""
	if width >= 30 {
		hint = "  Type label  Esc Cancel"
	}
	room := max(0, width-len(hint)-3)
	query := ansi.TruncateLeft(s.query, max(0, ansi.StringWidth(s.query)-room), "")
	return ansi.Truncate("s "+query+"▏"+hint, width, "")
}
