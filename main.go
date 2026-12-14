// Command l0-mail is a local Gmail MCP server. It reads, searches and
// downloads attachments. It cannot send mail: see guard.go.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"google.golang.org/api/gmail/v1"
	"google.golang.org/api/option"
)

var Version = "dev"

const usage = `l0-mail: local Gmail MCP server (read, search, attachments; never sends)

Usage:
  l0-mail auth [--client <client_secret.json>]   store OAuth client and run consent
  l0-mail serve [--profile full|<name>]           run the MCP server on stdio (default)
  l0-mail whoami [--profile ...]                  check the token and print the account
  l0-mail sync [--profile ...] [--months 24] [--max N] [--rate 4] [--reset]
                                                  build or update the local metadata index
  l0-mail version
  l0-mail help

--profile is full when omitted; serve asks for it when config.json has
restricted profiles. --rate is messages read per second.
`

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "l0-mail:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string) error {
	cmd := "serve"
	if len(args) > 0 && args[0] != "" && args[0][0] != '-' {
		cmd, args = args[0], args[1:]
	}
	fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
	fs.SetOutput(io.Discard) // run prints the usage text and the error itself
	client := fs.String("client", "", "OAuth client JSON to import (auth only)")
	profile := fs.String("profile", "full", "profile from config.json")
	months := fs.Int("months", defaultWindowMonths, "first sync window in months (sync only)")
	max := fs.Int("max", 0, "stop the first sync after this many messages, 0 = no limit (sync only)")
	reset := fs.Bool("reset", false, "empty the index and start a new first sync (sync only)")
	rateFlag := fs.Float64("rate", fetchPerSecond, "messages read per second (sync only)")
	if err := fs.Parse(args); errors.Is(err, flag.ErrHelp) {
		fmt.Print(usage)
		return nil
	} else if err != nil {
		return fmt.Errorf("%w (see l0-mail help)", err)
	}
	if cmd != "help" && fs.NArg() > 0 {
		// "serve restricted" without --profile must not start on full.
		return fmt.Errorf("unexpected argument %q (see l0-mail help)", fs.Arg(0))
	}
	given := false
	fs.Visit(func(f *flag.Flag) { given = given || f.Name == "profile" })
	switch cmd {
	case "auth":
		return cmdAuth(ctx, *client)
	case "serve", "whoami":
		if cmd == "serve" {
			cfg, err := loadConfig(configPath())
			if err != nil {
				return err
			}
			if err := cfg.serveProfile(given); err != nil {
				return err
			}
		}
		mb, err := openMailbox(ctx, *profile)
		if err != nil {
			return err
		}
		if cmd == "whoami" {
			p, err := mb.svc.Users.GetProfile("me").Context(ctx).Do()
			if err != nil {
				return err
			}
			fmt.Printf("%s (profile %s, %d messages)\n", p.EmailAddress, *profile, p.MessagesTotal)
			if mb.profile != nil {
				_, err = mb.labelNames(ctx, true) // warns about deny_labels that match nothing
				return err
			}
			return nil
		}
		s := mcp.NewServer(&mcp.Implementation{Name: "l0-mail", Version: Version}, nil)
		registerTools(s, mb)
		return s.Run(ctx, &mcp.StdioTransport{})
	case "sync":
		mb, err := openMailbox(ctx, *profile)
		if err != nil {
			return err
		}
		return cmdSync(ctx, mb, *months, *max, *reset, *rateFlag)
	case "version":
		fmt.Println(Version)
		return nil
	case "help":
		fmt.Print(usage)
		return nil
	}
	fmt.Fprint(os.Stderr, usage)
	return errors.New("unknown command " + cmd)
}

func openMailbox(ctx context.Context, profileName string) (*mailbox, error) {
	cfg, err := loadConfig(configPath())
	if err != nil {
		return nil, err
	}
	p, err := cfg.resolveProfile(profileName)
	if err != nil {
		return nil, err
	}
	roots, err := cfg.downloadRoots()
	if err != nil {
		return nil, err
	}
	hc, err := gmailHTTPClient(ctx)
	if err != nil {
		return nil, err
	}
	svc, err := gmail.NewService(ctx, option.WithHTTPClient(hc))
	if err != nil {
		return nil, err
	}
	return &mailbox{svc: svc, profile: p, profileName: profileName, roots: roots}, nil
}

func cmdSync(ctx context.Context, mb *mailbox, months, max int, reset bool, perSecond float64) error {
	if reset {
		// Before mb.index(), which refuses an index built with other rules.
		old, err := openIndex(mb.profileName)
		if err != nil {
			return err
		}
		err = old.reset(mb.profile)
		old.Close()
		if err != nil {
			return err
		}
	}
	ix, err := mb.index()
	if err != nil {
		return err
	}
	defer ix.Close()
	start := time.Now()
	rep, err := runSync(ctx, mb, ix, months, max, perSecond, func(r syncReport) {
		fmt.Fprintf(os.Stderr, "%s  fetched %d, stored %d, indexed %d (%s .. %s)\n",
			time.Since(start).Round(time.Second), r.Fetched, r.Stored, r.Indexed, r.Oldest, r.Newest)
	})
	if err != nil {
		return err
	}
	b, _ := json.MarshalIndent(rep, "", "  ")
	fmt.Println(string(b))
	fmt.Fprintln(os.Stderr, "index:", ix.path)
	return nil
}
