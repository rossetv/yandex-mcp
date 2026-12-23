package wolt

import (
	"strings"
	"testing"
)

const devID = "rjs-0a1b2c3d-4e5f-6a7b-8c9d-0e1f2a3b4c5d"

func TestParseDeviceID(t *testing.T) {
	for _, in := range []string{
		devID,
		"ravelinDeviceId=" + devID,
		`"` + devID + `"`,
		"'ravelinDeviceId=" + devID + "'",
		" \t" + devID + "\n",
	} {
		if got, err := ParseDeviceID(in); err != nil || got != devID {
			t.Errorf("%q: %q %v", in, got, err)
		}
	}
}

func TestParseDeviceIDRefusesOtherText(t *testing.T) {
	for name, in := range map[string]string{
		"sign-in link":    "https://wolt.example.com/me/magic_login?token=made-up-secret",
		"upper-case hex":  "rjs-" + strings.ToUpper(devID[4:]),
		"too short":       devID[:len(devID)-1],
		"too long":        devID + "0",
		"no rjs-":         devID[4:],
		"empty":           "",
		"prefix twice":    "ravelinDeviceId=ravelinDeviceId=" + devID,
		"two quote pairs": `""` + devID + `""`,
		"unpaired quote":  `"` + devID,
		"cookie header":   devID + "; Path=/",
	} {
		got, err := ParseDeviceID(in)
		if err == nil || got != "" {
			t.Errorf("%s accepted: %q", name, got)
			continue
		}
		// One fixed message, so nothing pasted by mistake can come back out in it.
		if _, other := ParseDeviceID("something else"); err.Error() != other.Error() {
			t.Errorf("%s: the message varies with the input: %q", name, err)
		}
		if in != "" && (strings.Contains(err.Error(), in) || strings.Contains(err.Error(), "made-up-secret")) {
			t.Errorf("%s: the error holds the input: %q", name, err)
		}
	}
}

func TestValidHeaderText(t *testing.T) {
	for _, c := range []struct {
		name string
		in   string
		want bool
	}{
		{"printable ends of the range", " ~", true},
		{"at the limit", strings.Repeat("a", 8), true},
		{"over the limit", strings.Repeat("a", 9), false},
		{"empty", "", false},
		{"newline", "a\nb", false},
		{"carriage return", "a\rb", false},
		{"tab", "a\tb", false},
		{"delete", "a\x7fb", false},
		{"non-ASCII letter", "café", false},
	} {
		if got := ValidHeaderText(c.in, 8); got != c.want {
			t.Errorf("%s: got %v", c.name, got)
		}
	}
}
