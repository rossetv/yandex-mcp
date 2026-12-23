package config

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var (
	audA = strings.Repeat("a", 64)
	audB = strings.Repeat("b", 64)
)

func webEnv() map[string]string {
	return map[string]string{
		"YANDEX_MCP_SITE_URL":        "https://yandex.example.test",
		"YANDEX_MCP_ACCESS_TEAM":     "example.cloudflareaccess.com",
		"YANDEX_MCP_ACCESS_AUD_SITE": audA,
		"YANDEX_MCP_ACCESS_AUD_MCP":  audB,
	}
}

func run(t *testing.T, mode Mode, env map[string]string) (Config, error) {
	t.Helper()
	return load(func(k string) string { return env[k] }, func() (string, error) { return "/home/u/.config", nil }, mode)
}

func TestWebDefaults(t *testing.T) {
	c, err := run(t, Web, webEnv())
	if err != nil {
		t.Fatal(err)
	}
	want := Config{
		Mode: Web, Site: "https://yandex.example.test", Team: "example.cloudflareaccess.com",
		AudienceSite: audA, AudienceMCP: audB,
		Host: "eda.yandex.kz", Language: "en", AppVersion: "26.54.3", MaxAccounts: 5, IdleAfter: 30 * 24 * time.Hour, PurgeAfter: 90 * 24 * time.Hour,
		DataDir: "/data", KeyFile: "/run/secrets/yandex_mcp_key", Listen: ":8080", HealthListen: "127.0.0.1:8081",
		Ordering: false, QuoteTTL: 300 * time.Second,
	}
	if c != want {
		t.Fatalf("got %+v\nwant %+v", c, want)
	}
}

func TestLocalDefaultsUseUserConfigFolderAndIgnoreAccessSettings(t *testing.T) {
	c, err := run(t, Local, map[string]string{"YANDEX_MCP_SITE_URL": "not a url"})
	if err != nil {
		t.Fatal(err)
	}
	if c.DataDir != "/home/u/.config/yandex-mcp" || c.KeyFile != "/home/u/.config/yandex-mcp-key/key" {
		t.Fatalf("got %q %q", c.DataDir, c.KeyFile)
	}
	if c.Site != "" || c.Team != "" {
		t.Fatal("access settings should be ignored in local mode")
	}
}

func TestLocalWithoutConfigFolderNeedsExplicitPaths(t *testing.T) {
	fail := func() (string, error) { return "", errors.New("no home") }
	if _, err := load(func(string) string { return "" }, fail, Local); err == nil {
		t.Fatal("want an error")
	}
	env := map[string]string{"YANDEX_MCP_DATA_DIR": "/d", "YANDEX_MCP_KEY_FILE": "/k"}
	c, err := load(func(k string) string { return env[k] }, fail, Local)
	if err != nil || c.DataDir != "/d" || c.KeyFile != "/k" {
		t.Fatalf("got %+v %v", c, err)
	}
}

func TestOverridesAreRead(t *testing.T) {
	env := webEnv()
	for k, v := range map[string]string{
		"HOST": "Eats.Yandex.com", "LANGUAGE": "ru", "APP_VERSION": "27.0.1", "MAX_ACCOUNTS": "2", "IDLE_DAYS": "10", "PURGE_DAYS": "20", "DATA_DIR": "/x",
		"KEY_FILE": "/y", "LISTEN": ":1", "HEALTH_LISTEN": ":2", "ORDERING": "on", "QUOTE_SECONDS": "30",
		"CLIENT_VERSION": "1.2.3-test",
	} {
		env["YANDEX_MCP_"+k] = v
	}
	c, err := run(t, Web, env)
	if err != nil {
		t.Fatal(err)
	}
	if c.Host != "eats.yandex.com" || c.Language != "ru" || c.AppVersion != "27.0.1" || c.MaxAccounts != 2 || c.IdleAfter != 240*time.Hour || c.PurgeAfter != 480*time.Hour ||
		c.DataDir != "/x" || c.KeyFile != "/y" || c.Listen != ":1" || c.HealthListen != ":2" || !c.Ordering ||
		c.QuoteTTL != 30*time.Second || c.ClientVersion != "1.2.3-test" {
		t.Fatalf("got %+v", c)
	}
}

func TestEachBadSettingIsRefused(t *testing.T) {
	cases := []struct {
		name string
		mode Mode
		set  map[string]string
		del  string
		want string
	}{
		{"site missing", Web, nil, "SITE_URL", "SITE_URL is missing"},
		{"site with slash", Web, map[string]string{"SITE_URL": "https://yandex.example.test/"}, "", "SITE_URL is wrong"},
		{"site not https", Web, map[string]string{"SITE_URL": "http://yandex.example.test"}, "", "SITE_URL is wrong"},
		{"team wrong host", Web, map[string]string{"ACCESS_TEAM": "example.com"}, "", "ACCESS_TEAM is wrong"},
		{"audience short", Web, map[string]string{"ACCESS_AUD_SITE": "abc"}, "", "ACCESS_AUD_SITE is wrong"},
		{"audience missing", Web, nil, "ACCESS_AUD_MCP", "ACCESS_AUD_MCP is missing"},
		{"audiences equal", Web, map[string]string{"ACCESS_AUD_MCP": audA}, "", "is the same as"},
		{"language upper", Local, map[string]string{"LANGUAGE": "EN"}, "", "LANGUAGE is wrong"},
		{"language the site does not use", Local, map[string]string{"LANGUAGE": "fi"}, "", "LANGUAGE is wrong"},
		{"host of another service", Local, map[string]string{"HOST": "yandex.example.com"}, "", "HOST is wrong"},
		{"host that only starts like one", Local, map[string]string{"HOST": "eda.yandex.kz.example.com"}, "", "HOST is wrong"},
		{"host with a scheme", Local, map[string]string{"HOST": "https://eda.yandex.kz"}, "", "HOST is wrong"},
		{"host with a port", Local, map[string]string{"HOST": "eda.yandex.kz:443"}, "", "HOST is wrong"},
		{"host with a path", Local, map[string]string{"HOST": "eda.yandex.kz/"}, "", "HOST is wrong"},
		{"host with a trailing dot", Web, map[string]string{"HOST": "eda.yandex.kz."}, "", "HOST is wrong"},
		{"app version with a letter", Local, map[string]string{"APP_VERSION": "26.54.3-x"}, "", "APP_VERSION is wrong"},
		{"app version of dots", Local, map[string]string{"APP_VERSION": "..."}, "", "APP_VERSION is wrong"},
		{"app version with a new line", Local, map[string]string{"APP_VERSION": "26.54.3\n"}, "", "APP_VERSION is wrong"},
		{"app version too long", Local, map[string]string{"APP_VERSION": strings.Repeat("1", 21)}, "", "APP_VERSION is wrong"},
		{"client version with a space", Local, map[string]string{"CLIENT_VERSION": "1.2 3"}, "", "CLIENT_VERSION is wrong"},
		{"client version too long", Local, map[string]string{"CLIENT_VERSION": strings.Repeat("1", 41)}, "", "CLIENT_VERSION is wrong"},
		{"accounts zero", Local, map[string]string{"MAX_ACCOUNTS": "0"}, "", "MAX_ACCOUNTS is wrong"},
		{"accounts text", Local, map[string]string{"MAX_ACCOUNTS": "many"}, "", "MAX_ACCOUNTS is wrong"},
		{"purge equals idle", Local, map[string]string{"IDLE_DAYS": "30", "PURGE_DAYS": "30"}, "", "PURGE_DAYS is wrong"},
		{"ordering other", Local, map[string]string{"ORDERING": "yes"}, "", "ORDERING is wrong"},
		{"quote too low", Local, map[string]string{"QUOTE_SECONDS": "29"}, "", "QUOTE_SECONDS is wrong"},
		{"key inside data", Web, map[string]string{"DATA_DIR": "/data", "KEY_FILE": "/data/keys/../key"}, "", "KEY_FILE is wrong"},
		{"key inside data in local mode", Local, map[string]string{"DATA_DIR": "/x/d", "KEY_FILE": "/x/d/key"}, "", "KEY_FILE is wrong"},
		{"quote too high", Local, map[string]string{"QUOTE_SECONDS": "901"}, "", "QUOTE_SECONDS is wrong"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := webEnv()
			for k, v := range tc.set {
				env["YANDEX_MCP_"+k] = v
			}
			delete(env, "YANDEX_MCP_"+tc.del)
			_, err := run(t, tc.mode, env)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want error with %q, got %v", tc.want, err)
			}
		})
	}
}

func TestEveryKnownSiteCanBeChosen(t *testing.T) {
	for _, host := range []string{"eda.yandex.kz", "eda.yandex.ru", "eda.yandex.by", "eda.yandex.kg", "eda.yandex.uz", "eats.yandex.com"} {
		c, err := run(t, Local, map[string]string{"YANDEX_MCP_HOST": host})
		if err != nil || c.Host != host {
			t.Errorf("%s: got %q %v", host, c.Host, err)
		}
	}
}

func TestARefusedSiteIsAnsweredWithTheKnownOnes(t *testing.T) {
	_, err := run(t, Local, map[string]string{"YANDEX_MCP_HOST": "yandex.example.com"})
	if err == nil || !strings.Contains(err.Error(), "eda.yandex.kz") || !strings.Contains(err.Error(), "eats.yandex.com") ||
		strings.Contains(err.Error(), "yandex.example.com") {
		t.Fatalf("got %v", err)
	}
}

func TestAKeyBesideTheDataFolderIsAccepted(t *testing.T) {
	env := webEnv()
	env["YANDEX_MCP_DATA_DIR"], env["YANDEX_MCP_KEY_FILE"] = "/data", "/data-key/key"
	if _, err := run(t, Web, env); err != nil {
		t.Fatalf("a key in a folder that only starts with the data folder's name was refused: %v", err)
	}
}

func TestAllProblemsAreListedInOneError(t *testing.T) {
	env := map[string]string{"YANDEX_MCP_ORDERING": "maybe", "YANDEX_MCP_QUOTE_SECONDS": "5"}
	_, err := run(t, Web, env)
	if err == nil {
		t.Fatal("want an error")
	}
	for _, name := range []string{"SITE_URL", "ACCESS_TEAM", "ACCESS_AUD_SITE", "ACCESS_AUD_MCP", "ORDERING", "QUOTE_SECONDS"} {
		if !strings.Contains(err.Error(), "YANDEX_MCP_"+name) {
			t.Errorf("error does not name %s: %v", name, err)
		}
	}
}

func TestErrorNeverHoldsTheValue(t *testing.T) {
	env := webEnv()
	env["YANDEX_MCP_ACCESS_AUD_SITE"] = "secret-looking-value"
	env["YANDEX_MCP_CLIENT_VERSION"] = "another secret-looking-value"
	_, err := run(t, Web, env)
	if err == nil || !strings.Contains(err.Error(), "CLIENT_VERSION is wrong") || strings.Contains(err.Error(), "secret-looking-value") {
		t.Fatalf("got %v", err)
	}
}

func TestAKeyReachedThroughASymlinkIntoTheDataFolderIsRefused(t *testing.T) {
	dir := t.TempDir()
	data := filepath.Join(dir, "data")
	if err := os.Mkdir(data, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "elsewhere")
	if err := os.Symlink(data, link); err != nil {
		t.Skip("no symlinks here")
	}
	env := webEnv()
	env["YANDEX_MCP_DATA_DIR"], env["YANDEX_MCP_KEY_FILE"] = data, filepath.Join(link, "key")
	_, err := run(t, Web, env)
	if err == nil || !strings.Contains(err.Error(), "KEY_FILE is wrong") {
		t.Fatalf("a key inside the data folder by symlink was accepted: %v", err)
	}
}

func TestAKeyPutWhereItsFilesPathBelongsIsRefusedUnprinted(t *testing.T) {
	key := bytes.Repeat([]byte{0xfb}, 32) // a byte that differs between the two base64 alphabets
	for name, value := range map[string]string{
		"hex":              hex.EncodeToString(key),
		"named":            "key=" + base64.StdEncoding.EncodeToString(key),
		"named and quoted": `MASTER_KEY: "` + base64.RawURLEncoding.EncodeToString(key) + `",`,
		"exported":         "export KEY=" + base64.StdEncoding.EncodeToString(key),
		"base64":           base64.StdEncoding.EncodeToString(key),
		"base64 unpadded":  base64.RawStdEncoding.EncodeToString(key),
		"base64 URL":       base64.URLEncoding.EncodeToString(key),
		"base64 URL bare":  base64.RawURLEncoding.EncodeToString(key),
		"space around hex": " " + hex.EncodeToString(key) + "\n",
		"quoted hex":       `"` + hex.EncodeToString(key) + `"`,
		"prefixed hex":     "key=0x" + hex.EncodeToString(key),
		"short hex":        hex.EncodeToString(key)[1:],
		"split hex":        hex.EncodeToString(key)[:40] + "\n" + hex.EncodeToString(key)[40:],
		"quoted base64":    `'` + base64.StdEncoding.EncodeToString(key) + `',`,
		"short base64":     base64.StdEncoding.EncodeToString(key)[1:],
	} {
		for mode, label := range map[Mode]string{Web: "web", Local: "local"} {
			t.Run(name+" "+label, func(t *testing.T) {
				env := webEnv()
				env["YANDEX_MCP_KEY_FILE"] = value
				_, err := run(t, mode, env)
				if err == nil || !strings.Contains(err.Error(), "YANDEX_MCP_KEY_FILE is wrong") {
					t.Fatalf("got %v", err)
				}
				if strings.Contains(err.Error(), strings.TrimSpace(value)[:8]) {
					t.Fatal("the error holds part of the value")
				}
			})
		}
	}
}

func TestAnOrdinaryPathToAMissingKeyFileIsNotTakenForAKey(t *testing.T) {
	for _, path := range []string{"/run/secrets/yandex_mcp_key", "/home/someone/.config/yandex-mcp-key/key", "secrets/key",
		"C:/Users/someone/AppData/Roaming/yandex/mcpkey", "/run/a=b/yandex_mcp_key", "backup:2026/key"} {
		env := webEnv()
		env["YANDEX_MCP_KEY_FILE"] = path
		if _, err := run(t, Web, env); err != nil {
			t.Errorf("%s: %v", path, err)
		}
	}
}

func TestAKeyFileNamedLikeAKeyIsAcceptedOnceItExists(t *testing.T) {
	t.Chdir(t.TempDir())
	name := hex.EncodeToString(bytes.Repeat([]byte{0xfb}, 32))
	if err := os.WriteFile(name, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	env := webEnv()
	env["YANDEX_MCP_KEY_FILE"] = name
	if _, err := run(t, Web, env); err != nil {
		t.Fatal(err)
	}
}
