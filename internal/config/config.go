// Package config reads the settings of the installation and refuses to go on without valid ones.
// It reads no secret: only the path of the key file.
package config

import (
	"encoding/base64"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Mode is how the server runs.
type Mode int

const (
	// Web serves many people behind Cloudflare Access.
	Web Mode = iota
	// Local serves one person on their own machine over stdio.
	Local
)

var (
	hexRun = regexp.MustCompile(`[0-9a-fA-F]{32}`)
	// Two characters at least, so that a drive letter is not taken for a name.
	namePrefix   = regexp.MustCompile(`^[\s"']*(?:export\s+)?[A-Za-z_][A-Za-z0-9_-]+["']?\s*[=:]`)
	teamForm     = regexp.MustCompile(`^([a-z0-9-]+\.)+cloudflareaccess\.com$`)
	audienceForm = regexp.MustCompile(`^[0-9a-f]{64}$`)
	languageForm = regexp.MustCompile(`^(en|ru|kk)$`)
	versionForm  = regexp.MustCompile(`^[0-9A-Za-z.-]{1,40}$`)
	appForm      = regexp.MustCompile(`^[0-9]+(\.[0-9]+)*$`)
)

// The sites the sign-in cookie may be sent to; the first is the default. A closed list, so that a
// mistyped or hostile setting cannot send it anywhere else.
var hosts = []string{"eda.yandex.kz", "eda.yandex.ru", "eda.yandex.by", "eda.yandex.kg", "eda.yandex.uz", "eats.yandex.com"}

// Config holds every setting. Access fields are empty in local mode.
type Config struct {
	Mode         Mode
	Site         string // such as https://yandex.example.test, no slash at the end
	Team         string // the Access team's host
	AudienceSite string
	AudienceMCP  string

	Host          string // the one Yandex Eats site the server talks to
	Language      string
	AppVersion    string // the version of Yandex Eats' web app the requests name
	ClientVersion string // the web app version the requests name; empty: the built-in one
	MaxAccounts   int
	IdleAfter     time.Duration
	PurgeAfter    time.Duration
	DataDir       string
	KeyFile       string
	Listen        string
	HealthListen  string
	Ordering      bool
	QuoteTTL      time.Duration
}

// Load reads the settings from the environment. The error names everything wrong, one to a line, and never a value.
func Load(mode Mode) (Config, error) {
	return load(os.Getenv, os.UserConfigDir, mode)
}

func load(getenv func(string) string, userConfigDir func() (string, error), mode Mode) (Config, error) {
	var problems []error
	bad := func(format string, args ...any) { problems = append(problems, fmt.Errorf(format, args...)) }
	get := func(name string) string { return getenv("YANDEX_MCP_" + name) }

	text := func(name string, good func(string) bool, want string) string {
		v := get(name)
		switch {
		case v == "":
			bad("YANDEX_MCP_%s is missing: it must be %s", name, want)
		case !good(v):
			bad("YANDEX_MCP_%s is wrong: it must be %s", name, want)
		default:
			return v
		}
		return ""
	}
	number := func(name string, def, min, max int) int {
		v := get(name)
		if v == "" {
			return def
		}
		n, err := strconv.Atoi(v)
		if err != nil || n < min || n > max {
			bad("YANDEX_MCP_%s is wrong: it must be a whole number from %d to %d", name, min, max)
			return def
		}
		return n
	}
	str := func(name, def string) string {
		if v := get(name); v != "" {
			return v
		}
		return def
	}

	c := Config{Mode: mode}

	if mode == Web {
		c.Site = text("SITE_URL", isSite, "the site's address in lower case, such as https://yandex.example.test, with nothing after the host")
		c.Team = text("ACCESS_TEAM", teamForm.MatchString, "the Access team's host, such as example.cloudflareaccess.com")
		c.AudienceSite = text("ACCESS_AUD_SITE", audienceForm.MatchString, "the audience tag of its Access application, 64 characters from 0-9 and a-f")
		c.AudienceMCP = text("ACCESS_AUD_MCP", audienceForm.MatchString, "the audience tag of its Access application, 64 characters from 0-9 and a-f")
		if c.AudienceSite != "" && c.AudienceSite == c.AudienceMCP {
			bad("YANDEX_MCP_ACCESS_AUD_SITE is the same as YANDEX_MCP_ACCESS_AUD_MCP: each part needs an Access application of its own, or a proof for one opens the other")
		}
	}

	c.Host = strings.ToLower(str("HOST", hosts[0]))
	if !slices.Contains(hosts, c.Host) {
		bad("YANDEX_MCP_HOST is wrong: it must be one of %s", strings.Join(hosts, ", "))
	}
	c.Language = str("LANGUAGE", "en")
	if !languageForm.MatchString(c.Language) {
		bad("YANDEX_MCP_LANGUAGE is wrong: it must be en, ru or kk")
	}
	c.AppVersion = str("APP_VERSION", "26.54.3")
	if len(c.AppVersion) > 20 || !appForm.MatchString(c.AppVersion) {
		bad("YANDEX_MCP_APP_VERSION is wrong: it must be at most 20 digits and dots, such as 26.54.3")
	}
	c.ClientVersion = str("CLIENT_VERSION", "")
	if c.ClientVersion != "" && !versionForm.MatchString(c.ClientVersion) {
		bad("YANDEX_MCP_CLIENT_VERSION is wrong: it must be at most 40 letters, digits, dots and hyphens")
	}
	c.MaxAccounts = number("MAX_ACCOUNTS", 5, 1, 1_000_000)
	idle := number("IDLE_DAYS", 30, 1, 36500)
	purge := number("PURGE_DAYS", 90, 1, 36500)
	if purge <= idle {
		bad("YANDEX_MCP_PURGE_DAYS is wrong: it must be more than YANDEX_MCP_IDLE_DAYS")
	}
	c.IdleAfter = time.Duration(idle) * 24 * time.Hour
	c.PurgeAfter = time.Duration(purge) * 24 * time.Hour

	dataDir, keyFile := "/data", "/run/secrets/yandex_mcp_key"
	if mode == Local {
		base, err := userConfigDir()
		if err != nil || base == "" {
			if get("DATA_DIR") == "" || get("KEY_FILE") == "" {
				bad("the user config folder cannot be found: set YANDEX_MCP_DATA_DIR and YANDEX_MCP_KEY_FILE")
			}
		}
		dataDir = filepath.Join(base, "yandex-mcp")
		// Beside the data folder, never inside it: a copy or backup of the data must not carry the key.
		keyFile = filepath.Join(base, "yandex-mcp-key", "key")
	}
	c.DataDir = str("DATA_DIR", dataDir)
	c.KeyFile = str("KEY_FILE", keyFile)
	// A key given where its file's path belongs would be shown, and used to name files, as a path.
	if v := get("KEY_FILE"); looksLikeKey(v) {
		if _, err := os.Stat(v); err != nil {
			bad("YANDEX_MCP_KEY_FILE is wrong: it must be the path of a file holding the key, not the key itself")
		}
	}
	if inside(c.DataDir, c.KeyFile) {
		bad("YANDEX_MCP_KEY_FILE is wrong: it must be outside YANDEX_MCP_DATA_DIR, so a copy of the data never carries the key")
	}
	c.Listen = str("LISTEN", ":8080")
	c.HealthListen = str("HEALTH_LISTEN", "127.0.0.1:8081")

	switch get("ORDERING") {
	case "", "off":
	case "on":
		c.Ordering = true
	default:
		bad("YANDEX_MCP_ORDERING is wrong: it must be on or off")
	}

	c.QuoteTTL = time.Duration(number("QUOTE_SECONDS", 300, 30, 900)) * time.Second

	if len(problems) > 0 {
		return Config{}, errors.Join(problems...)
	}
	return c, nil
}

// looksLikeKey reports whether value is a master key or nearly one: a long run of hex digits, or
// base64 of about a key's size inside quotes, spaces or a trailing comma, alone or after a name.
func looksLikeKey(value string) bool {
	if hexRun.MatchString(value) {
		return true
	}
	return keySized(value) || keySized(value[len(namePrefix.FindString(value)):])
}

func keySized(value string) bool {
	text := strings.TrimRight(strings.Trim(value, "\"' \t\r\n,"), "=")
	for _, enc := range []*base64.Encoding{base64.RawStdEncoding, base64.RawURLEncoding} {
		if key, err := enc.DecodeString(text); err == nil && len(key) >= 31 && len(key) <= 33 {
			return true
		}
	}
	return false
}

// inside reports whether path is dir or under it, after making both absolute.
func inside(dir, path string) bool {
	d, err1 := filepath.Abs(dir)
	p, err2 := filepath.Abs(path)
	if err1 != nil || err2 != nil {
		return false
	}
	d, p = resolveExisting(d), resolveExisting(p)
	rel, err := filepath.Rel(d, p)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// resolveExisting follows symlinks in the longest existing part of an absolute path and keeps the
// rest as written, so a path not made yet is still compared by where it will land.
func resolveExisting(p string) string {
	rest := ""
	for cur := p; ; {
		if r, err := filepath.EvalSymlinks(cur); err == nil {
			return filepath.Join(r, rest)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return p
		}
		rest = filepath.Join(filepath.Base(cur), rest)
		cur = parent
	}
}

func isSite(value string) bool {
	u, err := url.Parse(value)
	return err == nil && u.Hostname() != "" && value == "https://"+strings.ToLower(u.Host)
}
