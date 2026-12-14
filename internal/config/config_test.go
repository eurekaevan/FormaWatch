package config

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

const minimal = `
[[watch]]
id = "rolling-r0"
slug = "rolling_guard"
side = "sell"
target_platinum = 15
rank = 0
interval = "75s"
cooldown = "0s"
crossplay = false
`

func TestLoad(t *testing.T) {
	path := write(t, minimal+`
[[watch]]
id = "torid"
slug = "torid"
side = "buy"
target_platinum = 25
enabled = false
`)
	c, rules, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if c.HTTP.MaxRetries != 3 || c.Database.RetentionDays != 90 || c.Database.Path != filepath.Join(filepath.Dir(path), "formawatch.db") {
		t.Fatalf("unexpected defaults: %+v", c)
	}
	rolling := rules[0]
	if rolling.Rank == nil || *rolling.Rank != 0 || rolling.Crossplay || rolling.Interval != 75*time.Second || rolling.Cooldown != 0 {
		t.Fatalf("unexpected rule: %+v", rolling)
	}
	if rules[1].Enabled || rules[1].Rank != nil || !rules[1].Crossplay || rules[1].Status != "online" {
		t.Fatalf("unexpected rule: %+v", rules[1])
	}
}

func TestInvalid(t *testing.T) {
	for _, tc := range []struct{ name, text, want string }{
		{"unknown", "[telegram]\ntoken='keep-this-private'\n" + minimal, "unknown TOML"},
		{"bad duration", strings.Replace(minimal, "75s", "quickly", 1), "line"},
		{"duplicate", minimal + minimal, "duplicate id"},
		{"bad slug", strings.Replace(minimal, "rolling_guard", "../foo", 1), "id and slug"},
		{"bad rate", "[market]\nrequests_per_second=4.0\n" + minimal, "0.01–3"},
		{"bad price", strings.Replace(minimal, "15", "0", 1), "target_platinum"},
		{"offline top", minimal + "\norder_source='top'\nseller_status='offline'", "requires order_source=all"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := Load(write(t, tc.text))
			if err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "keep-this-private") {
				t.Fatalf("unexpected result: %v", err)
			}
		})
	}
}

func FuzzConfigLoad(f *testing.F) {
	const private = "fuzz/private-token:value"
	f.Add("")
	f.Add(minimal)
	f.Add(minimal + minimal)
	f.Add("[telegram]\ntoken='" + private + "'")
	f.Add("[market]\nrequests_per_second=nan\n" + minimal)

	path := filepath.Join(f.TempDir(), "fuzz.toml")
	f.Fuzz(func(t *testing.T, text string) {
		if len(text) > 16<<10 {
			t.Skip()
		}
		if err := os.WriteFile(path, []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
		cfg, rules, err := Load(path)
		if err != nil {
			if strings.Contains(err.Error(), private) {
				t.Fatal("config diagnostic exposed the fixture credential")
			}
			return
		}
		if !filepath.IsAbs(cfg.Database.Path) || len(rules) != len(cfg.Watches) {
			t.Fatalf("invalid loaded config: absolute database path=%t, rules=%d, watches=%d",
				filepath.IsAbs(cfg.Database.Path), len(rules), len(cfg.Watches))
		}
		seen := make(map[string]bool, len(rules))
		for _, rule := range rules {
			if rule.ID == "" || seen[rule.ID] || !validInterval(rule.Interval) {
				t.Fatal("invalid monitoring rule accepted")
			}
			seen[rule.ID] = true
		}
	})
}

func TestCredentials(t *testing.T) {
	token := write(t, "123:example_bOt\n")
	chat := write(t, "-100123\n")
	t.Setenv("CREDENTIALS_DIRECTORY", "")
	t.Setenv("FORMAWATCH_TELEGRAM_TOKEN_FILE", token)
	t.Setenv("FORMAWATCH_TELEGRAM_CHAT_ID_FILE", chat)
	if got, recipient, err := Credentials(); err != nil || got != "123:example_bOt" || recipient != "-100123" {
		t.Fatalf("credential file parsing failed: %v", err)
	}
	if err := os.Chmod(token, 0644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := Credentials(); err == nil {
		t.Fatal("accepted public token file")
	}
}

func TestManagedCredentialsACL(t *testing.T) {
	dir := t.TempDir()
	token := filepath.Join(dir, "telegram_token")
	chat := filepath.Join(dir, "telegram_chat_id")
	if err := os.WriteFile(token, []byte("123:example_bOt\n"), 0440); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(token, 0440); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(chat, []byte("-100123\n"), 0400); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CREDENTIALS_DIRECTORY", dir)
	if _, _, err := Credentials(); err == nil {
		t.Fatal("accepted a group-readable file without a service ACL")
	}

	acl := binary.LittleEndian.AppendUint32(nil, 2)
	noID := ^uint32(0)
	for _, entry := range []struct {
		tag, permission uint16
		id              uint32
	}{
		{1, 4, noID},
		{2, 4, uint32(os.Geteuid())},
		{4, 0, noID},
		{16, 4, noID},
		{32, 0, noID},
	} {
		acl = binary.LittleEndian.AppendUint16(acl, entry.tag)
		acl = binary.LittleEndian.AppendUint16(acl, entry.permission)
		acl = binary.LittleEndian.AppendUint32(acl, entry.id)
	}
	if err := unix.Setxattr(token, "system.posix_acl_access", acl, 0); err != nil {
		if err == unix.ENOTSUP {
			t.Skip("test filesystem has no POSIX ACLs")
		}
		t.Fatal(err)
	}
	if got, recipient, err := Credentials(); err != nil || got != "123:example_bOt" || recipient != "-100123" {
		t.Fatalf("managed credential ACL failed: %v", err)
	}
	t.Setenv("CREDENTIALS_DIRECTORY", "")
	t.Setenv("FORMAWATCH_TELEGRAM_TOKEN_FILE", token)
	t.Setenv("FORMAWATCH_TELEGRAM_CHAT_ID_FILE", chat)
	if _, _, err := Credentials(); err == nil {
		t.Fatal("accepted a service ACL on an explicit credential path")
	}
	t.Setenv("CREDENTIALS_DIRECTORY", dir)
	binary.LittleEndian.PutUint16(acl[4+2*8+2:], 4) // grant read access to the owning group
	if err := unix.Setxattr(token, "system.posix_acl_access", acl, 0); err != nil {
		t.Fatal(err)
	}
	if _, _, err := Credentials(); err == nil {
		t.Fatal("accepted a service ACL that grants the owning group read access")
	}
}

func write(t *testing.T, text string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "formawatch.toml")
	if err := os.WriteFile(path, []byte(text), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestNewLowConfigUsesVisibleSellOrders(t *testing.T) {
	path := filepath.Join(t.TempDir(), "watch.toml")
	raw := `[market]
 order_source="top"
 [[watch]]
 id="record"
 slug="rolling_guard"
 mode="new_low"
 rank=0
 `
	if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	_, rules, err := Load(path)
	if err != nil || len(rules) != 1 || rules[0].WatchMode() != "new_low" || rules[0].Target != 0 || rules[0].Side != "sell" ||
		rules[0].Query().Source != "all" || rules[0].Query().Rank != -1 {
		t.Fatalf("rules=%+v err=%v", rules, err)
	}
	for _, bad := range []string{"target_platinum=42", "side=\"buy\"", "order_source=\"top\""} {
		if err := os.WriteFile(path, []byte(raw+bad), 0600); err != nil {
			t.Fatal(err)
		}
		if _, _, err := Load(path); err == nil {
			t.Fatalf("accepted incompatible new_low setting %s", bad)
		}
	}
	smartBase := `[[watch]]
id="smart"
slug="rolling_guard"
mode="smart_low"
`
	for _, zero := range []string{
		"per_trade=0", "window_days=0", "min_samples=0",
		"coverage_hours=0", "discount_percent=0", "min_change=0", "percentile=0",
	} {
		if _, _, err := Load(write(t, smartBase+zero+"\n")); err == nil {
			t.Fatalf("explicit zero %s was silently defaulted instead of rejected", zero)
		}
	}
	if _, _, err := Load(write(t, "[[watch]]\nid=\"r\"\nslug=\"rolling_guard\"\nside=\"sell\"\ntarget_platinum=10\nper_trade=0\n")); err == nil {
		t.Fatal("accepted explicit per_trade=0 on threshold rule")
	}
}

func TestInstallationDefaults(t *testing.T) {
	const defaults = `[monitoring]
seller_status = "ingame"
[telegram]
default_timezone = "Asia/Taipei"
`
	cfg, rules, err := Load(write(t, defaults+minimal))
	if err != nil || cfg.Telegram.DefaultTimezone != "Asia/Taipei" || len(rules) != 1 || rules[0].Status != "ingame" {
		t.Fatalf("defaults: %v %v", rules, err)
	}
	_, rules, err = Load(write(t, defaults+minimal+`seller_status = "online"`))
	if err != nil || len(rules) != 1 || rules[0].Status != "online" {
		t.Fatalf("override: %v %v", rules, err)
	}
	for _, raw := range []string{`[monitoring]
seller_status = "unknown"`, `[market]
order_source = "top"
[monitoring]
seller_status = "offline"`, `[telegram]
default_timezone = "Bad/Timezone"`, `[telegram]
enabled = true
interactive = true
allowed_user_ids = [100]
allowed_chat_ids = [200]`} {
		if _, _, err := Load(write(t, raw)); err == nil {
			t.Errorf("accepted %q", raw)
		}
	}
	cfg, _, err = Load(write(t, minimal))
	if err != nil || cfg.Telegram.DefaultTimezone != "UTC" {
		t.Fatalf("default timezone = %q err=%v", cfg.Telegram.DefaultTimezone, err)
	}
	for _, mode := range []string{"new_high", "rolling_low", "smart_low"} {
		side := "sell"
		if mode == "new_high" {
			side = "buy"
		}
		raw := "[[watch]]\nid=\"i\"\nslug=\"rolling_guard\"\nmode=\"" + mode + "\"\nside=\"" + side + "\"\norder_source=\"top\"\n"
		if _, _, err := Load(write(t, raw)); err == nil {
			t.Fatalf("accepted order_source=top on %s", mode)
		}
	}
}
