package main

import "golang.org/x/sys/unix"

const (
	getTermios         = unix.TIOCGETA
	setTermios         = unix.TIOCSETA
	setTermiosFlushing = unix.TIOCSETAF
	noKey              = 0xff
)

// noMoreKeys also turns off the second suspend key of a Mac, Ctrl-Y.
func noMoreKeys(t *unix.Termios) { t.Cc[unix.VDSUSP] = noKey }
