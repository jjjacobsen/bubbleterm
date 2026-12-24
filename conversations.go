package main

import (
	"encoding/json"
	"fmt"
	"slices"
	"time"
)

// Only a current one-to-one Messages participant on an unambiguous Contacts
// card may join a conversation. Older siblings need not be in imsg's recent list.
const contactChatsQuery = `
SELECT c.ROWID AS id, c.guid, c.chat_identifier AS identifier,
       coalesce(nullif(trim(c.display_name), ''), c.chat_identifier) AS name,
       (SELECT max(message_date) FROM chat_message_join WHERE chat_id = c.ROWID AND filter_action = 0) AS last_date
FROM chat c
JOIN chat_handle_join j ON j.chat_id = c.ROWID
JOIN handle h ON h.ROWID = j.handle_id
WHERE c.style = 45 AND c.guid <> '' AND instr(c.guid, ';+;') = 0
  AND c.chat_identifier = h.id COLLATE BINARY
  AND NOT EXISTS (SELECT 1 FROM chat_handle_join other
                  WHERE other.chat_id = c.ROWID AND other.handle_id <> j.handle_id)
ORDER BY c.ROWID`

type contactChats map[draftKey][]chat

func (b backend) contactChats(contacts contactsByAddress) (contactChats, error) {
	if len(contacts) == 0 {
		return nil, nil
	}
	out, err := b.read("read direct chats", queryMessagesDB+shellQuote(contactChatsQuery))
	if err != nil || len(out) == 0 {
		return nil, err
	}
	var rows []struct {
		chat
		LastDate int64 `json:"last_date"`
	}
	if err := json.Unmarshal(out, &rows); err != nil {
		return nil, fmt.Errorf("decode direct chats: %w", err)
	}
	byCard := make(map[contactCard][]chat)
	for _, row := range rows {
		address, err := normalizeAddress(row.Identifier)
		if err != nil {
			continue
		}
		contact := contacts[address]
		if contact.card == (contactCard{}) {
			continue
		}
		c := row.chat
		c.ContactName = contact.Name
		if row.LastDate != 0 {
			c.LastMessageAt = time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC).Add(time.Duration(row.LastDate))
		}
		byCard[contact.card] = append(byCard[contact.card], c)
	}
	groups := make(contactChats)
	for _, members := range byCard {
		if len(members) > 1 {
			for _, c := range members {
				groups[c.draftKey()] = members
			}
		}
	}
	return groups, nil
}

// chat is the most recently active member. Members stay in chat ID order.
// Identity and writes always use a concrete member, never the sidebar label.
type conversation struct {
	chat
	members []chat
	pinned  bool
}

func (c chat) baseChat() chat { return c }

func (c chat) draftKey() draftKey {
	key := draftKey{chatID: c.ID, chatGUID: c.GUID}
	if !c.IsGroup {
		key.address = c.Identifier
	}
	return key
}

func (c conversation) contains(key draftKey) bool {
	return slices.ContainsFunc(c.members, func(member chat) bool { return member.draftKey() == key.chatKey() })
}

func (c conversation) sameMembers(other conversation) bool {
	return slices.EqualFunc(c.members, other.members, func(a, b chat) bool { return a.draftKey() == b.draftKey() })
}

func (m *ui) conversationIndex(key draftKey) int {
	return slices.IndexFunc(m.chats, func(c conversation) bool { return c.contains(key) })
}

func (m *ui) rebuildChats() {
	latest := m.latestChats
	if opened := m.directoryChat; opened != nil {
		if i := chatIndex(latest, opened.ID); i >= 0 {
			*opened = latest[i]
		} else {
			latest = append(slices.Clip(latest), *opened)
		}
	}
	if len(m.restoredChats) > 0 {
		latest = slices.Clone(latest)
		for i, c := range m.restoredChats {
			if j := chatIndex(latest, c.ID); j >= 0 {
				m.restoredChats[i] = latest[j]
			} else {
				latest = append(latest, c)
			}
		}
	}

	m.chats = m.chats[:0]
	seen := make(map[draftKey]bool)
	for _, c := range m.pins.order(latest) {
		if m.hidden.contains(c) || seen[c.draftKey()] {
			continue
		}
		members := m.contactChats[c.draftKey()]
		if len(members) == 0 {
			members = []chat{c}
		}
		var entry conversation
		for _, member := range members {
			if m.hidden.contains(member) {
				continue
			}
			seen[member.draftKey()] = true
			entry.members = append(entry.members, member)
			entry.pinned = entry.pinned || m.pins.contains(member)
			if entry.ID == 0 || member.LastMessageAt.After(entry.LastMessageAt) {
				entry.chat = member
			}
		}
		m.chats = append(m.chats, entry)
	}
	slices.SortStableFunc(m.chats, func(a, b conversation) int {
		if a.pinned != b.pinned {
			if a.pinned {
				return -1
			}
			return 1
		}
		return b.LastMessageAt.Compare(a.LastMessageAt)
	})
	m.pinnedCount = 0
	for _, c := range m.chats {
		if !c.pinned {
			break
		}
		m.pinnedCount++
	}
}

func (m *ui) switchDestination() {
	c := m.historyChat
	if len(c.members) < 2 || m.focus == uiCompose && m.composeDraft.guid != "" {
		return
	}
	key := m.plainDraftKey()
	if m.focus == uiCompose {
		key = m.composeDraft
	}
	i := slices.IndexFunc(c.members, func(member chat) bool { return member.draftKey() == key })
	m.destination = c.members[(i+1)%len(c.members)].draftKey()
	if m.focus == uiCompose {
		m.startCompose(m.destination, "")
	}
	m.actionErr = nil
}

func (c conversation) destinationLabel(key draftKey) string {
	if key.address == "" {
		return ""
	}
	label := "To: " + oneLine(key.address)
	if slices.ContainsFunc(c.members, func(member chat) bool {
		return member.ID != key.chatID && oneLine(member.Identifier) == oneLine(key.address)
	}) {
		label += fmt.Sprintf(" (chat %d)", key.chatID)
	}
	return label
}
