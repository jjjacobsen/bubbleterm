package main

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
)

type cliChat struct {
	chat
	Unread bool `json:"unread"`
}

// cliChats lists recent imsg rows, not merged or pinned sidebar entries.
// unreadOnly filters within the same limit. It does not find older unread chats
// or chats without messages, and unread state uses the Mac's local read position.
func (b backend) cliChats(limit int, unreadOnly bool) ([]cliChat, error) {
	rows, err := b.recentChats(limit)
	if err != nil {
		return nil, err
	}
	rows = rows[:min(len(rows), limit)]
	if len(rows) == 0 {
		return []cliChat{}, nil
	}
	unread, err := b.unreadChats()
	if err != nil {
		return nil, err
	}
	contacts, err := b.readContacts()
	if err != nil {
		return nil, err
	}
	chats := make([]cliChat, 0, len(rows))
	for _, row := range rows {
		_, isUnread := unread[row.readTarget()]
		if unreadOnly && !isUnread {
			continue
		}
		row.IsGroup = row.IsGroup || strings.Contains(row.GUID, ";+;") || strings.Contains(row.Identifier, ";+;")
		c := row.namedChat(contacts)
		if strings.TrimSpace(c.Name) == "" {
			c.Name = row.DisplayName
		}
		if !c.IsGroup && c.ContactName == "" {
			address, _ := normalizeAddress(c.Identifier)
			c.ContactName = contacts[address].Name
		}
		chats = append(chats, cliChat{chat: c, Unread: isUnread})
	}
	return chats, nil
}

// cliHistory verifies a concrete chat even if it is outside the recent list.
// The optional text filter applies after taking the newest limit messages.
func (b backend) cliHistory(id int, guid string, limit int, query string) ([]message, error) {
	sql := fmt.Sprintf("SELECT EXISTS (SELECT 1 FROM chat WHERE ROWID = %d AND guid COLLATE BINARY = %s) AS matched", id, sqlText(guid))
	out, err := b.read("verify history chat", queryMessagesDB+shellQuote(sql))
	if err != nil {
		return nil, err
	}
	var rows []struct {
		Matched int `json:"matched"`
	}
	if err := json.Unmarshal(out, &rows); err != nil {
		return nil, fmt.Errorf("decode history chat: %w", err)
	}
	if len(rows) != 1 || rows[0].Matched != 1 {
		return nil, fmt.Errorf("chat %d does not match the Messages GUID", id)
	}

	messages, _, err := b.recentMessages([]chat{{ID: id, GUID: guid}}, limit)
	if err != nil {
		return nil, err
	}
	for i := range messages {
		if messages[i].UnsentAt != nil {
			messages[i].Text = ""
		}
	}
	if query != "" {
		query = strings.ToLower(query)
		messages = slices.DeleteFunc(messages, func(m message) bool { return !strings.Contains(strings.ToLower(m.Text), query) })
	}
	if messages == nil {
		return []message{}, nil
	}
	return messages, nil
}
