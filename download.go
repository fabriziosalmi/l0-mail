package main

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"golang.org/x/text/unicode/norm"
)

var unsafeName = regexp.MustCompile(`[^\p{L}\p{M}\p{N}._ ()+-]+`)

// safeFilename keeps the attachment's own name readable but strips anything
// that could change directories or hide the extension.
func safeFilename(name string) string {
	name = filepath.Base(strings.ReplaceAll(name, "\\", "/"))
	name = unsafeName.ReplaceAllString(norm.NFC.String(name), "_")
	name = strings.TrimRight(strings.TrimLeft(name, ". "), ". ")
	if name == "" || name == "_" {
		name = "attachment"
	}
	if len(name) > maxName {
		// A very long "extension" is just part of the name.
		ext := filepath.Ext(name)
		if len(ext) > maxExt {
			ext = ""
		}
		name, _ = truncate(name, maxName-len(ext)) // bytes, on a rune boundary
		name += ext
	}
	return name
}

const (
	maxName = 150
	maxExt  = 16
)

// withExtension makes the saved name agree with the type the file was
// accepted as: "invoice.pdf.command" declared as PDF becomes
// "invoice.pdf.command.pdf", which opens in a viewer and not in a terminal.
func withExtension(name, mime string) string {
	ext, ok := map[string]string{"application/pdf": ".pdf", "application/xml": ".xml", "application/pkcs7-mime": ".p7m"}[mime]
	if !ok || strings.EqualFold(filepath.Ext(name), ext) {
		return name
	}
	if len(name) > maxName-len(ext) {
		name, _ = truncate(name, maxName-len(ext))
	}
	return name + ext
}

// invoiceOnly reports whether a mime_types request asks only for invoice
// types: nothing (the default) or a subset of defaultMimes. "*" is not.
func invoiceOnly(want []string) bool {
	for _, w := range want {
		ok := false
		for _, d := range defaultMimes {
			if strings.EqualFold(w, d) {
				ok = true
			}
		}
		if !ok {
			return false
		}
	}
	return true
}

// chooseRoot picks the named download root. Without a name it is "spese",
// and only for invoice types: any other attachment must say where it goes,
// so work files never land among the invoices by default.
func chooseRoot(roots map[string]string, name string, mimes []string) (string, string, error) {
	if len(roots) == 0 {
		return "", "", errors.New("no download_roots in config: downloads are disabled")
	}
	if name == "" {
		if !invoiceOnly(mimes) {
			return "", "", fmt.Errorf("root is required when mime_types is not limited to invoices "+
				"(PDF, FatturaPA XML/P7M); configured roots: %s", rootList(roots))
		}
		name = invoiceRoot
	}
	path, ok := roots[name]
	if !ok {
		return "", "", fmt.Errorf("download root %q is not configured; configured roots: %s", name, rootList(roots))
	}
	return name, path, nil
}

func rootList(roots map[string]string) string {
	names := make([]string, 0, len(roots))
	for n := range roots {
		names = append(names, n)
	}
	sort.Strings(names)
	return strings.Join(names, ", ")
}

// resolveDest returns an absolute directory inside root. The subdirectory is
// created if needed; symlinks that would leave root are rejected.
func resolveDest(root, sub string) (string, error) {
	if root == "" {
		return "", errors.New("download root is empty: downloads are disabled")
	}
	rootAbs, err := filepath.EvalSymlinks(root)
	if err != nil {
		return "", fmt.Errorf("download root: %w", err)
	}
	if filepath.IsAbs(sub) {
		return "", errors.New("dest_dir must be relative to the download root")
	}
	dest := filepath.Join(rootAbs, sub)
	if !within(rootAbs, dest) {
		return "", fmt.Errorf("dest_dir %q escapes the download root", sub)
	}
	// Check the deepest directory that already exists before creating any:
	// MkdirAll follows symlinks, so a link inside the root would otherwise
	// get directories created outside it before the refusal below.
	existing := dest
	for {
		if _, err := os.Lstat(existing); err == nil {
			break
		}
		existing = filepath.Dir(existing)
	}
	if real, err := filepath.EvalSymlinks(existing); err != nil || !within(rootAbs, real) {
		return "", fmt.Errorf("dest_dir %q resolves outside the download root", sub)
	}
	if err := os.MkdirAll(dest, 0o755); err != nil {
		return "", err
	}
	real, err := filepath.EvalSymlinks(dest)
	if err != nil {
		return "", err
	}
	if !within(rootAbs, real) {
		return "", fmt.Errorf("dest_dir %q resolves outside the download root", sub)
	}
	return real, nil
}

func within(root, p string) bool {
	rel, err := filepath.Rel(root, p)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// writeUnique writes data into dir/name. Identical content already present is
// reported, not duplicated; different content gets a numbered name. Existing
// files are never overwritten.
func writeUnique(dir, name string, data []byte) (path string, sum string, existed bool, err error) {
	h := sha256.Sum256(data)
	sum = hex.EncodeToString(h[:])
	ext := filepath.Ext(name)
	stem := strings.TrimSuffix(name, ext)
	for i := 0; i < 1000; i++ {
		cand := name
		if i > 0 {
			cand = fmt.Sprintf("%s (%d)%s", stem, i, ext)
		}
		path = filepath.Join(dir, cand)
		old, rerr := os.ReadFile(path)
		if rerr == nil {
			oh := sha256.Sum256(old)
			if hex.EncodeToString(oh[:]) == sum {
				return path, sum, true, nil
			}
			continue
		}
		if !errors.Is(rerr, os.ErrNotExist) {
			return "", "", false, rerr
		}
		f, oerr := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if errors.Is(oerr, os.ErrExist) {
			continue
		}
		if oerr != nil {
			return "", "", false, oerr
		}
		if _, werr := f.Write(data); werr != nil {
			f.Close()
			os.Remove(path)
			return "", "", false, werr
		}
		if err := f.Close(); err != nil {
			return "", "", false, err
		}
		if err := quarantine(path); err != nil {
			// Some volumes have no extended attributes: the file is good.
			auditf("download file=%s: no quarantine mark: %v", path, err)
		}
		return path, sum, false, nil
	}
	return "", "", false, fmt.Errorf("too many files named %s", name)
}
