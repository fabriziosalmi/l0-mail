package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// Config lives in ~/.config/l0-mail/config.json (or $L0_MAIL_CONFIG).
//
//	{
//	  "download_roots": {
//	    "spese": "/Users/you/Documents/invoices",
//	    "work": "/Users/you/Downloads/l0-mail"
//	  },
//	  "profiles": {
//	    "restricted": {
//	      "deny_addresses": ["boss@freemail.example", "@clientco.example"],
//	      "deny_labels": ["Clientco"],
//	      "deny_terms": ["clientco", "projectx"]
//	    }
//	  }
//	}
//
// The "full" profile needs no entry. Any other profile must exist and must
// deny something: a restricted profile with an empty deny list would look
// safe and filter nothing, so it refuses to start.
//
// The older single "download_root" is still read and becomes the root named
// "spese" (invoiceRoot), the one used when download_attachments gets no root.
type Config struct {
	DownloadRoot  string             `json:"download_root"`
	DownloadRoots map[string]string  `json:"download_roots"`
	Profiles      map[string]Profile `json:"profiles"`
}

// invoiceRoot is the root download_attachments uses when it is given no root
// and asks only for invoice types.
const invoiceRoot = "spese"

var rootName = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,31}$`)

// downloadRoots merges download_root into download_roots as "spese" and
// checks every entry: a lowercase name and an absolute path. A config that
// gives "spese" two different paths is refused rather than guessed.
func (c *Config) downloadRoots() (map[string]string, error) {
	roots := map[string]string{}
	for name, path := range c.DownloadRoots {
		roots[name] = path
	}
	if c.DownloadRoot != "" {
		if p, ok := roots[invoiceRoot]; ok && filepath.Clean(p) != filepath.Clean(c.DownloadRoot) {
			return nil, fmt.Errorf("download_root %q and download_roots.%s %q disagree: keep one", c.DownloadRoot, invoiceRoot, p)
		}
		roots[invoiceRoot] = c.DownloadRoot
	}
	for name, path := range roots {
		if !rootName.MatchString(name) {
			return nil, fmt.Errorf("download_roots: name %q must be lowercase letters, digits, - or _", name)
		}
		if !filepath.IsAbs(path) {
			return nil, fmt.Errorf("download_roots.%s: %q must be an absolute path", name, path)
		}
		roots[name] = filepath.Clean(path)
	}
	return roots, nil
}

type Profile struct {
	DenyAddresses []string `json:"deny_addresses"`
	DenyLabels    []string `json:"deny_labels"`
	// DenyTerms withholds a message whose subject, snippet or body contains
	// any term (case-insensitive). Needed for client mail that carries no
	// client address, e.g. alerts sent to yourself or vendor reports
	// addressed to you on the client's behalf.
	DenyTerms []string `json:"deny_terms"`
}

func configPath() string {
	if p := os.Getenv("L0_MAIL_CONFIG"); p != "" {
		return p
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".config", "l0-mail", "config.json")
}

func loadConfig(path string) (*Config, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return &Config{}, nil
	}
	if err != nil {
		return nil, err
	}
	var c Config
	dec := json.NewDecoder(bytes.NewReader(b))
	// A misspelled deny_* key must not leave a profile that filters less
	// than its owner believes.
	dec.DisallowUnknownFields()
	if err := dec.Decode(&c); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, fmt.Errorf("%s: text after the end of the JSON object", path)
	}
	return &c, nil
}

// resolveProfile returns nil for "full" (no filtering).
func (c *Config) resolveProfile(name string) (*Profile, error) {
	seen := map[string]string{}
	for n := range c.Profiles {
		// One index file per profile, and macOS volumes ignore case.
		l := strings.ToLower(n)
		if l == "full" {
			return nil, fmt.Errorf(`profiles.%s: "full" is the profile that withholds nothing, give yours another name`, n)
		}
		if o, dup := seen[l]; dup {
			return nil, fmt.Errorf("profiles %q and %q differ only in case", o, n)
		}
		seen[l] = n
	}
	if name == "" || name == "full" {
		return nil, nil
	}
	if !profileName.MatchString(name) {
		return nil, fmt.Errorf("profile name %q must be letters, digits, - or _", name)
	}
	p, ok := c.Profiles[name]
	if !ok {
		return nil, fmt.Errorf("profile %q not found in %s", name, configPath())
	}
	if len(p.DenyAddresses) == 0 && len(p.DenyLabels) == 0 && len(p.DenyTerms) == 0 {
		return nil, fmt.Errorf("profile %q denies nothing: refusing to start", name)
	}
	// Every entry must be able to match: one that cannot would make the
	// profile look stricter than it is.
	var out Profile
	for _, a := range p.DenyAddresses {
		v := strings.ToLower(strings.TrimSpace(a))
		if !denyAddress.MatchString(v) {
			return nil, fmt.Errorf("profile %q: deny_addresses %q must be an address or @domain", name, a)
		}
		out.DenyAddresses = append(out.DenyAddresses, v)
	}
	for _, l := range p.DenyLabels {
		v := strings.TrimSuffix(strings.TrimSpace(l), "/")
		if v == "" {
			return nil, fmt.Errorf("profile %q: deny_labels has a blank entry", name)
		}
		out.DenyLabels = append(out.DenyLabels, v)
	}
	for _, t := range p.DenyTerms {
		v := normalizeText(t)
		if strings.TrimSpace(strings.ReplaceAll(v, `"`, "")) == "" {
			return nil, fmt.Errorf("profile %q: deny_terms has a blank entry", name)
		}
		out.DenyTerms = append(out.DenyTerms, v)
	}
	return &out, nil
}

// denyAddress is an address or @domain. No wildcards: "*@client.example"
// would never equal a real address.
var denyAddress = regexp.MustCompile(`^([\p{L}\p{N}.!#$%&+/=?^_{|}~-][\p{L}\p{N}.!#$%&'+/=?^_{|}~-]*)?@([\p{L}\p{N}_-]+\.)+[\p{L}\p{N}-]+$`)

var profileName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)

// serveProfile refuses to start the server on the full profile by omission
// when the config has restricted ones: the registration must say which.
func (c *Config) serveProfile(given bool) error {
	if given || len(c.Profiles) == 0 {
		return nil
	}
	return errors.New("config.json has restricted profiles: start the server with --profile full or --profile <name>")
}
