package main

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// auditf appends one line to ~/.local/state/l0-mail/audit.log. It records
// blocked requests and every file the server writes. Message bodies and
// tokens never go in here.
var auditMu sync.Mutex

func auditPath() string {
	if p := os.Getenv("L0_MAIL_AUDIT"); p != "" {
		return p
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".local", "state", "l0-mail", "audit.log")
}

func auditf(format string, args ...any) {
	auditMu.Lock()
	defer auditMu.Unlock()
	p := auditPath()
	_ = os.MkdirAll(filepath.Dir(p), 0o700)
	f, err := os.OpenFile(p, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	fmt.Fprintf(f, "%s %s\n", time.Now().UTC().Format(time.RFC3339), fmt.Sprintf(format, args...))
}
