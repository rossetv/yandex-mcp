package wolt

import "testing"

func TestIDChecks(t *testing.T) {
	ok := func(err error, want bool, what string) {
		t.Helper()
		if (err == nil) != want {
			t.Errorf("%s: err=%v want ok=%v", what, err, want)
		}
	}
	ok(CheckSlug("my-shop-2"), true, "slug")
	ok(CheckSlug("My-Shop"), false, "uppercase slug")
	ok(CheckSlug("a/b"), false, "slash slug")
	ok(CheckSlug(""), false, "empty slug")
	ok(CheckSlug(string(make([]byte, 101))), false, "long slug")
	ok(CheckID("0123456789abcdef01234567"), true, "id")
	ok(CheckID("0123456789abcdef0123456"), false, "short id")
	ok(CheckID("0123456789abcdef0123456\n"), false, "newline id")
	ok(CheckCardID("0123456789abcdef0123456789abcdef"), true, "card")
	ok(CheckCardID("0123456789abcdef01234567"), false, "id as card")
}
