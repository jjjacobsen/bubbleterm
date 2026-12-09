package main

import (
	"regexp"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"
)

type flashTarget struct{ focus, index int }

type flashSearch struct {
	query, keys string
	targets     []flashTarget
	labels      map[flashTarget]string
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
		label := s.labels[target]
		if !strings.HasPrefix(label, keys) {
			continue
		}
		if label == keys {
			m.flash, m.focus = nil, target.focus
			if target.focus == uiChats {
				m.chatIndex = target.index
			} else {
				m.rowIndex = target.index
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
	s.targets = s.targets[:0]
	clear(s.labels)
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
		if width > 4 { // chat marker uses four cells
			for row := range layout.bodyHeight {
				i := m.chatIndexAt(m.chatTop + row)
				if i >= 0 && i < len(m.chats) {
					name := ansi.Truncate(chatLabel(m.chats[i], m.chats), width-4, "")
					if len(flashMatches(pattern, name, &blocked)) > 0 {
						s.targets = append(s.targets, flashTarget{uiChats, i})
					}
				}
			}
		}
	}
	if m.sidebarWidth() > 0 || m.focus == uiHistory {
		m.matchVisibleHistory(pattern, layout.historyHeight, &blocked)
	}
	var first []byte
	for i, used := range blocked {
		if !used {
			first = append(first, 'a'+byte(i))
		}
	}
	if len(first) == 0 {
		return
	}
	// Only the first key must be safe. Use all letters for the remaining keys.
	labelWidth := 1
	for n := len(s.targets) - 1; n >= len(first); n /= 26 {
		labelWidth++
	}
	label := make([]byte, labelWidth)
	for i, target := range s.targets {
		for j := labelWidth - 1; j > 0; j-- {
			label[j] = 'a' + byte(i%26)
			i /= 26
		}
		label[0] = first[i]
		s.labels[target] = string(label)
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
	width := m.historyWidth() - 2 // history marker uses two cells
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
			row := i
			if j > i+1 {
				start, end := line.searchStart+span[0], line.searchStart+span[1]
				for row+1 < j && m.rows[row].searchStart+len(m.rows[row].text) <= start {
					row++
				}
				if m.rows[row].searchStart >= end {
					continue // whitespace discarded by wrapping
				}
			}
			m.flash.targets = append(m.flash.targets, flashTarget{uiHistory, row})
			last = row
			break
		}
		i = j
	}
}

func (s *flashSearch) mark(target flashTarget, mark string) string {
	if s == nil {
		return mark
	}
	label := s.labels[target]
	if label == "" || !strings.HasPrefix(label, s.keys) {
		return mark
	}
	styled := "\x1b[1;7m" + label + "\x1b[22;27m"
	if len(label) == 1 && mark[0] == '>' {
		return mark[:1] + styled + mark[2:]
	}
	return styled + ansi.TruncateLeft(mark, len(label), "")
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
