package main

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"strings"
	"syscall"
)

func (b backend) sendFile(key draftKey, caption string, file draftFile, progress func(int64)) (captionGUID, fileGUID string, err error) {
	id, chatGUID := key.chatID, key.chatGUID
	if strings.ContainsRune(caption, '\x00') {
		return "", "", errors.New("attachment caption contains a NUL byte")
	}
	target, err := b.resolveSendTarget(key)
	if err != nil {
		return "", "", err
	}
	dir, digest, err := b.uploadFile(file, progress)
	if err != nil {
		return "", "", fmt.Errorf("attachment upload failed: %w", err)
	}
	filename := path.Join(dir, file.Name)
	var attempted bool
	defer func() {
		// Messages may still read the staged file after it accepts the send.
		if !attempted {
			command := "/bin/rm -f " + shellQuote(filename) + " && exec /bin/rmdir " + shellQuote(dir)
			err = errors.Join(err, b.runTo("remove unsent staged attachment", command, io.Discard, readTimeout))
		}
	}()
	guard, err := b.reserveSend("attachment", chatGUID, digest)
	if err != nil {
		return "", "", err
	}
	var captionErr error
	if caption != "" {
		captionGUID, captionErr = b.send(key, caption)
		if captionGUID == "" {
			return "", "", errors.Join(fmt.Errorf("attachment not sent: %w", captionErr), releaseSend(guard))
		}
	}
	relative := "~/Library/Messages/Attachments/" + path.Join(path.Base(dir), file.Name)
	match := sendReceiptMatch{filter: fmt.Sprintf(`EXISTS (
SELECT 1 FROM message_attachment_join j JOIN attachment a ON a.ROWID = j.attachment_id
WHERE j.message_id = m.ROWID AND a.filename COLLATE BINARY IN (%s, %s))`, sqlText(filename), sqlText(relative))}
	fileGUID, attempted, err = b.dispatchSend(id, chatGUID, target, "", filename, guard, match)
	if err != nil {
		err = fmt.Errorf("send attachment: %w", err)
	}
	return captionGUID, fileGUID, errors.Join(captionErr, err)
}

func (b backend) uploadFile(a draftFile, progress func(int64)) (string, string, error) {
	if a.Name == "" || a.Name == "." || a.Name == ".." || strings.ContainsAny(a.Name, "/\x00\r\n") {
		return "", "", errors.New("invalid attachment name")
	}
	// O_NONBLOCK lets Stat reject a FIFO without waiting for a writer.
	f, err := os.OpenFile(a.Path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return "", "", err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return "", "", err
	}
	if !info.Mode().IsRegular() || info.Size() != a.Size {
		return "", "", errors.New("attachment is not a regular file of the selected size")
	}

	s, err := b.open()
	if err != nil {
		return "", "", err
	}
	remote := `umask 077
# Messages needs a readable source inside its attachment staging directory.
/bin/mkdir -p "$HOME/Library/Messages/Attachments" || exit 1
cd -P "$HOME/Library/Messages/Attachments" || exit 1
tmp=$(/usr/bin/mktemp -d "$PWD/bubbleterm-upload.XXXXXXXX") || exit 1
trap '/bin/rm -rf "$tmp"' EXIT
trap 'exit 1' HUP INT TERM
file="$tmp"/` + shellQuote(a.Name) + `
/bin/cat > "$file" || exit 1
size=$(/usr/bin/wc -c < "$file") || exit 1
[ "$size" -eq ` + fmt.Sprint(a.Size) + ` ] || { echo 'Incomplete or changed attachment' >&2; exit 1; }
printf '%s\n' "$tmp" || exit 1
trap - EXIT`
	cmd := s.ssh(s.ctx, "--", b.host, "/bin/sh -c "+shellQuote(remote))
	var stdout, stderr bytes.Buffer
	digest := sha256.New()
	cmd.Stdin = &uploadReader{Reader: io.TeeReader(io.LimitReader(f, a.Size+1), digest), progress: progress}
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return "", "", remoteError("stream attachment", err, stderr.Bytes())
	}
	tmp := strings.TrimSuffix(stdout.String(), "\n")
	if !path.IsAbs(tmp) || path.Clean(tmp) != tmp || !strings.HasPrefix(path.Base(tmp), "bubbleterm-upload.") || strings.ContainsAny(tmp, "\x00\r\n") {
		return "", "", errors.New("invalid remote upload path")
	}
	return tmp, fmt.Sprintf("%x", digest.Sum(nil)), nil
}

type uploadReader struct {
	io.Reader
	progress func(int64)
	read     int64
}

func (r *uploadReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	if n > 0 && r.progress != nil {
		r.read += int64(n)
		r.progress(r.read)
	}
	return n, err
}
