package config

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
)

var (
	botToken = regexp.MustCompile(`^[0-9]+:[A-Za-z0-9_-]+$`)
	chatID   = regexp.MustCompile(`^-?[1-9][0-9]{0,17}$`)
)

func Credentials() (token, recipient string, err error) {
	tokenPath := os.Getenv("FORMAWATCH_TELEGRAM_TOKEN_FILE")
	chatPath := os.Getenv("FORMAWATCH_TELEGRAM_CHAT_ID_FILE")
	if dir := os.Getenv("CREDENTIALS_DIRECTORY"); dir != "" {
		tokenPath = filepath.Join(dir, "telegram_token")
		chatPath = filepath.Join(dir, "telegram_chat_id")
	}
	token, err = readCredential(tokenPath, "telegram_token")
	if err != nil {
		return "", "", err
	}
	if !botToken.MatchString(token) {
		return "", "", errors.New("invalid telegram_token credential")
	}
	recipient, err = readCredential(chatPath, "telegram_chat_id")
	if err != nil {
		return "", "", err
	}
	if !chatID.MatchString(recipient) {
		return "", "", errors.New("telegram_chat_id credential must be a numeric chat ID")
	}
	return token, recipient, nil
}

func readCredential(path, name string) (string, error) {
	if path == "" {
		return "", fmt.Errorf("missing %s credential file", name)
	}
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return "", fmt.Errorf("cannot open %s credential file", name)
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
		return "", fmt.Errorf("%s credential file must be regular with no group or other permissions", name)
	}
	data, err := io.ReadAll(io.LimitReader(file, 513))
	if err != nil || len(data) > 512 {
		return "", fmt.Errorf("cannot read %s credential file", name)
	}
	return strings.TrimSpace(string(data)), nil
}
