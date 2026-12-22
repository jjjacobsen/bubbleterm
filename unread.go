package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

const queryMessagesDB = `exec /usr/bin/sqlite3 -batch -bail -readonly -init /dev/null -json "$HOME/Library/Messages/chat.db" `

type readTarget struct {
	id   int
	guid string
}

func (c chat) readTarget() readTarget { return readTarget{c.ID, c.GUID} }

type unreadPosition struct {
	RowID int64 `json:"row_id"`
	Date  int64 `json:"date"`
}

func (p unreadPosition) covers(other unreadPosition) bool {
	return p.RowID >= other.RowID && p.Date >= other.Date
}

type unreadPositions map[readTarget]unreadPosition

// imsg counts older unread rows too. Use the chat's read position and the
// local unread-message index predicates. Tapbacks can count as unread.
const unreadMessages = `
FROM message m
JOIN chat_message_join j ON j.message_id = m.ROWID
JOIN chat c ON c.ROWID = j.chat_id
WHERE m.is_read = 0 AND m.is_from_me = 0 AND m.item_type = 0
  AND m.is_finished = 1 AND m.is_system_message = 0 AND j.filter_action = 0
  AND m.date > c.last_read_message_timestamp`

const unreadChatsQuery = `
SELECT c.ROWID AS id, c.guid, MAX(m.ROWID) AS row_id, MAX(m.date) AS date` + unreadMessages + `
GROUP BY c.ROWID`

func (b backend) unreadChats() (unreadPositions, error) {
	out, err := b.read("read unread state", queryMessagesDB+shellQuote(unreadChatsQuery))
	if err != nil {
		return nil, err
	}
	var rows []struct {
		ID   int    `json:"id"`
		GUID string `json:"guid"`
		unreadPosition
	}
	if len(out) > 0 {
		if err := json.Unmarshal(out, &rows); err != nil {
			return nil, fmt.Errorf("decode unread state: %w", err)
		}
	}
	unread := make(unreadPositions, len(rows))
	for _, row := range rows {
		unread[readTarget{row.ID, row.GUID}] = row.unreadPosition
	}
	return unread, nil
}

// groupid addresses groups, not a direct chat's phone number or email.
// Link to a message that belongs only to the requested direct chat.
const viewChatQuery = `
WITH unread AS (
  SELECT m.ROWID AS row_id, m.date` + unreadMessages + ` AND c.ROWID = %d
)
SELECT
       CASE WHEN target.style = 45 THEN (
         SELECT m.guid FROM chat_message_join j JOIN message m ON m.ROWID = j.message_id
         WHERE j.chat_id = target.ROWID AND j.filter_action = 0
           AND m.item_type = 0 AND m.is_finished = 1 AND m.is_system_message = 0
           AND m.associated_message_type = 0 AND m.date_retracted = 0 AND m.guid <> ''
           AND NOT EXISTS (SELECT 1 FROM chat_message_join other
                           WHERE other.message_id = m.ROWID AND other.chat_id <> j.chat_id)
         ORDER BY j.message_date DESC, j.message_id DESC LIMIT 1
       ) END AS message_guid,
       CASE WHEN target.style = 43 AND NOT EXISTS (SELECT 1 FROM chat other
            WHERE other.ROWID <> target.ROWID AND other.chat_identifier = target.chat_identifier COLLATE NOCASE)
            THEN target.chat_identifier END AS group_route,
       COALESCE((SELECT MAX(row_id) FROM unread), 0) AS row_id,
       COALESCE((SELECT MAX(date) FROM unread), 0) AS date,
       EXISTS (SELECT 1 FROM unread WHERE row_id <= %d AND date <= %d) AS requested_unread
FROM chat AS target WHERE target.ROWID = %d AND target.guid COLLATE BINARY = %s AND target.guid <> ''`

func (b backend) viewChat(target readTarget, through unreadPosition) (unreadPosition, error) {
	guid := sqlText(target.guid)
	query := fmt.Sprintf(viewChatQuery, target.id, through.RowID, through.Date, target.id, guid)
	out, err := b.read("resolve Messages chat", queryMessagesDB+shellQuote(query))
	if err != nil {
		return unreadPosition{}, err
	}
	var rows []struct {
		MessageGUID     string `json:"message_guid"`
		GroupRoute      string `json:"group_route"`
		RequestedUnread int    `json:"requested_unread"`
		unreadPosition
	}
	if len(out) > 0 {
		if err := json.Unmarshal(out, &rows); err != nil {
			return unreadPosition{}, fmt.Errorf("decode Messages chat: %w", err)
		}
	}
	if len(rows) != 1 {
		return unreadPosition{}, fmt.Errorf("cannot verify the Messages GUID for chat %d", target.id)
	}
	current := rows[0]
	if through.RowID == 0 {
		through = current.unreadPosition
	} else if current.RequestedUnread == 0 {
		return through, nil
	} else if !through.covers(current.unreadPosition) {
		return unreadPosition{}, errors.New("new unread messages arrived. Press m to mark them read")
	}
	if through.RowID == 0 {
		return through, nil
	}

	check := `SELECT EXISTS (SELECT 1` + unreadMessages + ` AND c.ROWID = target.ROWID AND m.ROWID <= %d AND m.date <= %d)
FROM chat AS target WHERE target.ROWID = %d AND target.guid COLLATE BINARY = %s`
	command := `detail=$(/usr/bin/osascript -l JavaScript - ` + shellQuote(target.guid) + " " + shellQuote(current.MessageGUID) + " " + shellQuote(current.GroupRoute) + ` <<'JXA'
` + markChatReadAX + `
JXA
) || failed=1
for n in 0 1 2 3 4 5; do
  [ "$n" = 0 ] || /bin/sleep 1
  state=$(/usr/bin/sqlite3 -batch -bail -readonly -init /dev/null "$HOME/Library/Messages/chat.db" ` + shellQuote(fmt.Sprintf(check, through.RowID, through.Date, target.id, guid)) + `) || exit 1
  case "$state" in
    0) exit 0 ;;
    '') printf '%s\n' 'Messages no longer has this chat.'; exit 0 ;;
  esac
done
[ "${failed:-0}" = 0 ] || exit 1
printf '%s\n' "${detail:-Messages still reports this chat as unread after Mark as Read.}"`
	var result bytes.Buffer
	if err := b.runTo("mark chat read", "/bin/sh -c "+shellQuote(command), &result, 0); err != nil {
		return unreadPosition{}, err
	}
	if detail := strings.TrimSpace(result.String()); detail != "" {
		return unreadPosition{}, errors.New(detail)
	}
	return through, nil
}

const markChatReadAX = `
ObjC.import('Cocoa');
ObjC.bindFunction('CGSessionCopyCurrentDictionary', ['id', []]);
ObjC.bindFunction('AXIsProcessTrusted', ['bool', []]);
ObjC.bindFunction('AXUIElementCreateApplication', ['id', ['int']]);
ObjC.bindFunction('AXUIElementSetMessagingTimeout', ['int', ['id', 'float']]);
ObjC.bindFunction('AXUIElementCopyAttributeValue', ['int', ['id', 'id', 'id*']]);
ObjC.bindFunction('AXUIElementCopyActionNames', ['int', ['id', 'id*']]);
ObjC.bindFunction('AXUIElementPerformAction', ['int', ['id', 'id']]);
ObjC.bindFunction('CFEqual', ['bool', ['id', 'id']]);

function requireConsole() {
    const session = ObjC.deepUnwrap($.CGSessionCopyCurrentDictionary());
    if (session && session.CGSSessionScreenIsLocked) throw new Error('Unlock the Mac first');
    if (!session || !session.kCGSSessionOnConsoleKey || !session.kCGSessionLoginDoneKey ||
        session.kCGSSessionUserNameKey !== ObjC.unwrap($.NSUserName())) {
        throw new Error('Log in to the Mac desktop as the SSH user first');
    }
}

function value(el, key) {
    const result = Ref();
    const status = $.AXUIElementCopyAttributeValue(el, key, result);
    if (status === 0) return ObjC.unwrap(result[0]);
    if (status === -25205 || status === -25212) return null;
    throw new Error('Cannot read Messages ' + key + ' (AX error ' + status + ')');
}

const children = el => value(el, 'AXChildren') || [];
const identifier = el => value(el, 'AXIdentifier');

// Follow only anonymous layout groups. Do not descend into the transcript,
// composer, search controls, or conversation rows.
function sidebars(root, depth) {
    if (!depth) return [];
    return children(root).flatMap(el => {
        const id = identifier(el);
        if (id === 'ConversationList') return [el];
        return !id && value(el, 'AXRole') === 'AXGroup' ? sidebars(el, depth - 1) : [];
    });
}

function selectedRow(window, matches) {
    const found = sidebars(window, 6);
    if (found.length !== 1) return null;
    const sidebar = found[0];
    const selected = value(sidebar, 'AXSelectedChildren') || [];
    if (selected.length !== 1 || !value(selected[0], 'AXSelected')) return null;
    const row = selected[0];
    const id = identifier(row);
    if (id) return matches(id) ? row : null;
    // Both list and pinned rows can lack identifiers, and a pin can be absent
    // from AXChildren. Verify ownership here and the exact chat preference in the caller.
    const parent = value(row, 'AXParent');
    return parent && $.CFEqual(parent, sidebar) ? row : null;
}

function actionNames(element) {
    const actions = Ref();
    const status = $.AXUIElementCopyActionNames(element, actions);
    if (status !== 0) throw new Error('Cannot read Messages actions (AX error ' + status + ')');
    return ObjC.deepUnwrap(actions[0]);
}

function readRowAction(row) {
    if (!value(row, 'AXEnabled')) return null;
    const actions = actionNames(row).filter(name => /^(?:Name:)?Mark as Read(?:\n|$)/.test(name));
    return actions.length === 1 ? { element: row, action: actions[0] } : null;
}

function readMenuAction(app) {
    const bar = value(app, 'AXMenuBar');
    if (!bar) return null;
    const menus = children(bar).filter(el => identifier(el) === 'com.messages.conversationsmenu');
    if (menus.length !== 1) return null;
    const items = children(menus[0]).filter(el => value(el, 'AXRole') === 'AXMenu').flatMap(children);
    const commands = items.filter(el => value(el, 'AXRole') === 'AXMenuItem' && identifier(el) === 'mark_as_read');
    if (commands.length !== 1 || !value(commands[0], 'AXEnabled')) return null;
    const command = commands[0];
    return actionNames(command).includes('AXPress') ? { element: command, action: 'AXPress' } : null;
}

function run(args) {
    try {
        return markRead(args);
    } catch (error) {
        return error.message;
    }
}

function routeURL(messageGUID, groupRoute) {
    if (messageGUID) return 'sms://open?message-guid=' + encodeURIComponent(messageGUID);
    if (groupRoute) return 'sms://open?groupid=' + encodeURIComponent(groupRoute);
    return null;
}

function markRead([chatGUID, messageGUID, groupRoute, mode]) {
    requireConsole();
    if (!$.AXIsProcessTrusted()) throw new Error('Grant Accessibility access on the Mac to the SSH process');
    const dryRun = mode === '--dry-run';
    const matches = id => id === 'pinned-' + chatGUID || id === 'list-' + chatGUID;
    const shell = Application.currentApplication();
    shell.includeStandardAdditions = true;
    const selected = () => matches(shell.doShellScript(
        '/usr/bin/defaults read com.apple.MobileSMS CKLastSelectedItemIdentifier 2>/dev/null || true'));
    if (!dryRun && !selected()) {
        const url = routeURL(messageGUID, groupRoute);
        if (!url) throw new Error('Select this chat in Messages on the Mac and retry');
        shell.doShellScript('/usr/bin/open -b com.apple.MobileSMS "' + url + '"');
    }
    const apps = $.NSRunningApplication.runningApplicationsWithBundleIdentifier('com.apple.MobileSMS');
    if (Number(apps.count) !== 1) throw new Error('Open Messages on the Mac first');
    const running = apps.firstObject;
    if (!running.isActive && !dryRun) running.activateWithOptions($.NSApplicationActivateIgnoringOtherApps);
    const app = $.AXUIElementCreateApplication(running.processIdentifier);
    const timeout = $.AXUIElementSetMessagingTimeout(app, 1);
    if (timeout !== 0) throw new Error('Cannot set the Messages AX timeout (AX error ' + timeout + ')');
    const focusedWindow = () => {
        if (!running.isActive) return null;
        const windows = (value(app, 'AXWindows') || []).filter(el => value(el, 'AXSubrole') === 'AXStandardWindow');
        const focused = value(app, 'AXFocusedWindow');
        return windows.length === 1 && focused && $.CFEqual(windows[0], focused) && !value(focused, 'AXMinimized') ? focused : null;
    };
    // Routing and activation can rebuild the sidebar. Wait for the live
    // selection and a read command.
    const deadline = Date.now() + (dryRun ? 0 : 3000);
    let problem;
    do {
        const window = focusedWindow();
        const row = window && selectedRow(window, matches);
        if (!window) {
            problem = 'Keep one Messages window in front with its sidebar visible';
        } else if (!row || !selected()) {
            problem = 'Cannot verify the selected Messages chat';
        } else {
            // Some rows offer Mark as Read even when the menu does not.
            const command = readMenuAction(app) || readRowAction(row);
            if (command) {
                requireConsole();
                const currentWindow = focusedWindow();
                const currentRow = currentWindow && selectedRow(currentWindow, matches);
                if (!currentRow || !$.CFEqual(window, currentWindow) || !$.CFEqual(row, currentRow) || !selected()) {
                    throw new Error('Messages switched chats or windows');
                }
                if (dryRun) return 'Verified exact selected chat and Mark as Read action. No action performed.';
                const status = $.AXUIElementPerformAction(command.element, command.action);
                // If Messages times out, verify the read position without retrying the action.
                if (status !== 0 && status !== -25204) throw new Error('Cannot mark this chat as read (AX error ' + status + ')');
                return;
            }
            problem = 'Messages does not offer Mark as Read for the selected chat';
        }
        if (!dryRun) delay(0.1);
    } while (Date.now() < deadline);
    throw new Error(problem);
}
`
