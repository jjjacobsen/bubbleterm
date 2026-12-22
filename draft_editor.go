package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	tea "github.com/charmbracelet/bubbletea"
)

type draftEdited struct {
	draft *messageDraft
	text  string
	err   error
}

func editInNeovim(draft *messageDraft) tea.Cmd {
	text := string(draft.text)
	return func() tea.Msg {
		dir, err := os.MkdirTemp("", "bubbleterm-draft-*")
		if err != nil {
			return draftEdited{draft: draft, err: err}
		}
		path := filepath.Join(dir, "message.txt")
		if err := os.WriteFile(path, []byte(text+"\n"), 0600); err != nil {
			os.RemoveAll(dir)
			return draftEdited{draft: draft, err: err}
		}
		cmd := exec.Command("nvim", "-n", "-i", "NONE", "+set nobackup nowritebackup noundofile", "+normal! G$", "--", path)
		cmd.Stdout = os.Stdout // Neovim needs the terminal directly, not the frame writer.
		return tea.ExecProcess(cmd, func(err error) tea.Msg {
			defer os.RemoveAll(dir)
			var data []byte
			if err == nil {
				data, err = os.ReadFile(path)
			}
			return draftEdited{draft: draft, text: strings.TrimSuffix(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n"), err: err}
		})()
	}
}

func (m *ui) finishDraftEdit(msg draftEdited) {
	if msg.err != nil {
		err := fmt.Errorf("edit draft in Neovim: %w", msg.err)
		if m.newChat != nil && &m.newChat.draft == msg.draft {
			m.newChat.err = err
		} else {
			m.actionErr = err
		}
		return
	}
	if text := cleanText(msg.text); text != string(msg.draft.text) {
		msg.draft.text = []rune(text)
		msg.draft.cursor = len(msg.draft.text)
	}
}
