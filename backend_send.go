package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

var errSendOutcomeUnknown = errors.New("send outcome unknown. Check Messages before retrying")

const textSendTargetQuery = `
SELECT c.guid, coalesce(c.chat_identifier, '') AS address, coalesce(c.account_id, '') AS account,
       (c.style = 43 OR instr(c.guid, ';+;') > 0) AS is_group,
       (SELECT json_group_array(h.id) FROM chat_handle_join j LEFT JOIN handle h ON h.ROWID = j.handle_id
        WHERE j.chat_id = c.ROWID) AS members,
       (SELECT count(*) FROM chat other WHERE other.chat_identifier = c.chat_identifier COLLATE NOCASE) AS address_count,
       (SELECT coalesce(max(ROWID), 0) FROM message) AS watermark
FROM chat c WHERE c.ROWID = %d AND c.guid <> ''`

func (b backend) send(id int, text string) error {
	if strings.TrimSpace(text) == "" || strings.ContainsRune(text, '\x00') {
		return errors.New("enter a non-empty text message without NUL bytes")
	}
	out, err := b.read("resolve send target", queryMessagesDB+shellQuote(fmt.Sprintf(textSendTargetQuery, id)))
	if err != nil {
		return err
	}
	if len(out) == 0 {
		return fmt.Errorf("chat %d has no Messages GUID", id)
	}
	var rows []struct {
		GUID, Address, Account, Members string
		IsGroup                         int `json:"is_group"`
		AddressCount                    int `json:"address_count"`
		Watermark                       int64
	}
	if err := json.Unmarshal(out, &rows); err != nil {
		return fmt.Errorf("decode send target: %w", err)
	}
	target := rows[0]
	address, service := "", ""
	if target.IsGroup == 0 {
		var members []string
		if err := json.Unmarshal([]byte(target.Members), &members); err != nil {
			return fmt.Errorf("decode send target participants: %w", err)
		}
		parts := strings.Split(target.GUID, ";")
		_, err := normalizeAddress(target.Address)
		if err != nil || target.Account == "" || target.AddressCount != 1 || len(members) != 1 ||
			members[0] != target.Address || len(parts) != 3 || parts[1] != "-" || parts[2] != target.Address {
			return fmt.Errorf("chat %d has no unique account and participant", id)
		}
		service = strings.ToLower(parts[0])
		if service != "any" && service != "imessage" && service != "sms" {
			return fmt.Errorf("chat %d has an unsupported Messages service", id)
		}
		address = target.Address
	}

	// Do not give the neutral database GUID of a direct chat to Messages as a
	// chat specifier. Bind the participant to the chat's account instead.
	command := `exec /usr/bin/osascript -l AppleScript - ` + shellQuote(target.GUID) + " " +
		shellQuote(target.Account) + " " + shellQuote(address) + " " + shellQuote(service) + " " + shellQuote(text) +
		" <<'APPLESCRIPT'\n" + textSendAppleScript + "\nAPPLESCRIPT"
	var result bytes.Buffer
	err = b.runTo("send message", command, &result, 45*time.Second)
	status := strings.TrimSpace(result.String())
	if err == nil {
		switch {
		case strings.HasPrefix(status, "not_started "):
			return fmt.Errorf("message not sent: %s", strings.TrimPrefix(status, "not_started "))
		case status == "submitted":
		case strings.HasPrefix(status, "unknown "):
			err = errors.New(strings.TrimPrefix(status, "unknown "))
		default:
			err = errors.New("invalid Messages submission result")
		}
	}
	// An Apple event can report an error after dispatch. Observe its result,
	// never submit again or accept a receipt from a different conversation.
	if receiptErr := b.confirmTextSend(id, target.GUID, target.Watermark, text); receiptErr != nil {
		return fmt.Errorf("%w: %w", errSendOutcomeUnknown, errors.Join(err, receiptErr))
	}
	return nil
}

const textSendReceiptQuery = `
SELECT c.ROWID AS chat_id, c.guid, m.is_sent AS sent, m.is_finished AS finished, m.error
FROM message m LEFT JOIN chat_message_join j ON j.message_id = m.ROWID LEFT JOIN chat c ON c.ROWID = j.chat_id
WHERE m.ROWID > %d AND m.is_from_me = 1 AND m.text COLLATE BINARY = %s
  AND coalesce(m.associated_message_type, 0) = 0 AND coalesce(m.is_system_message, 0) = 0
  AND m.thread_originator_guid IS NULL AND coalesce(m.cache_has_attachments, 0) = 0
LIMIT 2`

func (b backend) confirmTextSend(id int, guid string, after int64, text string) error {
	command := queryMessagesDB + shellQuote(fmt.Sprintf(textSendReceiptQuery, after, "'"+strings.ReplaceAll(text, "'", "''")+"'"))
	deadline := time.Now().Add(8 * time.Second)
	for {
		out, err := b.read("confirm outgoing message", command)
		if err != nil {
			return err
		}
		if len(out) > 0 {
			var rows []struct {
				ChatID                int `json:"chat_id"`
				GUID                  string
				Sent, Finished, Error int
			}
			if err := json.Unmarshal(out, &rows); err != nil {
				return fmt.Errorf("decode outgoing message: %w", err)
			}
			if len(rows) != 1 {
				return errors.New("multiple new outgoing messages match the text")
			}
			row := rows[0]
			if row.ChatID != 0 && (row.ChatID != id || row.GUID != guid) {
				return errors.New("matching outgoing message is in a different chat")
			}
			if row.Error != 0 {
				return fmt.Errorf("Messages reports send error %d", row.Error)
			}
			if row.ChatID == id && row.Sent != 0 && row.Finished != 0 {
				return nil
			}
		}
		if !time.Now().Before(deadline) {
			return errors.New("no confirmed outgoing message in the selected chat")
		}
		time.Sleep(250 * time.Millisecond)
	}
}

const textSendAppleScript = `on run argv
	set {chatGUID, accountID, address, expectedService, bodyText} to argv
	set dispatched to false
	try
		tell application "Messages"
			if not running then return "not_started Open Messages on the Mac first"
			if address is "" then
				set target to get chat id chatGUID
				considering case
					if id of target is not chatGUID then error "Messages did not resolve the exact chat"
				end considering
			else
				set boundAccount to get account id accountID
				set boundService to service type of boundAccount
				if (expectedService is "imessage" and boundService is not iMessage) or (expectedService is "sms" and boundService is not SMS) then error "Messages account service does not match the chat GUID"
				set participantID to accountID & ":" & address
				set target to get participant id participantID of boundAccount
				considering case
					if id of account of target is not accountID or id of target is not participantID or handle of target is not address then error "Messages did not resolve the exact account and participant"
				end considering
			end if
			if bodyText is "" then return "not_started Empty message"
			set dispatched to true
			send bodyText to target
		end tell
		return "submitted"
	on error detail number code
		if dispatched then return "unknown " & code & ": " & detail
		return "not_started " & code & ": " & detail
	end try
end run`
