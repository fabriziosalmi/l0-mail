package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	// maxBulk bounds one bulk_modify. Listing costs 5 units per 500 ids and
	// batchModify 50 units per 1000, so this stays well inside the quota.
	maxBulk = 5000
	// Under a restricted profile every message is fetched to run withheld(),
	// at 5 units each: keep that set small.
	maxBulkRestricted = 500
	tokenTTL          = 10 * time.Minute
	sampleSize        = 10
)

type pendingBulk struct {
	query       string
	add, remove []string
	fingerprint string
	expires     time.Time
}

type bulkIn struct {
	Query        string   `json:"query" jsonschema:"Gmail search selecting the messages"`
	Add          []string `json:"add,omitempty"`
	Remove       []string `json:"remove,omitempty" jsonschema:"INBOX archives, UNREAD marks read"`
	ConfirmToken string   `json:"confirm_token,omitempty" jsonschema:"token from the preview call; omit to get a preview"`
}

type bulkOut struct {
	Preview      bool         `json:"preview"`
	Count        int          `json:"count"`
	Samples      []msgSummary `json:"samples,omitempty"`
	ConfirmToken string       `json:"confirm_token,omitempty"`
	ExpiresAt    string       `json:"expires_at,omitempty"`
	OpID         string       `json:"op_id,omitempty"`
}

type undoIn struct {
	OpID string `json:"op_id"`
}

type undoOut struct {
	OpID     string `json:"op_id"`
	UndoOf   string `json:"undo_of"`
	Messages int    `json:"messages"`
}

func registerBulkTools(s *mcp.Server, mb *mailbox) {
	f := false
	mcp.AddTool(s, &mcp.Tool{
		Name: "bulk_modify",
		Description: fmt.Sprintf("Add or remove labels on every message matching a Gmail query (up to %d). "+
			"Call once without confirm_token to get the count, samples and a token; call again with the token "+
			"within 10 minutes to apply. The token is single use and is refused if the matching set changed. "+
			"TRASH and SPAM cannot be used. Reversible with undo(op_id).", maxBulk),
		Annotations: &mcp.ToolAnnotations{Title: "Bulk modify labels", DestructiveHint: &f, OpenWorldHint: &f},
	}, mb.bulkModify)
	mcp.AddTool(s, &mcp.Tool{
		Name:        "undo",
		Description: "Reverse a modify_labels or bulk_modify operation by op_id: restores exactly the labels it changed. Each operation can be undone once.",
		Annotations: &mcp.ToolAnnotations{Title: "Undo label operation", DestructiveHint: &f, OpenWorldHint: &f},
	}, mb.undo)
}

// listIDs returns every message id matching q (and labelID, if set).
func (mb *mailbox) listIDs(ctx context.Context, q, labelID string, limit int) ([]string, error) {
	var ids []string
	call := mb.svc.Users.Messages.List("me").Q(q).MaxResults(500).Context(ctx)
	if labelID != "" {
		call = call.LabelIds(labelID)
	}
	token := ""
	for {
		if token != "" {
			call = call.PageToken(token)
		}
		res, err := call.Do()
		if err != nil {
			return nil, err
		}
		for _, m := range res.Messages {
			ids = append(ids, m.Id)
		}
		if len(ids) > limit {
			return nil, fmt.Errorf("query matches more than %d messages: narrow it", limit)
		}
		if res.NextPageToken == "" {
			return ids, nil
		}
		token = res.NextPageToken
	}
}

func fingerprint(ids, add, remove []string) string {
	s := append([]string{}, ids...)
	sort.Strings(s)
	h := sha256.New()
	fmt.Fprintf(h, "%s|%s|%s", strings.Join(s, ","), strings.Join(add, ","), strings.Join(remove, ","))
	return hex.EncodeToString(h.Sum(nil))
}

func (mb *mailbox) bulkModify(ctx context.Context, _ *mcp.CallToolRequest, in bulkIn) (*mcp.CallToolResult, bulkOut, error) {
	if strings.TrimSpace(in.Query) == "" {
		return nil, bulkOut{}, errors.New("query is empty: bulk_modify never runs on the whole mailbox")
	}
	add, err := mb.resolveLabels(ctx, in.Add)
	if err != nil {
		return nil, bulkOut{}, err
	}
	remove, err := mb.resolveLabels(ctx, in.Remove)
	if err != nil {
		return nil, bulkOut{}, err
	}
	if len(add) == 0 && len(remove) == 0 {
		return nil, bulkOut{}, errors.New("nothing to add or remove")
	}
	q, err := mb.narrow(ctx, in.Query)
	if err != nil {
		return nil, bulkOut{}, err
	}
	limit := maxBulk
	if mb.profile != nil {
		limit = maxBulkRestricted
	}
	ids, err := mb.listIDs(ctx, q, "", limit)
	if err != nil {
		return nil, bulkOut{}, err
	}
	if len(ids) == 0 {
		return nil, bulkOut{Preview: true}, nil
	}
	fp := fingerprint(ids, add, remove)

	if in.ConfirmToken == "" {
		return mb.bulkPreview(ctx, in.Query, ids, add, remove, fp)
	}

	mb.pendingMu.Lock()
	p := mb.pending[in.ConfirmToken]
	delete(mb.pending, in.ConfirmToken) // single use, even when refused below
	mb.pendingMu.Unlock()
	switch {
	case p == nil:
		return nil, bulkOut{}, errors.New("unknown or already used confirm_token: call bulk_modify without a token for a new preview")
	case time.Now().After(p.expires):
		return nil, bulkOut{}, errors.New("confirm_token expired: preview again")
	case p.query != in.Query || p.fingerprint != fp:
		return nil, bulkOut{}, errors.New("the matching messages or the requested change differ from the preview: preview again")
	}
	if mb.profile != nil {
		if err := mb.checkVisible(ctx, ids); err != nil {
			return nil, bulkOut{}, err
		}
	}

	// Before state per label: which of these messages already had it.
	had := map[string][]string{}
	inSet := make(map[string]bool, len(ids))
	for _, id := range ids {
		inSet[id] = true
	}
	for _, l := range dedupe(append(append([]string{}, add...), remove...)) {
		withL, err := mb.listIDs(ctx, q, l, limit+1)
		if err != nil {
			return nil, bulkOut{}, err
		}
		for _, id := range withL {
			if inSet[id] {
				had[l] = append(had[l], id)
			}
		}
	}
	rec := opRecord{Tool: "bulk_modify", Query: in.Query, Add: add, Remove: remove, IDs: ids, Had: had}
	if err := mb.commitOp(ctx, &rec, []labelChange{{ids: ids, add: add, remove: remove}}); err != nil {
		return nil, bulkOut{}, err
	}
	return nil, bulkOut{Count: len(ids), OpID: rec.OpID}, nil
}

func (mb *mailbox) bulkPreview(ctx context.Context, query string, ids, add, remove []string, fp string) (*mcp.CallToolResult, bulkOut, error) {
	if mb.profile != nil {
		if err := mb.checkVisible(ctx, ids); err != nil {
			return nil, bulkOut{}, err
		}
	}
	names, err := mb.labelNames(ctx, false)
	if err != nil {
		return nil, bulkOut{}, err
	}
	out := bulkOut{Preview: true, Count: len(ids)}
	for _, id := range ids[:min(sampleSize, len(ids))] {
		m, err := mb.fetch(ctx, id, metaHeaders)
		if err != nil {
			return nil, bulkOut{}, err
		}
		if withheld(mb.profile, m, names) {
			return nil, bulkOut{}, fmt.Errorf("message %s: %w", id, errWithheld)
		}
		out.Samples = append(out.Samples, summarize(m, names))
	}
	token, exp, err := mb.storeToken(&pendingBulk{query: query, add: add, remove: remove, fingerprint: fp})
	if err != nil {
		return nil, bulkOut{}, err
	}
	out.ConfirmToken = token
	out.ExpiresAt = exp.UTC().Format(time.RFC3339)
	return nil, out, nil
}

// storeToken registers a preview under a fresh random token valid for
// tokenTTL, dropping expired entries.
func (mb *mailbox) storeToken(p *pendingBulk) (string, time.Time, error) {
	tb := make([]byte, 16)
	if _, err := rand.Read(tb); err != nil {
		return "", time.Time{}, err
	}
	token := hex.EncodeToString(tb)
	p.expires = time.Now().Add(tokenTTL)
	mb.pendingMu.Lock()
	defer mb.pendingMu.Unlock()
	if mb.pending == nil {
		mb.pending = map[string]*pendingBulk{}
	}
	for k, v := range mb.pending {
		if time.Now().After(v.expires) {
			delete(mb.pending, k)
		}
	}
	mb.pending[token] = p
	return token, p.expires, nil
}

// checkVisible fetches every message and refuses the set if any is withheld.
func (mb *mailbox) checkVisible(ctx context.Context, ids []string) error {
	names, err := mb.labelNames(ctx, false)
	if err != nil {
		return err
	}
	for _, id := range ids {
		m, err := mb.fetch(ctx, id, metaHeaders)
		if err != nil {
			return err
		}
		if withheld(mb.profile, m, names) {
			return fmt.Errorf("message %s: %w", id, errWithheld)
		}
	}
	return nil
}

// profileKey treats the empty name of early records as "full".
func profileKey(name string) string {
	if name == "" {
		return "full"
	}
	return name
}

func readOps() ([]opRecord, error) {
	f, err := os.Open(opsPath())
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []opRecord
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 1<<20), 64<<20)
	for sc.Scan() {
		var r opRecord
		if err := json.Unmarshal(sc.Bytes(), &r); err != nil {
			return nil, fmt.Errorf("ops log corrupt: %w", err)
		}
		out = append(out, r)
	}
	return out, sc.Err()
}

// hadSets returns, per touched label, the set of messages that had it
// before the operation.
func hadSets(r opRecord) map[string]map[string]bool {
	out := map[string]map[string]bool{}
	for _, l := range append(append([]string{}, r.Add...), r.Remove...) {
		out[l] = map[string]bool{}
	}
	if r.Had != nil {
		for l, ids := range r.Had {
			if out[l] == nil {
				out[l] = map[string]bool{}
			}
			for _, id := range ids {
				out[l][id] = true
			}
		}
		return out
	}
	for id, labels := range r.Before {
		for _, l := range labels {
			if out[l] != nil {
				out[l][id] = true
			}
		}
	}
	return out
}

// reverseChanges computes the label changes that restore the state before r:
// labels r added come off the messages that did not have them, labels r
// removed go back on the messages that had them.
func reverseChanges(r opRecord) []labelChange {
	had := hadSets(r)
	var out []labelChange
	for _, l := range r.Add {
		var ids []string
		for _, id := range r.IDs {
			if !had[l][id] {
				ids = append(ids, id)
			}
		}
		if len(ids) > 0 {
			out = append(out, labelChange{ids: ids, remove: []string{l}})
		}
	}
	for _, l := range r.Remove {
		var ids []string
		for _, id := range r.IDs {
			if had[l][id] {
				ids = append(ids, id)
			}
		}
		if len(ids) > 0 {
			out = append(out, labelChange{ids: ids, add: []string{l}})
		}
	}
	return out
}

func (mb *mailbox) undo(ctx context.Context, _ *mcp.CallToolRequest, in undoIn) (*mcp.CallToolResult, undoOut, error) {
	ops, err := readOps()
	if err != nil {
		return nil, undoOut{}, err
	}
	var target *opRecord
	for i := range ops {
		if ops[i].UndoOf == in.OpID {
			return nil, undoOut{}, fmt.Errorf("%s was already undone by %s", in.OpID, ops[i].OpID)
		}
		if ops[i].OpID == in.OpID {
			target = &ops[i]
		}
	}
	switch {
	case target == nil:
		return nil, undoOut{}, fmt.Errorf("op %s not found", in.OpID)
	case target.UndoOf != "":
		return nil, undoOut{}, errors.New("an undo cannot itself be undone: redo the original change instead")
	case profileKey(target.Profile) != profileKey(mb.profileName):
		return nil, undoOut{}, fmt.Errorf("op %s was made under profile %q; undo it from that profile", in.OpID, profileKey(target.Profile))
	}
	if len(target.IDs) == 0 {
		// Records written before v0.2 #3 only carry Before.
		for id := range target.Before {
			target.IDs = append(target.IDs, id)
		}
		sort.Strings(target.IDs)
	}
	if mb.profile != nil {
		// Mail can become withheld after the change that is undone.
		if err := mb.checkVisible(ctx, target.IDs); err != nil {
			return nil, undoOut{}, err
		}
	}
	changes := reverseChanges(*target)
	rec := opRecord{Tool: "undo", UndoOf: target.OpID, IDs: target.IDs}
	for _, c := range changes {
		rec.Add = dedupe(append(rec.Add, c.add...))
		rec.Remove = dedupe(append(rec.Remove, c.remove...))
	}
	if err := mb.commitOp(ctx, &rec, changes); err != nil {
		return nil, undoOut{}, err
	}
	n := 0
	for _, c := range changes {
		n += len(c.ids)
	}
	return nil, undoOut{OpID: rec.OpID, UndoOf: target.OpID, Messages: n}, nil
}
