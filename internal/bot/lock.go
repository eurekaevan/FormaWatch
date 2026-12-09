package bot

import (
	"errors"
	"net"
	"strings"
)

// Linux abstract sockets are scoped to the network namespace and released
// by the kernel on exit, independently of the database or service directory.
// Callers pass a high-entropy key derived from the bot credential so local
// unprivileged users cannot predict and pre-bind the socket name.
func LockConsumer(key string) (func(), error) {
	if len(key) < 16 || len(key) > 64 || strings.ContainsFunc(key, func(r rune) bool {
		return (r < '0' || r > '9') && (r < 'a' || r > 'f')
	}) {
		return nil, errors.New("invalid consumer lock key")
	}
	conn, err := net.ListenUnixgram("unixgram", &net.UnixAddr{Name: "@formawatch.telegram." + key, Net: "unixgram"})
	if err != nil {
		return nil, err
	}
	return func() { _ = conn.Close() }, nil
}
