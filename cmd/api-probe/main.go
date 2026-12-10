// api-probe verifies the production HTTP contracts without third-party dependencies.
package main

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"
	"unsafe"
)

var tokenPattern = regexp.MustCompile(`^[0-9]+:[A-Za-z0-9_-]+$`)

func main() {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DialContext = (&net.Dialer{Timeout: 10 * time.Second}).DialContext
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: 30 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	marketErr := market(ctx, client)
	telegramErr := telegram(ctx, client)
	if marketErr != nil {
		fmt.Fprintf(os.Stderr, "Warframe Market: %v\n", marketErr)
	}
	if telegramErr != nil {
		fmt.Fprintf(os.Stderr, "Telegram getMe: %v\n", telegramErr)
	}
	if marketErr != nil || telegramErr != nil {
		os.Exit(1)
	}
}

func market(ctx context.Context, client *http.Client) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		"https://api.warframe.market/v2/orders/item/rolling_guard/top?rank=0", nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Platform", "pc")
	req.Header.Set("Crossplay", "true")
	req.Header.Set("Language", "en")
	req.Header.Set("User-Agent", "FormaWatch/0.7.0")
	var result struct {
		Version string          `json:"apiVersion"`
		Error   json.RawMessage `json:"error"`
		Data    struct{ Buy, Sell []json.RawMessage }
	}
	if err := probe(client, req, &result); err != nil {
		return err
	}
	if result.Version == "" || string(result.Error) != "null" || result.Data.Buy == nil || result.Data.Sell == nil {
		return errors.New("unexpected API response")
	}
	fmt.Printf("Warframe Market HTTP 200 apiVersion=%s buy=%d sell=%d\n", result.Version, len(result.Data.Buy), len(result.Data.Sell))
	return nil
}

func telegram(ctx context.Context, client *http.Client) error {
	path := os.Getenv("FORMAWATCH_TELEGRAM_TOKEN_FILE")
	managed := false
	if dir := os.Getenv("CREDENTIALS_DIRECTORY"); dir != "" {
		path = filepath.Join(dir, "telegram_token")
		managed = true
	}
	if path == "" {
		return errors.New("pending (no token file supplied)")
	}
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return errors.New("credential file unavailable")
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return errors.New("credential file must be regular and private")
	}
	mode := info.Mode().Perm()
	stat, hasStat := info.Sys().(*syscall.Stat_t)
	trustedOwner := hasStat && (stat.Uid == 0 || int(stat.Uid) == os.Geteuid())
	private := mode&0077 == 0 || managed && trustedOwner && mode == 0440 && credentialACL(file)
	if !private {
		return errors.New("credential file must be regular and private")
	}
	data, err := io.ReadAll(io.LimitReader(file, 513))
	token := strings.TrimSpace(string(data))
	if err != nil || len(data) > 512 || !tokenPattern.MatchString(token) {
		return errors.New("invalid credential")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.telegram.org/bot"+token+"/getMe", nil)
	if err != nil {
		return errors.New("cannot construct request")
	}
	var result struct {
		OK     bool `json:"ok"`
		Result struct {
			IsBot bool `json:"is_bot"`
		} `json:"result"`
	}
	if err := probe(client, req, &result); err != nil {
		return err
	}
	if !result.OK || !result.Result.IsBot {
		return errors.New("unexpected API response")
	}
	fmt.Println("Telegram getMe HTTP 200 ok=true")
	return nil
}

// systemd can grant the service UID read access to a root-owned credential
// with a POSIX ACL. The mode displays the ACL mask as the group bits.
func credentialACL(file *os.File) bool {
	const (
		headerSize = 4
		entrySize  = 8
		noID       = ^uint32(0)
	)
	attr, err := syscall.BytePtrFromString("system.posix_acl_access")
	if err != nil {
		return false
	}
	var acl [headerSize + 5*entrySize]byte
	n, _, errno := syscall.Syscall6(
		syscall.SYS_FGETXATTR,
		file.Fd(),
		uintptr(unsafe.Pointer(attr)),
		uintptr(unsafe.Pointer(&acl[0])),
		uintptr(len(acl)),
		0, 0,
	)
	if errno != 0 || int(n) != len(acl) || binary.LittleEndian.Uint32(acl[:headerSize]) != 2 {
		return false
	}
	for i, want := range []struct {
		tag, permission uint16
		id              uint32
	}{
		{0x01, 4, noID},
		{0x02, 4, uint32(os.Geteuid())},
		{0x04, 0, noID},
		{0x10, 4, noID},
		{0x20, 0, noID},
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

func probe(client *http.Client, req *http.Request, result any) error {
	res, err := client.Do(req)
	if err != nil {
		var network net.Error
		if errors.As(err, &network) && network.Timeout() {
			return errors.New("request timed out")
		}
		return errors.New("transport failure") // net/http errors contain the request URL.
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d", res.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(res.Body, 1<<20+1))
	if err != nil || len(data) > 1<<20 || json.Unmarshal(data, result) != nil {
		return errors.New("invalid JSON response")
	}
	return nil
}
