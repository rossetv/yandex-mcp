//go:build !darwin && !linux

package main

import (
	"errors"
	"io"
)

// hideTyping knows no terminal here, so link reads its input as it does a pipe.
func hideTyping(io.Reader) (restore func() error, err error) { return nil, nil }

type lines struct{ in io.Reader }

func (*lines) next() (string, error) { return "", errors.New("no terminal") }
