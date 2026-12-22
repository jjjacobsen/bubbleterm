package main

import (
	"errors"
	"fmt"
	"slices"

	tea "github.com/charmbracelet/bubbletea"
)

type outgoingAction interface {
	start(*ui) tea.Cmd
}

type outgoingSend struct {
	key          draftKey
	replyContext string
	body         string
	file         *draftFile
	guid         string
	fileGUID     string
	err          error
}

func (send *outgoingSend) failed() bool {
	return send.err != nil && ((send.body != "" && send.guid == "") || (send.file != nil && send.fileGUID == ""))
}

type sendFinished struct {
	guid, fileGUID string
	err            error
}

func (m *ui) plainDraftKey() draftKey {
	return draftKey{chatID: m.historyChat.ID, chatGUID: m.historyChat.GUID}
}

func (key draftKey) chatKey() draftKey {
	key.guid = ""
	return key
}

func (m *ui) queueSend(key draftKey, draft *messageDraft, body string) {
	send := &outgoingSend{key: key, replyContext: m.replyContext, body: body, file: draft.file}
	m.outgoing = append(m.outgoing, send)
	m.pendingOutgoing = append(m.pendingOutgoing, send)
	*draft = messageDraft{}
	if key.guid != "" {
		m.startCompose(key.chatKey(), "")
	}
	m.actionErr, m.rowScrolled = nil, false
	m.setHistory(m.messages, true)
}

func (m *ui) outgoingBusy() bool {
	return m.writing || m.reacting != nil || m.viewing.target.id != 0
}

func (m *ui) startNextOutgoing() tea.Cmd {
	if len(m.pendingOutgoing) == 0 || m.outgoingBusy() {
		return nil
	}
	next := m.pendingOutgoing[0]
	m.pendingOutgoing[0] = nil
	m.pendingOutgoing = m.pendingOutgoing[1:]
	return next.start(m)
}

func (send *outgoingSend) start(m *ui) tea.Cmd {
	m.sending, m.writing = send, true
	key, body := send.key, send.body
	if send.file != nil {
		file := *send.file
		upload := &fileUpload{size: file.Size, updates: make(chan int64, 1)}
		m.upload = upload
		return tea.Batch(func() tea.Msg {
			defer close(upload.updates)
			guid, fileGUID, err := m.b.sendFile(key.chatID, key.chatGUID, body, file, upload.report)
			return sendFinished{guid, fileGUID, err}
		}, func() tea.Msg { return upload.wait(m.done) })
	}
	return func() tea.Msg {
		if key.guid != "" {
			guid, err := m.b.reply(key.chatID, key.chatGUID, key.guid, body)
			return sendFinished{guid: guid, err: err}
		}
		guid, err := m.b.send(key.chatID, key.chatGUID, body)
		return sendFinished{guid: guid, err: err}
	}
}

func (m *ui) finishSend(msg sendFinished) tea.Cmd {
	send := m.sending
	m.sending, m.upload, m.writing = nil, nil, false
	send.guid, send.fileGUID, send.err = msg.guid, msg.fileGUID, msg.err
	if msg.fileGUID != "" {
		send.file.cleanup()
		send.file.Temporary = false
	}
	if msg.guid != "" || msg.fileGUID != "" {
		m.queueRead(readTarget{send.key.chatID, send.key.chatGUID}, fmt.Sprintf("message sent to chat %d, but could not mark it read", send.key.chatID))
	}
	if msg.err != nil {
		m.actionErr = fmt.Errorf("chat %d: %w", send.key.chatID, msg.err)
		if send.failed() {
			m.actionErr = fmt.Errorf("%w\nCtrl+Z recovers unsent or unconfirmed content in an empty composer for this chat", m.actionErr)
		}
	}
	if deferred := m.deferredSendHistory; deferred != nil && m.currentHistory(*deferred) {
		m.applyHistory(*deferred)
	} else if send.key.chatKey() == m.plainDraftKey() {
		m.setHistory(m.messages, false)
	}
	m.deferredSendHistory = nil
	return m.refresh()
}

func (m *ui) failedSendIndex(key draftKey) int {
	return slices.IndexFunc(m.outgoing, func(send *outgoingSend) bool {
		return send.failed() && send.key.chatKey() == key.chatKey()
	})
}

func (draft *messageDraft) empty() bool {
	return len(draft.text) == 0 && draft.file == nil && draft.input == ""
}

func (m *ui) recoverSend(key draftKey, draft *messageDraft) {
	i := m.failedSendIndex(key)
	if i < 0 {
		return
	}
	send := m.outgoing[i]
	target := m.drafts[send.key]
	if !draft.empty() || !target.empty() {
		m.actionErr = errors.New("use an empty composer to recover the send. The original draft must also be empty")
		return
	}
	m.startCompose(send.key, send.replyContext)
	*target = messageDraft{}
	if send.guid == "" {
		target.insert(send.body)
		send.body = ""
	}
	if send.fileGUID == "" {
		target.file, send.file = send.file, nil
	}
	m.removeReconciledSends()
	m.actionErr = nil
	if errors.Is(send.err, errSendOutcomeUnknown) {
		m.actionErr = send.err
	}
}

func (m *ui) removeReconciledSends() {
	m.outgoing = slices.DeleteFunc(m.outgoing, func(send *outgoingSend) bool {
		return send.body == "" && send.file == nil
	})
}

func (row historyRow) outgoingGUID() string {
	if row.attachmentIndex >= 0 {
		return row.outgoing.fileGUID
	}
	return row.outgoing.guid
}
