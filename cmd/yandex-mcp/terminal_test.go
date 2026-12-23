//go:build darwin || linux

package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/rossetv/yandex-mcp/internal/devyandex"
	"github.com/rossetv/yandex-mcp/internal/yandex"
)

// programYandex, when set, makes this test binary run as the program, talking to the Yandex at that address.
const programYandex = "YANDEX_MCP_TEST_PROGRAM_YANDEX"

func TestMain(m *testing.M) {
	if address := os.Getenv(programYandex); address != "" {
		yandexOptions = []yandex.ClientOption{yandex.WithBaseURL(address), yandex.WithPace(1000, 1000)}
		main()
		return
	}
	os.Exit(m.Run())
}

// screen gathers what a terminal shows.
type screen struct {
	mu    sync.Mutex
	shown strings.Builder
}

func (s *screen) text() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.shown.String()
}

func (s *screen) waitFor(t *testing.T, want string) {
	t.Helper()
	for end := time.Now().Add(20 * time.Second); !strings.Contains(s.text(), want); time.Sleep(2 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("%q was never shown: %q", want, s.text())
		}
	}
}

func TestLinkAtATerminalShowsNothingPastedAndPutsTheTerminalBack(t *testing.T) {
	long := strings.Repeat("v", 3000)
	for _, c := range []struct {
		name string
		// Each is typed after the prompt that asks for it.
		session, second string
		want            string
		sent            map[string]string // the cookies Yandex was sent
	}{
		{name: "a value longer than a terminal's line, and no second one", session: long + "\r", second: "\r",
			want: "No sessionid2 was given.", sent: map[string]string{"Session_id": long, "sessionid2": ""}},
		// Ctrl-\ and Ctrl-Z must do nothing, or they would leave the terminal silent.
		{name: "bracketed paste, Backspace, CR LF and newline",
			session: "\x1b[200~" + devyandex.SessionA + "zz\x1b[201~\x7f\b\x1c\x1a\r\n", second: "wrong\x15second-value\n",
			want: "linked", sent: map[string]string{"Session_id": devyandex.SessionA, "sessionid2": "second-value"}},
		{name: "Ctrl-C", session: "half-a-value\x03", want: "No account was linked"},
		{name: "Enter before the value is pasted", session: "\r\r" + devyandex.SessionA + "\r", second: "\r",
			want: "linked", sent: map[string]string{"Session_id": devyandex.SessionA}},
		// Far more than a terminal holds, so that most of it is still on its way when the two values are in.
		{name: "a long paste with a blank line in it", session: devyandex.SessionA + "\r\r" + strings.Repeat("w", 20000) + "\r",
			want: "linked", sent: map[string]string{"Session_id": devyandex.SessionA}},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, pretend := localYandex(t)
			var mu sync.Mutex
			sent := map[string]string{}
			fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				for _, name := range []string{"Session_id", "sessionid2"} {
					if cookie, err := r.Cookie(name); err == nil {
						sent[name] = cookie.Value
					}
				}
				mu.Unlock()
				pretend.ServeHTTP(w, r)
			}))
			defer fake.Close()

			master, slave := openPty(t)
			defer func() { _ = master.Close() }()
			before, err := unix.IoctlGetTermios(int(slave.Fd()), getTermios)
			if err != nil {
				t.Fatal(err)
			}
			shown := &screen{}
			read := make(chan struct{})
			go func() {
				defer close(read)
				b := make([]byte, 4096)
				for {
					n, err := master.Read(b)
					shown.mu.Lock()
					shown.shown.Write(b[:n])
					shown.mu.Unlock()
					if err != nil {
						return
					}
				}
			}()
			program := exec.Command(os.Args[0], "link")
			program.Env = append(os.Environ(), programYandex+"="+fake.URL)
			program.Stdin, program.Stdout, program.Stderr = slave, slave, slave
			// The terminal is the program's own, so that Ctrl-C reaches it.
			program.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true}
			if err := program.Start(); err != nil {
				t.Fatal(err)
			}
			defer func() { _ = program.Process.Kill() }()
			typeIn := func(prompt, text string) {
				shown.waitFor(t, prompt)
				if _, err := master.WriteString(text); err != nil {
					t.Fatal(err)
				}
			}
			typeIn("value of Session_id and press Enter", c.session)
			if c.second != "" {
				typeIn("value of sessionid2 and press Enter", c.second)
			}
			shown.waitFor(t, c.want)
			exited := make(chan struct{})
			go func() { _ = program.Wait(); close(exited) }()
			select {
			case <-exited:
			case <-time.After(20 * time.Second):
				t.Fatalf("the program did not end: %q", shown.text())
			}

			after, err := unix.IoctlGetTermios(int(master.Fd()), getTermios)
			if err != nil {
				t.Fatal(err)
			}
			if *after != *before {
				t.Errorf("the terminal was left as %+v, not %+v", *after, *before)
			}
			_ = slave.Close()
			<-read
			for _, secret := range []string{"vvvv", devyandex.SessionA, "second-value", "half-a-value", "wwww"} {
				if strings.Contains(shown.text(), secret) {
					t.Errorf("the terminal showed what was pasted: %q", shown.text())
				}
			}
			mu.Lock()
			defer mu.Unlock()
			for name, value := range c.sent {
				if sent[name] != value {
					t.Errorf("%s reached Yandex as %d bytes, not the %d pasted", name, len(sent[name]), len(value))
				}
			}
		})
	}
}
