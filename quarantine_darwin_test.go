package main

import (
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

func TestDownloadIsQuarantined(t *testing.T) {
	t.Setenv("L0_MAIL_AUDIT", t.TempDir()+"/audit.log")
	path, _, _, err := writeUnique(t.TempDir(), "a.pdf", []byte("x"))
	if err != nil {
		t.Fatal(err)
	}
	b := make([]byte, 200)
	n, err := unix.Getxattr(path, "com.apple.quarantine", b)
	if err != nil || !strings.Contains(string(b[:n]), "l0-mail") {
		t.Errorf("%q %v", b[:max(n, 0)], err)
	}
}
