//go:build darwin || linux

package main

import (
	"errors"
	"io"
	"os"
	"strings"

	"golang.org/x/sys/unix"
)

// hideTyping stops the terminal showing what is typed into in, and gives what puts it back, which first
// reads and drops what was typed and not read, so that no shell gets it. It gives nil when in is not a terminal.
func hideTyping(in io.Reader) (restore func() error, err error) {
	f, ok := in.(*os.File)
	if !ok {
		return nil, nil
	}
	fd := int(f.Fd())
	before, err := unix.IoctlGetTermios(fd, getTermios)
	if err != nil {
		return nil, nil
	}
	hidden := *before
	// Line mode cuts a long line short. ISIG stays, for Ctrl-C.
	hidden.Lflag &^= unix.ECHO | unix.ECHONL | unix.ICANON | unix.IEXTEN
	// Enter is told apart here, so that CR LF counts once.
	hidden.Iflag &^= unix.ICRNL | unix.INLCR | unix.IGNCR
	hidden.Cc[unix.VMIN], hidden.Cc[unix.VTIME] = 1, 0
	// Ctrl-\ would end the program, and Ctrl-Z hand back a showing terminal, before it is put back.
	hidden.Cc[unix.VQUIT], hidden.Cc[unix.VSUSP] = noKey, noKey
	noMoreKeys(&hidden)
	if err := unix.IoctlSetTermios(fd, setTermios, &hidden); err != nil {
		return nil, err
	}
	return func() error {
		drop(fd, hidden)
		return unix.IoctlSetTermios(fd, setTermiosFlushing, before)
	}, nil
}

// drop reads, still unshown, until nothing has arrived for a moment: the rest of a long paste may be on its
// way, and a flush takes only what is here. It gives up past a size no paste has, and on any failure, as
// the flush that follows still takes what it can.
func drop(fd int, hidden unix.Termios) {
	hidden.Cc[unix.VMIN], hidden.Cc[unix.VTIME] = 0, 3 // tenths of a second
	if unix.IoctlSetTermios(fd, setTermios, &hidden) != nil {
		return
	}
	// Not through the file: a read given up at Ctrl-C still holds its lock.
	b := make([]byte, 4096)
	for total := 0; total < 1<<20; {
		n, err := unix.Read(fd, b)
		if n <= 0 || err != nil {
			return
		}
		total += n
	}
}

// lines reads what is typed at a terminal that hideTyping has silenced.
type lines struct {
	in      io.Reader
	afterCR bool
}

// next gives what comes before the next Enter. It reads a byte at a time, to leave what follows unread.
func (l *lines) next() (string, error) {
	var line []byte
	b := make([]byte, 1)
	for {
		if _, err := io.ReadFull(l.in, b); err != nil {
			if errors.Is(err, io.EOF) {
				return "", errors.New("the terminal closed before Enter was pressed")
			}
			return "", err
		}
		afterCR := l.afterCR
		l.afterCR = b[0] == '\r'
		switch c := b[0]; {
		case c == '\n' && afterCR:
		case c == '\r' || c == '\n':
			return strings.TrimSpace(string(line)), nil
		case c == 0x7f || c == '\b':
			line = line[:max(len(line)-1, 0)]
		case c == 0x15: // Ctrl-U
			line = line[:0]
		case c == 0x1b || c >= ' ':
			// Past maxInput the rest is dropped: what is kept is already too long to be taken.
			if len(line) < maxInput {
				line = append(line, c)
			}
			// The marks a terminal puts round a paste.
			for _, mark := range []string{"\x1b[200~", "\x1b[201~"} {
				if c == '~' && strings.HasSuffix(string(line[max(len(line)-len(mark), 0):]), mark) {
					line = line[:len(line)-len(mark)]
				}
			}
		}
	}
}
