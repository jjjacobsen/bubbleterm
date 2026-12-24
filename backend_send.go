package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

var errSendOutcomeUnknown = errors.New("send outcome unknown. Check Messages before sending again")

// The primary chat label can lag transport changes, such as SMS to RCS.
const sendTargetQuery = `
SELECT c.chat_identifier AS address, c.account_id AS account,
       (SELECT group_concat(service) FROM (
          SELECT c.service_name AS service UNION SELECT s.service FROM chat_service s WHERE s.chat = c.ROWID
        ) WHERE service IN ('iMessage', 'SMS', 'RCS')) AS services,
       (c.style = 43 OR instr(c.guid, ';+;') > 0) AS is_group,
       (SELECT json_group_array(h.id) FROM chat_handle_join j LEFT JOIN handle h ON h.ROWID = j.handle_id
        WHERE j.chat_id = c.ROWID) AS members,
       (SELECT coalesce(max(ROWID), 0) FROM message) AS watermark
FROM chat c WHERE c.ROWID = %d AND c.guid COLLATE BINARY = %s`

type sendTarget struct {
	Address, Account, Services, Members string
	IsGroup                             int `json:"is_group"`
	Watermark                           int64
	members                             []string
}

func (t sendTarget) allowsService(service string) bool {
	return slices.Contains(strings.Split(t.Services, ","), service)
}

func sqlText(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "''") + "'"
}

func (b backend) send(key draftKey, text string) (string, error) {
	id, guid := key.chatID, key.chatGUID
	if strings.TrimSpace(text) == "" || strings.ContainsRune(text, '\x00') {
		return "", errors.New("enter a non-empty text message without NUL bytes")
	}
	target, err := b.resolveSendTarget(key)
	if err != nil {
		return "", err
	}
	guard, err := b.reserveSend("text", guid, text)
	if err != nil {
		return "", err
	}
	match := sendReceiptMatch{
		filter:  fmt.Sprintf(textSendReceiptFilter, sqlText(text)),
		matches: func(row sendReceipt) bool { return row.matches(text) },
	}
	result, _, err := b.dispatchSend(id, guid, target, text, "", guard, match)
	return result, err
}

func (b backend) resolveSendTarget(key draftKey) (sendTarget, error) {
	id, guid := key.chatID, key.chatGUID
	if guid == "" {
		return sendTarget{}, errors.New("selected chat has no Messages GUID. Refresh the chat list")
	}
	out, err := b.read("resolve send target", queryMessagesDB+shellQuote(fmt.Sprintf(sendTargetQuery, id, sqlText(guid))))
	if err != nil {
		return sendTarget{}, err
	}
	if len(out) == 0 {
		return sendTarget{}, fmt.Errorf("chat %d no longer matches the selected Messages GUID", id)
	}
	var rows []sendTarget
	if err := json.Unmarshal(out, &rows); err != nil {
		return sendTarget{}, fmt.Errorf("decode send target: %w", err)
	}
	target := rows[0]
	if err := json.Unmarshal([]byte(target.Members), &target.members); err != nil {
		return sendTarget{}, fmt.Errorf("decode send target participants: %w", err)
	}
	members := target.members
	addresses, err := recipientSet(members)
	if err != nil || len(addresses) != len(members) || len(members) == 0 || target.Account == "" || target.Services == "" {
		return sendTarget{}, fmt.Errorf("chat %d has no verifiable account or participants", id)
	}
	if target.IsGroup == 0 {
		if len(members) != 1 || members[0] != target.Address {
			return sendTarget{}, fmt.Errorf("chat %d has no exact direct participant", id)
		}
		if key.address != target.Address {
			return sendTarget{}, fmt.Errorf("chat %d no longer matches the displayed destination", id)
		}
	} else if key.address != "" {
		return sendTarget{}, fmt.Errorf("chat %d is no longer direct", id)
	}
	return target, nil
}

// The bool reports whether Messages may have started dispatch.
func (b backend) dispatchSend(id int, guid string, target sendTarget, text, file, guard string, match sendReceiptMatch) (string, bool, error) {
	// Use the existing chat itself, not an address or a participant that can route elsewhere.
	command := `exec /usr/bin/osascript -l AppleScript - ` + shellQuote(guid) + " " +
		shellQuote(target.Account) + " " + shellQuote(target.Services) + " " + shellQuote(text) + " " + shellQuote(file)
	for _, member := range target.members {
		command += " " + shellQuote(member)
	}
	command += " <<'APPLESCRIPT'\n" + sendAppleScript + "\nAPPLESCRIPT"

	var result bytes.Buffer
	callErr := b.runTo("send message", command, &result, 45*time.Second)
	status := strings.TrimSpace(result.String())
	submittedService := ""
	if callErr == nil {
		switch {
		case status == "not_started chat_unavailable":
			destination := "the selected chat"
			if target.IsGroup == 0 {
				destination = "the chat for " + target.Address
			}
			return "", false, errors.Join(fmt.Errorf("message not sent: Mac Messages cannot find %s. Use the same destination in Messages on your Mac or iPhone", destination), releaseSend(guard))
		case strings.HasPrefix(status, "not_started "):
			return "", false, errors.Join(fmt.Errorf("message not sent: %s", strings.TrimPrefix(status, "not_started ")), releaseSend(guard))
		case strings.HasPrefix(status, "unknown "):
			callErr = errors.New(strings.TrimPrefix(status, "unknown "))
		default:
			if service, ok := strings.CutPrefix(status, "submitted "); ok && target.allowsService(service) {
				submittedService = service
			} else {
				callErr = errors.New("invalid Messages submission result")
			}
		}
	}

	receipt, receiptErr := b.confirmSend(id, guid, target, submittedService, match)
	// Only this dispatch uses the unique staged path. Unlike text, a matching
	// file can confirm the send even if SSH lost the acknowledgment.
	if receiptErr == nil && (callErr == nil || file != "") {
		if err := releaseSend(guard); err != nil {
			return receipt.MessageGUID, true, fmt.Errorf("message confirmed, but could not clear the local retry block: %w", err)
		}
		return receipt.MessageGUID, true, nil
	}
	if callErr == nil {
		return "", true, fmt.Errorf("%w: Messages acknowledged the send, but its local record could not be verified: %w", errSendOutcomeUnknown, receiptErr)
	}
	// An observed text row cannot turn a lost acknowledgment into success.
	if receiptErr == nil {
		state := "sent"
		if receipt.Delivered != 0 {
			state = "delivered"
		}
		receiptErr = fmt.Errorf("Messages shows a matching %s message in this chat (%s), but the sending device is unknown", state, receipt.MessageGUID)
	}
	return "", true, fmt.Errorf("%w: %w", errSendOutcomeUnknown, errors.Join(callErr, receiptErr))
}

// Keep reservations for unknown outcomes across restarts. Do not store the draft body.
func (b backend) reserveSend(kind string, fields ...string) (string, error) {
	dir, err := privateConfigDir()
	if err != nil {
		return "", err
	}
	key := sha256.Sum256([]byte(b.host + "\x00" + strings.Join(fields, "\x00")))
	path := filepath.Join(dir, fmt.Sprintf("%s-send-%x", kind, key))
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if errors.Is(err, os.ErrExist) {
		return "", fmt.Errorf("%w: this %s already has a pending send in the selected chat", errSendOutcomeUnknown, kind)
	}
	if err != nil {
		return "", fmt.Errorf("reserve send: %w", err)
	}
	return path, file.Close()
}

func releaseSend(path string) error {
	if err := os.Remove(path); err != nil {
		return fmt.Errorf("clear local send reservation: %w", err)
	}
	return nil
}

const sendReceiptQuery = `
SELECT c.ROWID AS chat_id, c.guid AS chat_guid, m.guid AS message_guid, m.account_guid AS account,
       m.service, m.is_sent AS sent, m.is_finished AS finished, m.is_delivered AS delivered, m.error,
       m.text, CASE WHEN m.text IS NULL THEN hex(m.attributedBody) END AS body
FROM message m LEFT JOIN chat_message_join j ON j.message_id = m.ROWID LEFT JOIN chat c ON c.ROWID = j.chat_id
WHERE m.ROWID > %d AND m.is_from_me = 1
  AND coalesce(m.associated_message_type, 0) = 0 AND coalesce(m.is_system_message, 0) = 0
  AND coalesce(m.item_type, 0) = 0 AND coalesce(m.schedule_type, 0) = 0 AND coalesce(m.date_retracted, 0) = 0
  AND m.thread_originator_guid IS NULL AND (%s)`

const textSendReceiptFilter = `
(m.text COLLATE BINARY = %[1]s OR (m.text IS NULL AND instr(m.attributedBody, CAST(%[1]s AS BLOB)) > 0))
AND coalesce(m.cache_has_attachments, 0) = 0
AND NOT EXISTS (SELECT 1 FROM message_attachment_join a WHERE a.message_id = m.ROWID)`

type sendReceiptMatch struct {
	filter  string
	matches func(sendReceipt) bool
}

type sendReceipt struct {
	ChatID                           int    `json:"chat_id"`
	ChatGUID                         string `json:"chat_guid"`
	MessageGUID                      string `json:"message_guid"`
	Account, Service, Body           string
	Text                             *string
	Sent, Finished, Delivered, Error int
}

// Match the length-prefixed NSString, not an arbitrary substring of its archive.
var archivedTextStart = regexp.MustCompile(`^040B73747265616D7479706564(?:[0-9A-F]{2}){0,100}?8484084E53537472696E67019[45]84012B`)

func (r sendReceipt) matches(text string) bool {
	if r.Text != nil {
		return *r.Text == text
	}
	prefix := archivedTextStart.FindStringIndex(r.Body)
	if prefix == nil {
		return false
	}
	body, err := hex.DecodeString(r.Body[prefix[1]:])
	if err != nil || len(body) == 0 {
		return false
	}
	n, start := int(body[0]), 1
	switch n {
	case 0x81, 0x82:
		start = 1 + (n-0x80)*2
		if len(body) < start {
			return false
		}
		n = 0
		for i, b := range body[1:start] {
			n |= int(b) << (8 * i)
		}
	default:
		if n > 0x7f {
			return false
		}
	}
	return n == len(text) && len(body) > start+n && body[start+n] == 0x86 && string(body[start:start+n]) == text
}

func (b backend) confirmSend(id int, guid string, target sendTarget, submittedService string, match sendReceiptMatch) (sendReceipt, error) {
	command := queryMessagesDB + shellQuote(fmt.Sprintf(sendReceiptQuery, target.Watermark, match.filter))
	deadline := time.Now().Add(8 * time.Second)
	for {
		out, err := b.read("confirm outgoing message", command)
		if err != nil {
			return sendReceipt{}, err
		}
		if len(out) > 0 {
			var rows []sendReceipt
			if err := json.Unmarshal(out, &rows); err != nil {
				return sendReceipt{}, fmt.Errorf("decode outgoing message: %w", err)
			}
			if match.matches != nil {
				rows = slices.DeleteFunc(rows, func(row sendReceipt) bool { return !match.matches(row) })
			}
			switch len(rows) {
			case 0:
			case 1:
				row := rows[0]
				if row.ChatID != 0 && (row.ChatID != id || row.ChatGUID != guid) {
					return sendReceipt{}, errors.New("matching outgoing message is in a different chat")
				}
				if row.Error != 0 {
					return sendReceipt{}, fmt.Errorf("Messages reports send error %d", row.Error)
				}
				if row.ChatID == id && row.Sent == 1 && row.Finished == 1 {
					if row.Account != target.Account || !target.allowsService(row.Service) ||
						(submittedService != "" && row.Service != submittedService) || row.MessageGUID == "" {
						return sendReceipt{}, errors.New("matching outgoing message has no exact account and service")
					}
					return row, nil
				}
			default:
				return sendReceipt{}, errors.New("multiple new outgoing rows match the send")
			}
		}
		if !time.Now().Before(deadline) {
			return sendReceipt{}, errors.New("no confirmed outgoing message in the selected chat")
		}
		time.Sleep(250 * time.Millisecond)
	}
}

const sendAppleScript = `on run argv
	set {chatGUID, accountID, serviceList, bodyText, attachmentPath} to items 1 thru 5 of argv
	set AppleScript's text item delimiters to ","
	set expectedServices to text items of serviceList
	set AppleScript's text item delimiters to ""
	set expectedMembers to items 6 thru -1 of argv
	set dispatched to false
	try
		tell application "Messages"
			if not running then return "not_started Open Messages on the Mac first"
			try
				set target to get chat id chatGUID
			on error number -1728
				return "not_started chat_unavailable"
			end try
			set targetAccount to account of target
			set liveService to service type of targetAccount as text
			set liveMembers to handle of every participant of target
			considering case
				if id of target is not chatGUID or id of targetAccount is not accountID then error "Messages did not resolve the exact chat and account"
				if expectedServices does not contain liveService then error "Messages service does not match the selected chat"
				if (count of liveMembers) is not (count of expectedMembers) then error "Messages participants do not match the selected chat"
				repeat with member in expectedMembers
					if liveMembers does not contain (contents of member) then error "Messages participants do not match the selected chat"
				end repeat
			end considering
			if attachmentPath is "" then
				set dispatched to true
				send bodyText to target
			else
				set selectedFile to POSIX file attachmentPath as alias
				set dispatched to true
				send selectedFile to target
			end if
		end tell
		return "submitted " & liveService
	on error detail number code
		if dispatched then return "unknown " & code & ": " & detail
		return "not_started " & code & ": " & detail
	end try
end run`
