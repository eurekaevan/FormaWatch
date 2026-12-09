package config

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

var (
	botToken = regexp.MustCompile(`^[0-9]+:[A-Za-z0-9_-]+$`)
	chatID   = regexp.MustCompile(`^-?[1-9][0-9]{0,17}$`)
)

func Credentials() (token, recipient string, err error) {
	tokenPath := os.Getenv("FORMAWATCH_TELEGRAM_TOKEN_FILE")
	chatPath := os.Getenv("FORMAWATCH_TELEGRAM_CHAT_ID_FILE")
	dir := os.Getenv("CREDENTIALS_DIRECTORY")
	if dir != "" {
		tokenPath = filepath.Join(dir, "telegram_token")
		chatPath = filepath.Join(dir, "telegram_chat_id")
	}
	token, err = readCredential(tokenPath, "telegram_token", dir != "")
	if err != nil {
		return "", "", err
	}
	if !botToken.MatchString(token) {
		return "", "", errors.New("invalid telegram_token credential")
	}
	recipient, err = readCredential(chatPath, "telegram_chat_id", dir != "")
	if err != nil {
		return "", "", err
	}
	if !chatID.MatchString(recipient) {
		return "", "", errors.New("telegram_chat_id credential must be a numeric chat ID")
	}
	return token, recipient, nil
}

func readCredential(path, name string, managed bool) (string, error) {
	if path == "" {
		return "", fmt.Errorf("missing %s credential file", name)
	}
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return "", fmt.Errorf("cannot open %s credential file", name)
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return "", fmt.Errorf("%s credential file must be a private regular file", name)
	}
	mode := info.Mode().Perm()
	stat, hasStat := info.Sys().(*syscall.Stat_t)
	trustedOwner := hasStat && (stat.Uid == 0 || int(stat.Uid) == os.Geteuid())
	private := mode&0077 == 0 || managed && trustedOwner && mode == 0440 && credentialACL(file)
	if !private {
		return "", fmt.Errorf("%s credential file must be a private regular file", name)
	}
	data, err := io.ReadAll(io.LimitReader(file, 513))
	if err != nil || len(data) > 512 {
		return "", fmt.Errorf("cannot read %s credential file", name)
	}
	return strings.TrimSpace(string(data)), nil
}

// systemd can grant the service UID read access to a root-owned credential
// with a POSIX ACL. The mode displays the ACL mask as the group bits.
func credentialACL(file *os.File) bool {
	const (
		headerSize = 4
		entrySize  = 8
		noID       = ^uint32(0)
	)
	var acl [headerSize + 5*entrySize]byte
	n, err := unix.Fgetxattr(int(file.Fd()), "system.posix_acl_access", acl[:])
	if err != nil || n != len(acl) || binary.LittleEndian.Uint32(acl[:headerSize]) != 2 {
		return false
	}
	for i, want := range []struct {
		tag, permission uint16
		id              uint32
	}{
		{0x01, 4, noID},                 // owner: read
		{0x02, 4, uint32(os.Geteuid())}, // named user: service UID, read
		{0x04, 0, noID},                 // owning group: no access
		{0x10, 4, noID},                 // mask: read
		{0x20, 0, noID},                 // other: no access
	} {
		entry := acl[headerSize+i*entrySize:]
		if binary.LittleEndian.Uint16(entry) != want.tag ||
			binary.LittleEndian.Uint16(entry[2:]) != want.permission ||
			binary.LittleEndian.Uint32(entry[4:]) != want.id {
			return false
		}
	}
	return true
}
