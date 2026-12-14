package main

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	maxCountQueries = 20
	countCap        = 200000
)

type countIn struct {
	Queries []string `json:"queries" jsonschema:"Gmail searches to count, at most 20"`
}

type countResult struct {
	Query  string `json:"query"`
	Count  int    `json:"count"`
	Capped bool   `json:"capped,omitempty"`
}

type countOut struct {
	Results []countResult `json:"results"`
	Note    string        `json:"note,omitempty"`
}

// countNote: ids are counted without reading the messages, so the count
// rests on the search exclusions alone.
const countNote = "restricted profile: Gmail searches cannot exclude everything the profile withholds (for example a denied address in Reply-To), so a count can include messages that no tool shows"

func registerCountTools(s *mcp.Server, mb *mailbox) {
	mcp.AddTool(s, &mcp.Tool{
		Name:        "count_messages",
		Description: "Exact number of messages matching each Gmail query (Gmail's own estimate stops at 201). Up to 20 queries, counted up to 200000 each.",
		Annotations: readOnly("Count messages"),
	}, mb.countMessages)
}

func (mb *mailbox) countMessages(ctx context.Context, _ *mcp.CallToolRequest, in countIn) (*mcp.CallToolResult, countOut, error) {
	if len(in.Queries) == 0 || len(in.Queries) > maxCountQueries {
		return nil, countOut{}, errors.New("give between 1 and 20 queries")
	}
	var out countOut
	for _, q := range in.Queries {
		if unread, ok := inboxOnly(q); ok && mb.profile == nil {
			n, err := mb.inboxTotal(ctx, unread)
			if err != nil {
				return nil, countOut{}, err
			}
			out.Results = append(out.Results, countResult{Query: q, Count: n})
			continue
		}
		narrowed, err := mb.narrow(ctx, q)
		if err != nil {
			return nil, countOut{}, fmt.Errorf("query %q: %w", q, err)
		}
		n, capped, err := mb.countIDs(ctx, narrowed, countCap)
		if err != nil {
			return nil, countOut{}, err
		}
		out.Results = append(out.Results, countResult{Query: q, Count: n, Capped: capped})
	}
	if mb.profile != nil {
		out.Note = countNote
	}
	return nil, out, nil
}

// inboxOnly reports whether q is exactly `in:inbox` or `in:inbox is:unread`
// (any order, any case). Those counts come from the INBOX label's own
// totals: one request instead of one per 500 messages. Only INBOX: Trash and
// Spam drop it, so its totals match the search, while a user label stays on
// trashed messages that a search leaves out.
func inboxOnly(q string) (unread, ok bool) {
	terms := strings.Fields(strings.ToLower(q))
	switch {
	case len(terms) == 1 && terms[0] == "in:inbox":
		return false, true
	case len(terms) == 2 && (terms[0] == "in:inbox" && terms[1] == "is:unread" || terms[0] == "is:unread" && terms[1] == "in:inbox"):
		return true, true
	}
	return false, false
}

// inboxTotal is only for the full profile: under a restricted profile the
// label totals would include withheld messages.
func (mb *mailbox) inboxTotal(ctx context.Context, unread bool) (int, error) {
	l, err := mb.svc.Users.Labels.Get("me", "INBOX").Fields("messagesTotal", "messagesUnread").Context(ctx).Do()
	if err != nil {
		return 0, err
	}
	if unread {
		return int(l.MessagesUnread), nil
	}
	return int(l.MessagesTotal), nil
}

func (mb *mailbox) countIDs(ctx context.Context, q string, limit int) (int, bool, error) {
	call := mb.svc.Users.Messages.List("me").Q(q).MaxResults(500).Fields("messages/id", "nextPageToken").Context(ctx)
	n := 0
	for {
		res, err := call.Do()
		if err != nil {
			return 0, false, err
		}
		n += len(res.Messages)
		if n >= limit {
			return n, true, nil
		}
		if res.NextPageToken == "" {
			return n, false, nil
		}
		call = call.PageToken(res.NextPageToken)
	}
}
