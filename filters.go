package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"google.golang.org/api/gmail/v1"
)

// Filters change how all future mail is handled, so they are full-profile
// only, go through a preview with a single-use token like bulk_modify, and
// can never forward or trash (see checkFilterBody in guard.go). There is no
// tool to remove a filter: that is done by hand in Gmail settings.

var errFullOnly = errors.New("filters are available only under the full profile")

type filterIn struct {
	From          string   `json:"from,omitempty"`
	To            string   `json:"to,omitempty"`
	Subject       string   `json:"subject,omitempty"`
	Query         string   `json:"query,omitempty" jsonschema:"extra Gmail search terms the message must match"`
	NegatedQuery  string   `json:"negated_query,omitempty" jsonschema:"Gmail search terms the message must not match"`
	HasAttachment bool     `json:"has_attachment,omitempty"`
	AddLabels     []string `json:"add_labels,omitempty"`
	RemoveLabels  []string `json:"remove_labels,omitempty" jsonschema:"INBOX skips the inbox, UNREAD marks read"`
	ConfirmToken  string   `json:"confirm_token,omitempty" jsonschema:"token from the preview call; omit to get a preview"`
}

type filterOut struct {
	Preview         bool         `json:"preview"`
	EquivalentQuery string       `json:"equivalent_query"`
	ExistingMatches *int         `json:"existing_matches,omitempty"`
	MatchesCapped   bool         `json:"existing_matches_capped,omitempty"`
	Samples         []msgSummary `json:"samples,omitempty"`
	ConfirmToken    string       `json:"confirm_token,omitempty"`
	ExpiresAt       string       `json:"expires_at,omitempty"`
	FilterID        string       `json:"filter_id,omitempty"`
}

type filterInfo struct {
	ID       string         `json:"id"`
	Criteria map[string]any `json:"criteria"`
	Action   map[string]any `json:"action"`
}

type filtersOut struct {
	Filters []filterInfo `json:"filters"`
}

func registerFilterTools(s *mcp.Server, mb *mailbox) {
	f := false
	mcp.AddTool(s, &mcp.Tool{
		Name:        "list_filters",
		Description: "List Gmail filters (criteria and actions). Full profile only.",
		Annotations: readOnly("List filters"),
	}, mb.listFilters)
	mcp.AddTool(s, &mcp.Tool{
		Name: "create_filter",
		Description: "Create a Gmail filter that labels, archives (remove INBOX) or marks read (remove UNREAD) future mail. " +
			"Call once without confirm_token: returns the equivalent search, how many existing messages match, samples and a token. " +
			"Call again with the token within 10 minutes to create it. Forwarding, TRASH and SPAM are refused. " +
			"Filters act on new mail only; use bulk_modify for existing mail. Full profile only; remove filters by hand in Gmail.",
		Annotations: &mcp.ToolAnnotations{Title: "Create filter", DestructiveHint: &f, OpenWorldHint: &f},
	}, mb.createFilter)
}

func (mb *mailbox) listFilters(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, filtersOut, error) {
	if mb.profile != nil {
		return nil, filtersOut{}, errFullOnly
	}
	res, err := mb.svc.Users.Settings.Filters.List("me").Context(ctx).Do()
	if err != nil {
		return nil, filtersOut{}, err
	}
	var out filtersOut
	for _, f := range res.Filter {
		out.Filters = append(out.Filters, filterInfo{ID: f.Id, Criteria: asMap(f.Criteria), Action: asMap(f.Action)})
	}
	return nil, out, nil
}

// asMap never returns nil: Gmail returns filters with no action or no
// criteria, and the output schema wants an object.
func asMap(v any) map[string]any {
	b, _ := json.Marshal(v)
	var m map[string]any
	json.Unmarshal(b, &m)
	if m == nil {
		m = map[string]any{}
	}
	return m
}

// equivalentQuery approximates the filter criteria as a Gmail search, for
// the preview count.
func equivalentQuery(in filterIn) string {
	var parts []string
	add := func(op, v string) {
		if v = strings.TrimSpace(v); v != "" {
			parts = append(parts, op+"("+v+")")
		}
	}
	add("from:", in.From)
	add("to:", in.To)
	add("subject:", in.Subject)
	if q := strings.TrimSpace(in.Query); q != "" {
		parts = append(parts, q)
	}
	if nq := strings.TrimSpace(in.NegatedQuery); nq != "" {
		parts = append(parts, "-("+nq+")")
	}
	if in.HasAttachment {
		parts = append(parts, "has:attachment")
	}
	return strings.Join(parts, " ")
}

func (mb *mailbox) createFilter(ctx context.Context, _ *mcp.CallToolRequest, in filterIn) (*mcp.CallToolResult, filterOut, error) {
	if mb.profile != nil {
		return nil, filterOut{}, errFullOnly
	}
	q := equivalentQuery(in)
	if q == "" {
		return nil, filterOut{}, errors.New("a filter needs at least one criterion")
	}
	add, err := mb.resolveLabels(ctx, in.AddLabels)
	if err != nil {
		return nil, filterOut{}, err
	}
	remove, err := mb.resolveLabels(ctx, in.RemoveLabels)
	if err != nil {
		return nil, filterOut{}, err
	}
	if len(add) == 0 && len(remove) == 0 {
		return nil, filterOut{}, errors.New("a filter needs at least one label to add or remove")
	}
	f := &gmail.Filter{
		Criteria: &gmail.FilterCriteria{
			From: in.From, To: in.To, Subject: in.Subject, Query: in.Query,
			NegatedQuery: in.NegatedQuery, HasAttachment: in.HasAttachment,
		},
		Action: &gmail.FilterAction{AddLabelIds: add, RemoveLabelIds: remove},
	}
	spec, _ := json.Marshal(f)
	sum := sha256.Sum256(spec)
	fp := hex.EncodeToString(sum[:])

	if in.ConfirmToken == "" {
		n, capped, err := mb.countIDs(ctx, q, maxBulk)
		if err != nil {
			return nil, filterOut{}, err
		}
		out := filterOut{Preview: true, EquivalentQuery: q, ExistingMatches: &n, MatchesCapped: capped}
		ids, err := mb.svc.Users.Messages.List("me").Q(q).MaxResults(sampleSize).Context(ctx).Do()
		if err != nil {
			return nil, filterOut{}, err
		}
		names, _ := mb.labelNames(ctx, false)
		for _, m := range ids.Messages {
			full, err := mb.fetch(ctx, m.Id, metaHeaders)
			if err != nil {
				return nil, filterOut{}, err
			}
			out.Samples = append(out.Samples, summarize(full, names))
		}
		token, exp, err := mb.newToken("filter", fp)
		if err != nil {
			return nil, filterOut{}, err
		}
		out.ConfirmToken, out.ExpiresAt = token, exp.UTC().Format(time.RFC3339)
		return nil, out, nil
	}

	if err := mb.takeToken(in.ConfirmToken, "filter", fp); err != nil {
		return nil, filterOut{}, err
	}
	created, err := mb.svc.Users.Settings.Filters.Create("me", f).Context(ctx).Do()
	if err != nil {
		return nil, filterOut{}, err
	}
	auditf("create_filter id=%s spec=%s", created.Id, spec)
	return nil, filterOut{EquivalentQuery: q, FilterID: created.Id}, nil
}

// newToken and takeToken give filters the same single-use, expiring,
// fingerprint-bound tokens as bulk_modify, in the same table. The kind is
// stored with a NUL prefix so it can never equal a bulk_modify query.
func (mb *mailbox) newToken(kind, fp string) (string, time.Time, error) {
	return mb.storeToken(&pendingBulk{query: "\x00" + kind, fingerprint: fp})
}

func (mb *mailbox) takeToken(token, kind, fp string) error {
	mb.pendingMu.Lock()
	p := mb.pending[token]
	delete(mb.pending, token)
	mb.pendingMu.Unlock()
	switch {
	case p == nil:
		return errors.New("unknown or already used confirm_token: preview again")
	case time.Now().After(p.expires):
		return errors.New("confirm_token expired: preview again")
	case p.query != "\x00"+kind || p.fingerprint != fp:
		return fmt.Errorf("the request differs from the preview: preview again")
	}
	return nil
}
