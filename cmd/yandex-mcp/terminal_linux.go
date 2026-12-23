package main

import "golang.org/x/sys/unix"

const (
	getTermios         = unix.TCGETS
	setTermios         = unix.TCSETS
	setTermiosFlushing = unix.TCSETSF
	noKey              = 0
)

func noMoreKeys(*unix.Termios) {}
