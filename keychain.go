package main

import (
	"bytes"
	"encoding/hex"
	"fmt"
	"os/exec"
	"strings"
)

// Secrets (OAuth client JSON and token) live in the macOS login keychain
// under service "l0-mail". Writes go through `security -i` on stdin so the
// secret never appears in a process argument list.

const keychainService = "l0-mail"

func keychainSet(account string, secret []byte) error {
	cmd := fmt.Sprintf("add-generic-password -U -s %s -a %s -X %s\n",
		keychainService, account, hex.EncodeToString(secret))
	c := exec.Command("/usr/bin/security", "-i")
	c.Stdin = strings.NewReader(cmd)
	var stderr bytes.Buffer
	c.Stderr = &stderr
	if err := c.Run(); err != nil {
		return fmt.Errorf("keychain write %s: %v %s", account, err, strings.TrimSpace(stderr.String()))
	}
	return nil
}

func keychainGet(account string) ([]byte, error) {
	out, err := exec.Command("/usr/bin/security", "find-generic-password", "-s", keychainService, "-a", account, "-w").Output()
	if err != nil {
		return nil, fmt.Errorf("keychain item %s/%s not found: run `l0-mail auth` first", keychainService, account)
	}
	s := strings.TrimSpace(string(out))
	// -X stores hex; `security -w` prints it back as hex when the data is
	// not printable, and as plain text when it is. Accept both.
	if b, err := hex.DecodeString(s); err == nil {
		return b, nil
	}
	return []byte(s), nil
}
