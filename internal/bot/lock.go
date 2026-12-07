package bot

import (
	"net"
	"strconv"
)

// Linux abstract sockets are scoped to the network namespace and released
// by the kernel on exit, independently of the database or service directory.
func LockConsumer(id string) (func(), error) {
	if _, err := strconv.ParseUint(id, 10, 64); err != nil {
		return nil, err
	}
	conn, err := net.ListenUnixgram("unixgram", &net.UnixAddr{Name: "@formawatch.telegram." + id, Net: "unixgram"})
	if err != nil {
		return nil, err
	}
	return func() { _ = conn.Close() }, nil
}
