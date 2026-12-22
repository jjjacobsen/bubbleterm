package main

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	tea "github.com/charmbracelet/bubbletea"
)

type reactionTarget struct {
	draftKey
	part, attachment string
}

func (t reactionTarget) samePart(other reactionTarget) bool {
	return t.draftKey == other.draftKey && t.part == other.part
}

type outgoingReaction struct {
	target reactionTarget
	kind   int // 0 removes the reaction
}

type reactionFinished struct{ err error }

func (m *ui) chooseReaction(row historyRow) {
	item := m.messages[row.messageIndex]
	if item.GUID == "" || item.UnsentAt != nil {
		return
	}
	target := reactionTarget{draftKey: m.plainDraftKey(), part: "0"}
	target.guid = item.GUID
	if row.attachmentIndex >= 0 {
		target.attachment = item.Attachments[row.attachmentIndex].Filename
		if target.attachment == "" {
			m.actionErr = errors.New("selected attachment has no Messages filename")
			return
		}
	} else if item.BalloonBundleID != linkBalloon && len(item.Attachments) == 1 &&
		strings.TrimSpace(strings.ReplaceAll(item.Text, "\ufffc", "")) != "" {
		// The helper supports a single leading attachment followed by a caption.
		target.part = "1"
	}
	m.focus, m.reactionChoice, m.actionErr = uiReact, target, nil
}

func (m *ui) reactionMessage(target reactionTarget) *message {
	if target.chatKey() == m.plainDraftKey() {
		if i := slices.IndexFunc(m.messages, func(item message) bool { return item.GUID == target.guid }); i >= 0 {
			return &m.messages[i]
		}
	}
	return nil
}

func (m *ui) reactionBeforeQueue(target reactionTarget) int {
	if m.reacting != nil && m.reacting.target.samePart(target) {
		return m.reacting.kind
	}
	if item := m.reactionMessage(target); item != nil {
		return item.MyReactions[target.part].Kind
	}
	return 0
}

func (m *ui) queuedReactionIndex(target reactionTarget) int {
	return slices.IndexFunc(m.pendingOutgoing, func(action outgoingAction) bool {
		reaction, ok := action.(*outgoingReaction)
		return ok && reaction.target.samePart(target)
	})
}

func (m *ui) canRemoveReaction() bool {
	target := m.reactionChoice
	kind := m.reactionBeforeQueue(target)
	if i := m.queuedReactionIndex(target); i >= 0 {
		kind = m.pendingOutgoing[i].(*outgoingReaction).kind
	}
	return kind >= 2000 && kind < 2000+len(tapbacks)
}

func (m *ui) queueReaction(kind int) {
	target := m.reactionChoice
	m.focus, m.actionErr = uiHistory, nil
	if i := m.queuedReactionIndex(target); i >= 0 {
		if m.pendingOutgoing[i].(*outgoingReaction).kind == kind {
			return
		}
		m.pendingOutgoing = slices.Delete(m.pendingOutgoing, i, i+1)
	}
	if kind != m.reactionBeforeQueue(target) {
		m.pendingOutgoing = append(m.pendingOutgoing, &outgoingReaction{target, kind})
	}
	m.setHistory(m.messages, false)
}

func (reaction *outgoingReaction) start(m *ui) tea.Cmd {
	m.reacting = reaction
	return func() tea.Msg { return reactionFinished{m.b.react(reaction.target, reaction.kind)} }
}

func (m *ui) finishReaction(err error) tea.Cmd {
	reaction := m.reacting
	m.reacting = nil
	target := reaction.target
	if err == nil {
		if item := m.reactionMessage(target); item != nil {
			item.setOwnReaction(target.part, reactionEvent{Kind: reaction.kind})
		}
		m.queueRead(readRequest{id: target.chatID, action: fmt.Sprintf("reacted in chat %d, but could not mark it read", target.chatID), quiet: true})
	} else {
		// The Mac may have applied the action. Do not dispatch dependent changes.
		m.pendingOutgoing = slices.DeleteFunc(m.pendingOutgoing, func(action outgoingAction) bool {
			next, ok := action.(*outgoingReaction)
			return ok && next.target.draftKey == target.draftKey
		})
		m.actionErr = fmt.Errorf("chat %d: %w\nCheck Messages before retrying", target.chatID, err)
	}
	if target.chatKey() == m.plainDraftKey() {
		// A watch refresh can have read the old reaction before the helper finished.
		m.historyVersion++
		m.setHistory(m.messages, false)
		if m.search != nil && m.focus == uiHistory {
			m.updateSearch()
		}
	}
	return m.refresh()
}

func (m *ui) ownReactionLabel(item message) string {
	mine := make(map[string]string, len(item.MyReactions))
	for part, event := range item.MyReactions {
		if symbol := oneLine(event.symbol()); symbol != "" {
			mine[part] = symbol
		}
	}
	showPending := func(reaction *outgoingReaction) {
		if reaction != nil && reaction.target.guid == item.GUID && reaction.target.chatKey() == m.plainDraftKey() {
			symbol := "remove"
			if reaction.kind != 0 {
				symbol = (reactionEvent{Kind: reaction.kind}).symbol()
			}
			mine[reaction.target.part] = "◌ " + symbol
		}
	}
	showPending(m.reacting)
	for _, action := range m.pendingOutgoing {
		if reaction, ok := action.(*outgoingReaction); ok {
			showPending(reaction)
		}
	}
	var labels []string
	for _, part := range slices.Sorted(maps.Keys(mine)) {
		labels = append(labels, mine[part])
	}
	return strings.Join(labels, " ")
}
