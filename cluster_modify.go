package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// modify_cluster applies a label change to exactly the messages of one
// cluster, as the index knows them, instead of a Gmail query that only
// approximates the cluster (from:github.com also matches subdomains, and a
// subject template has no Gmail query at all).
//
// The index can lag Gmail, and undo needs the true before state. So both the
// preview and the apply first replay Gmail history into the index; the apply
// then recomputes the set and refuses it if it differs from the preview. The
// before state comes from the index right after that replay.

type modifyClusterIn struct {
	clusterScope
	Key          string   `json:"key" jsonschema:"the cluster key as returned by clusters"`
	Add          []string `json:"add,omitempty"`
	Remove       []string `json:"remove,omitempty" jsonschema:"INBOX archives, UNREAD marks read"`
	ConfirmToken string   `json:"confirm_token,omitempty" jsonschema:"token from the preview call; omit to get a preview"`
}

type modifyClusterOut struct {
	Preview      bool         `json:"preview"`
	Count        int          `json:"count"`
	Samples      []msgSummary `json:"samples,omitempty"`
	ConfirmToken string       `json:"confirm_token,omitempty"`
	ExpiresAt    string       `json:"expires_at,omitempty"`
	OpID         string       `json:"op_id,omitempty"`
	Synced       syncReport   `json:"index_sync"`
}

func registerClusterModifyTool(s *mcp.Server, mb *mailbox) {
	f := false
	mcp.AddTool(s, &mcp.Tool{
		Name: "modify_cluster",
		Description: fmt.Sprintf("Add or remove labels on exactly the messages of one cluster (same by/scope as clusters, plus the cluster key), up to %d. "+
			"Call once without confirm_token: the index is synced, then count, samples and a token. Call again with the token within 10 minutes: "+
			"the index is synced again and the change applies only if the set is unchanged. TRASH and SPAM cannot be used. Reversible with undo(op_id). "+
			"Needs a complete first sync.", maxBulk),
		Annotations: &mcp.ToolAnnotations{Title: "Modify cluster labels", DestructiveHint: &f, OpenWorldHint: &f},
	}, mb.modifyCluster)
}

// clusterIDs returns the ids of one cluster and, per label id, which of them
// carry it.
func (ix *index) clusterIDs(ctx context.Context, sc clusterScope, key string, labels []string) ([]string, map[string][]string, error) {
	col, cond, args, _, err := ix.scopeSQL(sc)
	if err != nil {
		return nil, nil, err
	}
	rows, err := ix.db.QueryContext(ctx, `SELECT id FROM messages m WHERE `+cond+` AND `+col+` = ? ORDER BY id`, append(args, key)...)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, nil, err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	had := map[string][]string{}
	for _, l := range labels {
		lrows, err := ix.db.QueryContext(ctx, `SELECT m.id FROM messages m JOIN message_labels l ON l.message_id = m.id
			WHERE l.label_id = ? AND `+cond+` AND `+col+` = ? ORDER BY m.id`, append(append([]any{l}, args...), key)...)
		if err != nil {
			return nil, nil, err
		}
		for lrows.Next() {
			var id string
			if err := lrows.Scan(&id); err != nil {
				lrows.Close()
				return nil, nil, err
			}
			had[l] = append(had[l], id)
		}
		lrows.Close()
	}
	return ids, had, nil
}

func (mb *mailbox) modifyCluster(ctx context.Context, _ *mcp.CallToolRequest, in modifyClusterIn) (*mcp.CallToolResult, modifyClusterOut, error) {
	if strings.TrimSpace(in.Key) == "" {
		return nil, modifyClusterOut{}, errors.New("key is empty: take it from clusters")
	}
	add, err := mb.resolveLabels(ctx, in.Add)
	if err != nil {
		return nil, modifyClusterOut{}, err
	}
	remove, err := mb.resolveLabels(ctx, in.Remove)
	if err != nil {
		return nil, modifyClusterOut{}, err
	}
	if len(add) == 0 && len(remove) == 0 {
		return nil, modifyClusterOut{}, errors.New("nothing to add or remove")
	}
	ix, err := mb.index()
	if err != nil {
		return nil, modifyClusterOut{}, err
	}
	if done, err := ix.get("backfill_done"); err != nil {
		return nil, modifyClusterOut{}, err
	} else if done != "1" {
		return nil, modifyClusterOut{}, errors.New("the first sync is incomplete: clusters do not cover the whole window yet (run `l0-mail sync`)")
	}
	var out modifyClusterOut
	if out.Synced, err = runSync(ctx, mb, ix, defaultWindowMonths, 0, 0, nil); err != nil {
		return nil, modifyClusterOut{}, fmt.Errorf("index sync before modify_cluster: %w", err)
	}
	ids, had, err := ix.clusterIDs(ctx, in.clusterScope, in.Key, dedupe(append(append([]string{}, add...), remove...)))
	if err != nil {
		return nil, modifyClusterOut{}, err
	}
	limit := maxBulk
	if mb.profile != nil {
		limit = maxBulkRestricted
	}
	switch {
	case len(ids) == 0:
		out.Preview = true
		return nil, out, nil
	case len(ids) > limit:
		return nil, modifyClusterOut{}, fmt.Errorf("cluster has %d messages, more than %d: narrow the scope (label, unread_only, older_than_days)", len(ids), limit)
	}
	spec, _ := json.Marshal(struct {
		Scope clusterScope
		Key   string
	}{in.clusterScope, in.Key})
	fp := fingerprint(append(ids, string(spec)), add, remove)

	if in.ConfirmToken == "" {
		out.Preview, out.Count = true, len(ids)
		if out.Samples, err = ix.samples(ctx, ids[:min(sampleSize, len(ids))]); err != nil {
			return nil, modifyClusterOut{}, err
		}
		token, exp, err := mb.newToken("cluster", fp)
		if err != nil {
			return nil, modifyClusterOut{}, err
		}
		out.ConfirmToken, out.ExpiresAt = token, exp.UTC().Format(time.RFC3339)
		return nil, out, nil
	}
	if err := mb.takeToken(in.ConfirmToken, "cluster", fp); err != nil {
		return nil, modifyClusterOut{}, err
	}
	if mb.profile != nil {
		// The restricted index never stores withheld mail, but labels can
		// change in Gmail between syncs: check every message, as bulk_modify does.
		if err := mb.checkVisible(ctx, ids); err != nil {
			return nil, modifyClusterOut{}, err
		}
	}
	rec := opRecord{Tool: "modify_cluster", Query: "cluster " + string(spec), Add: add, Remove: remove, IDs: ids, Had: had}
	if err := mb.commitOp(ctx, &rec, []labelChange{{ids: ids, add: add, remove: remove}}); err != nil {
		return nil, modifyClusterOut{}, err
	}
	out.Count, out.OpID = len(ids), rec.OpID
	return nil, out, nil
}

// samples reads message summaries from the index: no Gmail quota.
func (ix *index) samples(ctx context.Context, ids []string) ([]msgSummary, error) {
	var out []msgSummary
	for _, id := range ids {
		var s msgSummary
		var name string
		var ms int64
		if err := ix.db.QueryRowContext(ctx, `SELECT id, from_name, from_addr, to_addrs, subject, date_ms FROM messages WHERE id = ?`, id).
			Scan(&s.ID, &name, &s.From, &s.To, &s.Subject, &ms); err != nil {
			return nil, err
		}
		if name != "" {
			s.From = name + " <" + s.From + ">"
		}
		s.Date = time.UnixMilli(ms).UTC().Format(time.RFC3339)
		rows, err := ix.db.QueryContext(ctx, `SELECT COALESCE(n.name, l.label_id) FROM message_labels l LEFT JOIN labels n ON n.id = l.label_id WHERE l.message_id = ? ORDER BY 1`, id)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var l string
			if err := rows.Scan(&l); err != nil {
				rows.Close()
				return nil, err
			}
			s.Labels = append(s.Labels, l)
		}
		rows.Close()
		out = append(out, s)
	}
	return out, nil
}
