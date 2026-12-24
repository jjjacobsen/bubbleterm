package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"unicode/utf8"

	"github.com/charmbracelet/x/term"
)

const usage = `bubbleterm [-host HOST] [command]  (default: mac, no command opens the TUI)
  chats   [-limit N]
  unread  [-limit N]
  history -id ID -guid GUID [-limit N]
  search  -id ID -guid GUID -query TEXT [-limit N]
  send    -id ID -guid GUID (-address IDENTIFIER | -group) < message.txt

Read commands return JSON arrays. Limit: 1..500, default 50, before filtering.
Only send dispatches text. Use one exact chats row. Never retry an uncertain send.`

func cliError(code int, err error) int {
	json.NewEncoder(os.Stderr).Encode(map[string]any{"error": err.Error(), "exit_code": code})
	return code
}

func run(args []string) int {
	global := flag.NewFlagSet("bubbleterm", flag.ContinueOnError)
	global.SetOutput(io.Discard)
	host := global.String("host", "mac", "SSH host")
	err := global.Parse(args)
	if errors.Is(err, flag.ErrHelp) || err == nil && global.Arg(0) == "help" {
		fmt.Println(usage)
		return 0
	}
	if err != nil {
		return cliError(2, err)
	}
	if strings.TrimSpace(*host) == "" {
		return cliError(2, errors.New("-host cannot be empty"))
	}
	b := &backend{host: *host}
	if global.NArg() == 0 {
		if err := errors.Join(runUI(b), b.close()); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		return 0
	}

	command := global.Arg(0)
	flags := flag.NewFlagSet(command, flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	var key draftKey
	var query string
	var group bool
	limit := 50
	switch command {
	case "chats", "unread":
	case "history", "search", "send":
		flags.IntVar(&key.chatID, "id", 0, "chat ID")
		flags.StringVar(&key.chatGUID, "guid", "", "chat GUID")
	default:
		return cliError(2, fmt.Errorf("unknown command %q. See bubbleterm help", command))
	}
	if command == "send" {
		flags.StringVar(&key.address, "address", "", "direct chat identifier")
		flags.BoolVar(&group, "group", false, "group chat")
	} else {
		flags.IntVar(&limit, "limit", limit, "recent rows")
	}
	if command == "search" {
		flags.StringVar(&query, "query", "", "literal text")
	}
	if err := flags.Parse(global.Args()[1:]); errors.Is(err, flag.ErrHelp) {
		fmt.Println(usage)
		return 0
	} else if err != nil {
		return cliError(2, err)
	}
	if flags.NArg() != 0 {
		return cliError(2, errors.New("unexpected argument. See bubbleterm help"))
	}
	if limit < 1 || limit > 500 {
		return cliError(2, errors.New("-limit must be between 1 and 500"))
	}
	if command != "chats" && command != "unread" && (key.chatID <= 0 || strings.TrimSpace(key.chatGUID) == "") {
		return cliError(2, errors.New("provide a positive -id and exact -guid from chats"))
	}
	if command == "search" && strings.TrimSpace(query) == "" {
		return cliError(2, errors.New("search requires a nonempty -query"))
	}

	var result any
	switch command {
	case "chats", "unread":
		result, err = b.cliChats(limit, command == "unread")
	case "history", "search":
		result, err = b.cliHistory(key.chatID, key.chatGUID, limit, query)
	case "send":
		if group == (key.address != "") {
			return cliError(2, errors.New("provide exactly one of -address IDENTIFIER or -group"))
		}
		text, inputErr := stdinMessage()
		if inputErr != nil {
			return cliError(2, inputErr)
		}
		var receipt string
		b.scriptStdin = true
		receipt, err = b.send(key, text)
		if receipt != "" {
			result = map[string]any{"status": "confirmed", "chat_id": key.chatID, "chat_guid": key.chatGUID, "message_guid": receipt}
		}
	}
	// A cleanup failure must not turn a verified send into a retryable error.
	err = errors.Join(err, b.close())
	if err != nil {
		if errors.Is(err, errSendOutcomeUnknown) {
			return cliError(3, err)
		}
		if command != "send" || result == nil {
			return cliError(1, err)
		}
		json.NewEncoder(os.Stderr).Encode(map[string]string{"warning": err.Error()})
	}
	if err := json.NewEncoder(os.Stdout).Encode(result); err != nil {
		if command == "send" {
			return cliError(3, fmt.Errorf("send confirmed but receipt output failed, do not retry: %w", err))
		}
		return cliError(1, err)
	}
	return 0
}

func stdinMessage() (string, error) {
	if term.IsTerminal(os.Stdin.Fd()) {
		return "", errors.New("pipe or redirect message text to stdin")
	}
	const maxText = 16 * 1024
	body, err := io.ReadAll(io.LimitReader(os.Stdin, maxText+1))
	if err != nil {
		return "", fmt.Errorf("read stdin: %w", err)
	}
	text := string(body)
	if len(body) > maxText || !utf8.Valid(body) || strings.TrimSpace(text) == "" || strings.ContainsRune(text, 0) {
		return "", errors.New("stdin must be nonblank UTF-8 text without NUL, at most 16384 bytes")
	}
	return text, nil
}
