package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"time"
)

type backend struct {
	host        string
	scriptStdin bool
}

type chat struct {
	LastMessageAt time.Time `json:"last_message_at"`
	ID            int       `json:"id"`
	GUID          string    `json:"guid,omitempty"`
	Name          string    `json:"name"`
	IsGroup       bool      `json:"is_group"`
	ContactName   string    `json:"contact_name,omitempty"`
	Identifier    string    `json:"identifier,omitempty"`
}

type message struct {
	ID              int                      `json:"id"`
	GUID            string                   `json:"guid"`
	Text            string                   `json:"text"`
	Sender          string                   `json:"sender"`
	SenderName      string                   `json:"sender_name"`
	FromMe          bool                     `json:"is_from_me"`
	Editable        bool                     `json:"-"`
	CreatedAt       time.Time                `json:"created_at"`
	UnsentAt        *time.Time               `json:"unsent_at"`
	BalloonBundleID string                   `json:"balloon_bundle_id"`
	Attachments     []attachment             `json:"attachments"`
	Links           []string                 `json:"-"`
	Thread          threadOrigin             `json:"-"`
	MyReactions     map[string]reactionEvent `json:"-"`
	OtherReactions  string                   `json:"-"`
	chat            draftKey
}

func (m message) draftKey() draftKey {
	key := m.chat
	key.guid = m.GUID
	return key
}

func (m message) sameRow(other message) bool {
	return m.ID == other.ID && m.chat == other.chat
}

const imsgPath = "PATH=/opt/homebrew/bin:/usr/local/bin:$PATH "
const imsg = imsgPath + "exec imsg "
const readTimeout = 15 * time.Second

// imsg can outlive a non-interactive SSH channel. Stop it when SSH stdin closes.
const watchCommand = `exec 3<&0
` + imsgPath + `imsg watch --reactions --json &
watcher=$!
( read -r ignored <&3; kill "$watcher" 2>/dev/null ) &
monitor=$!
wait "$watcher"
status=$?
kill "$monitor" 2>/dev/null
exit "$status"`

// Backend values for the same host share one session, even when the UI copies them.
var backendSessions = struct {
	sync.Mutex
	byHost map[string]*sshSession
}{byHost: make(map[string]*sshSession)}

type sshSession struct {
	ctx    context.Context
	cancel context.CancelFunc
	dir    string

	mu                    sync.Mutex
	started               bool
	notificationDirectory notificationDirectory
}

func (b backend) session() (*sshSession, error) {
	backendSessions.Lock()
	defer backendSessions.Unlock()
	if s, ok := backendSessions.byHost[b.host]; ok {
		if s == nil {
			return nil, context.Canceled
		}
		return s, nil
	}
	// A short, private path keeps the control socket within the Unix socket limit.
	dir, err := os.MkdirTemp("/tmp", "bubbleterm-")
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := &sshSession{ctx: ctx, cancel: cancel, dir: dir}
	backendSessions.byHost[b.host] = s
	return s, nil
}

func (s *sshSession) ssh(ctx context.Context, opts ...string) *exec.Cmd {
	args := []string{
		"-T", "-o", "BatchMode=yes", "-o", "ConnectTimeout=10",
		"-o", "ServerAliveInterval=15", "-o", "ServerAliveCountMax=2",
		"-o", "ControlMaster=auto", "-o", "ControlPersist=60", "-S", s.dir + "/socket",
	}
	return exec.CommandContext(ctx, "ssh", append(args, opts...)...)
}

func (s *sshSession) start(host string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.started {
		return nil
	}
	// Establish the master before parallel reads and watch can race to create it.
	ctx, cancel := context.WithTimeout(s.ctx, readTimeout)
	defer cancel()
	out, err := s.ssh(ctx, "-fN", "--", host).CombinedOutput()
	if err != nil {
		return remoteError("open SSH connection", errors.Join(ctx.Err(), err), out)
	}
	s.started = true
	return nil
}

func (b backend) close() error {
	backendSessions.Lock()
	s := backendSessions.byHost[b.host]
	backendSessions.byHost[b.host] = nil
	backendSessions.Unlock()
	if s == nil {
		return nil
	}
	s.cancel()
	s.mu.Lock()
	defer s.mu.Unlock()

	var exitErr error
	if _, err := os.Stat(s.dir + "/socket"); err == nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		out, err := s.ssh(ctx, "-O", "exit", "--", b.host).CombinedOutput()
		if err != nil {
			exitErr = remoteError("close SSH connection", err, out)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		exitErr = err
	}
	return errors.Join(exitErr, os.RemoveAll(s.dir))
}

func (b backend) open() (*sshSession, error) {
	s, err := b.session()
	if err != nil {
		return nil, err
	}
	if err := s.start(b.host); err != nil {
		return nil, err
	}
	return s, nil
}

func remoteError(op string, err error, out []byte) error {
	if detail := strings.TrimSpace(string(out)); detail != "" {
		return fmt.Errorf("%s: %w: %s", op, err, detail)
	}
	return fmt.Errorf("%s: %w", op, err)
}

func (b backend) read(op, remote string) ([]byte, error) {
	var out bytes.Buffer
	if err := b.runTo(op, remote, &out, readTimeout); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

func (b backend) run(op, remote string) error {
	return b.runTo(op, remote, io.Discard, 0)
}

func (b backend) runTo(op, remote string, out io.Writer, timeout time.Duration) error {
	s, err := b.open()
	if err != nil {
		return err
	}
	ctx := s.ctx
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	// Headless sends can run on a shared Linux relay. Keep the body and
	// receipt query out of local SSH process arguments.
	var input io.Reader
	if b.scriptStdin {
		input = strings.NewReader(remote + "\n")
		remote = "/bin/sh -s"
	}
	cmd := s.ssh(ctx, "--", b.host, remote)
	cmd.Stdin = input
	var stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = out, &stderr
	if err := cmd.Run(); err != nil {
		return remoteError(op, errors.Join(ctx.Err(), err), stderr.Bytes())
	}
	return nil
}

func readRows[T any](b backend, op, remote string) ([]T, error) {
	out, err := b.read(op, imsg+remote)
	if err != nil {
		return nil, err
	}
	d := json.NewDecoder(bytes.NewReader(out))
	var rows []T
	for {
		var row T
		if err := d.Decode(&row); err == io.EOF {
			return rows, nil
		} else if err != nil {
			return nil, fmt.Errorf("decode %s: %w", op, err)
		}
		rows = append(rows, row)
	}
}

type listedChat struct {
	chat
	DisplayName  string   `json:"display_name"`
	Participants []string `json:"participants"`
}

func (row listedChat) namedChat(contacts contactsByAddress) chat {
	c := row.chat
	name := strings.TrimSpace(c.Name)
	if c.IsGroup && len(row.Participants) != 0 && strings.TrimSpace(row.DisplayName) == "" &&
		(name == "" || name == c.Identifier || name == c.GUID) {
		if name := contacts.groupName(row.Participants); name != "" {
			c.Name = name
		}
	}
	return c
}

func (b backend) recentChats(limit int) ([]listedChat, error) {
	return readRows[listedChat](b, "list chats", fmt.Sprintf("chats --limit %d --json", limit))
}

func (b backend) chats() ([]chat, contactChats, unreadPositions, error) {
	rows, err := b.recentChats(100)
	if err != nil {
		return nil, nil, nil, err
	}
	session, err := b.session()
	if err != nil {
		return nil, nil, nil, err
	}
	d := &session.notificationDirectory
	if ready := d.refresh(b.readContacts); ready != nil {
		<-ready
	}
	d.mu.Lock()
	contacts := d.names
	d.mu.Unlock()
	groups, err := b.contactChats(contacts)
	if err != nil {
		return nil, nil, nil, err
	}
	chats := make([]chat, 0, len(rows))
	for _, row := range rows {
		chats = append(chats, row.namedChat(contacts))
	}
	d.updateChats(chats)
	unread, err := b.unreadChats()
	return chats, groups, unread, err
}

func (b backend) recentMessages(chats []chat, limit int) ([]message, bool, error) {
	var rows []message
	// Each member can contribute the entire page. Keep only the newest rows
	// across all members. The extra row tells us whether an older page exists.
	for _, c := range chats {
		items, err := readRows[message](b, "read history", fmt.Sprintf("history --chat-id %d --limit %d --attachments --json", c.ID, limit+1))
		if err != nil {
			return nil, false, fmt.Errorf("chat %d: %w", c.ID, err)
		}
		key := c.draftKey()
		for i := range items {
			items[i].chat = key
		}
		rows = append(rows, items...)
	}
	slices.SortStableFunc(rows, func(a, b message) int {
		if order := a.CreatedAt.Compare(b.CreatedAt); order != 0 {
			return order
		}
		return a.ID - b.ID
	})
	more := len(rows) > limit
	rows = rows[max(0, len(rows)-limit):]
	for i := range rows {
		rows[i].Attachments = visibleAttachments(rows[i].Attachments)
		if rows[i].SenderName == "" {
			rows[i].SenderName = rows[i].Sender
		}
		if rows[i].UnsentAt != nil && rows[i].Text == "" && len(rows[i].Attachments) == 0 {
			rows[i].Text = "[Unsent message]"
		}
	}
	return rows, more, nil
}

func (b backend) history(chats []chat, limit int) ([]message, bool, error) {
	rows, more, err := b.recentMessages(chats, limit)
	if err != nil {
		return nil, false, err
	}
	if err := b.loadEditEligibility(rows); err != nil {
		return nil, false, err
	}
	if err := b.loadHistoryDetails(rows); err != nil {
		return nil, false, err
	}
	if err := b.loadHistoryLinks(rows); err != nil {
		return nil, false, err
	}
	if err := b.loadHistoryThreads(rows); err != nil {
		return nil, false, err
	}
	return rows, more, nil
}

func shellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "'\\''") + "'"
}

// watch blocks until the stream stops or close cancels it.
func (b backend) watch(onEvent func(context.Context, json.RawMessage)) error {
	s, err := b.open()
	if err != nil {
		return err
	}
	cmd := s.ssh(s.ctx, "--", b.host, watchCommand)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	defer stdin.Close()
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start watch: %w", err)
	}
	d := json.NewDecoder(stdout)
	var row json.RawMessage
	for {
		if err := d.Decode(&row); err != nil {
			if err != io.EOF {
				_ = cmd.Process.Kill()
			}
			waitErr := cmd.Wait()
			if s.ctx.Err() != nil {
				return s.ctx.Err()
			}
			if err != io.EOF {
				return fmt.Errorf("decode watch event: %w", err)
			}
			if waitErr != nil {
				return remoteError("watch", waitErr, stderr.Bytes())
			}
			return io.EOF
		}
		onEvent(s.ctx, row)
	}
}
