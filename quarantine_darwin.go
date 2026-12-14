package main

import (
	"fmt"
	"time"

	"golang.org/x/sys/unix"
)

// quarantine marks a downloaded file the way browsers and Mail do, so macOS
// checks it before it runs anything inside.
func quarantine(path string) error {
	v := fmt.Sprintf("0081;%x;l0-mail;", time.Now().Unix())
	return unix.Setxattr(path, "com.apple.quarantine", []byte(v), 0)
}
