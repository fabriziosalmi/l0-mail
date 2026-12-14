package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"google.golang.org/api/gmail/v1"
)

// maxDirectModify is the limit for changes applied
// without a preview. Larger sets go through bulk_modify.
const maxDirectModify = 50

// System labels that must never be added or removed here: TRASH and SPAM
// move mail towards deletion, the others are managed by Gmail itself.
var forbiddenLabels = map[string]bool{"TRASH": true, "SPAM": true, "DRAFT": true, "SENT": true, "CHAT": true}

type createLabelIn struct {
	Name string `json:"name" jsonschema:"label name; use / for nesting, e.g. projects/to-do"`
}

type createLabelOut struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Existed bool   `json:"already_existed"`
}

type modifyIn struct {
	MessageIDs []string `json:"message_ids,omitempty"`
	ThreadIDs  []string `json:"thread_ids,omitempty" jsonschema:"every message of these threads is changed"`
	Add        []string `json:"add,omitempty" jsonschema:"label names or ids to add"`
	Remove     []string `json:"remove,omitempty" jsonschema:"label names or ids to remove; INBOX archives, UNREAD marks read"`
}

type modifyOut struct {
	OpID     string `json:"op_id"`
	Messages int    `json:"messages"`
}

// opRecord is one line of ops.jsonl, written before the change is sent.
// Undo needs, for each label touched, which messages already had it:
// modify_labels stores every message's full label list (Before), while
// bulk_modify stores only the per-label sets (Had) because fetching
// thousands of messages one by one would burn the API quota.
type opRecord struct {
	OpID    string              `json:"op_id"`
	Time    time.Time           `json:"time"`
	Tool    string              `json:"tool"`
	Profile string              `json:"profile"`
	Query   string              `json:"query,omitempty"`
	Add     []string            `json:"add,omitempty"`
	Remove  []string            `json:"remove,omitempty"`
	IDs     []string            `json:"ids"`
	Before  map[string][]string `json:"before,omitempty"`
	Had     map[string][]string `json:"had,omitempty"`
	UndoOf  string              `json:"undo_of,omitempty"`
}

func opsPath() string {
	return filepath.Join(filepath.Dir(auditPath()), "ops.jsonl")
}

func newOpID() string {
	b := make([]byte, 6)
	rand.Read(b)
	return "op_" + time.Now().UTC().Format("20060102T150405") + "_" + hex.EncodeToString(b)
}

func appendOp(rec opRecord) error {
	p := opsPath()
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(p, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	b, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	_, err = f.Write(append(b, '\n'))
	return err
}

func registerLabelTools(s *mcp.Server, mb *mailbox) {
	f := false
	mcp.AddTool(s, &mcp.Tool{
		Name:        "create_label",
		Description: "Create a Gmail label (nested with /). Returns the existing one if the name is taken.",
		Annotations: &mcp.ToolAnnotations{Title: "Create label", IdempotentHint: true, DestructiveHint: &f, OpenWorldHint: &f},
	}, mb.createLabel)
	mcp.AddTool(s, &mcp.Tool{
		Name: "modify_labels",
		Description: fmt.Sprintf("Add or remove labels on up to %d messages. Remove INBOX to archive, UNREAD to mark read. "+
			"TRASH and SPAM cannot be used. Every change is logged with an op_id for undo. For larger sets use bulk_modify.", maxDirectModify),
		Annotations: &mcp.ToolAnnotations{Title: "Modify labels", IdempotentHint: true, DestructiveHint: &f, OpenWorldHint: &f},
	}, mb.modifyLabels)
}

func (mb *mailbox) createLabel(ctx context.Context, _ *mcp.CallToolRequest, in createLabelIn) (*mcp.CallToolResult, createLabelOut, error) {
	name := strings.TrimSpace(in.Name)
	if name == "" {
		return nil, createLabelOut{}, errors.New("name is empty")
	}
	if forbiddenLabels[strings.ToUpper(name)] || strings.EqualFold(name, "INBOX") || strings.EqualFold(name, "UNREAD") {
		return nil, createLabelOut{}, fmt.Errorf("%q is a system label name", name)
	}
	if mb.profile != nil && labelDenied(mb.profile, name) {
		return nil, createLabelOut{}, fmt.Errorf("label %q is withheld by the active profile", name)
	}
	names, err := mb.labelNames(ctx, true)
	if err != nil {
		return nil, createLabelOut{}, err
	}
	for id, n := range names {
		if strings.EqualFold(n, name) {
			return nil, createLabelOut{ID: id, Name: n, Existed: true}, nil
		}
	}
	l, err := mb.svc.Users.Labels.Create("me", &gmail.Label{
		Name: name, LabelListVisibility: "labelShow", MessageListVisibility: "show",
	}).Context(ctx).Do()
	if err != nil {
		return nil, createLabelOut{}, err
	}
	auditf("create_label id=%s name=%q", l.Id, l.Name)
	mb.labelNames(ctx, true)
	return nil, createLabelOut{ID: l.Id, Name: l.Name}, nil
}

// resolveLabels maps names or ids to ids and rejects forbidden labels.
func (mb *mailbox) resolveLabels(ctx context.Context, in []string) ([]string, error) {
	if len(in) == 0 {
		return nil, nil
	}
	names, err := mb.labelNames(ctx, false)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, want := range in {
		id := ""
		if _, ok := names[want]; ok {
			id = want
		} else {
			for lid, n := range names {
				if strings.EqualFold(n, want) {
					id = lid
					break
				}
			}
		}
		if id == "" {
			return nil, fmt.Errorf("label %q not found (create it first)", want)
		}
		if forbiddenLabels[id] {
			return nil, fmt.Errorf("label %s cannot be changed by l0-mail", id)
		}
		if mb.profile != nil && labelDenied(mb.profile, names[id]) {
			return nil, fmt.Errorf("label %q is withheld by the active profile", want)
		}
		out = append(out, id)
	}
	return out, nil
}

func (mb *mailbox) modifyLabels(ctx context.Context, _ *mcp.CallToolRequest, in modifyIn) (*mcp.CallToolResult, modifyOut, error) {
	add, err := mb.resolveLabels(ctx, in.Add)
	if err != nil {
		return nil, modifyOut{}, err
	}
	remove, err := mb.resolveLabels(ctx, in.Remove)
	if err != nil {
		return nil, modifyOut{}, err
	}
	if len(add) == 0 && len(remove) == 0 {
		return nil, modifyOut{}, errors.New("nothing to add or remove")
	}
	ids := append([]string{}, in.MessageIDs...)
	for _, tid := range in.ThreadIDs {
		th, err := mb.svc.Users.Threads.Get("me", tid).Format("minimal").Context(ctx).Do()
		if err != nil {
			return nil, modifyOut{}, err
		}
		for _, m := range th.Messages {
			ids = append(ids, m.Id)
		}
	}
	ids = dedupe(ids)
	if len(ids) == 0 {
		return nil, modifyOut{}, errors.New("no message_ids or thread_ids given")
	}
	if len(ids) > maxDirectModify {
		return nil, modifyOut{}, fmt.Errorf("%d messages exceed the direct limit of %d: use bulk_modify", len(ids), maxDirectModify)
	}
	return mb.applyModify(ctx, "modify_labels", ids, add, remove)
}

// applyModify records the before state, then applies one batchModify.
// Under a restricted profile any withheld message aborts the whole call.
func (mb *mailbox) applyModify(ctx context.Context, tool string, ids, add, remove []string) (*mcp.CallToolResult, modifyOut, error) {
	names, err := mb.labelNames(ctx, false)
	if err != nil {
		return nil, modifyOut{}, err
	}
	before := make(map[string][]string, len(ids))
	for _, id := range ids {
		call := mb.svc.Users.Messages.Get("me", id).Format("minimal").Context(ctx)
		if mb.profile != nil {
			call = call.Format("full") // see mailbox.fetch
		}
		m, err := call.Do()
		if err != nil {
			return nil, modifyOut{}, err
		}
		if withheld(mb.profile, m, names) {
			return nil, modifyOut{}, fmt.Errorf("message %s: %w", id, errWithheld)
		}
		before[id] = m.LabelIds
	}
	rec := opRecord{Tool: tool, Add: add, Remove: remove, IDs: ids, Before: before}
	if err := mb.commitOp(ctx, &rec, []labelChange{{ids: ids, add: add, remove: remove}}); err != nil {
		return nil, modifyOut{}, err
	}
	return nil, modifyOut{OpID: rec.OpID, Messages: len(ids)}, nil
}

type labelChange struct {
	ids         []string
	add, remove []string
}

// batchModify accepts at most 1000 ids per call.
const batchLimit = 1000

// commitOp logs rec, then sends the changes. Logging first means undo
// still has the before state if the process dies after Gmail applied it.
func (mb *mailbox) commitOp(ctx context.Context, rec *opRecord, changes []labelChange) error {
	rec.OpID = newOpID()
	rec.Time = time.Now().UTC()
	rec.Profile = mb.profileName
	if err := appendOp(*rec); err != nil {
		return fmt.Errorf("ops log: %w", err)
	}
	for _, c := range changes {
		for start := 0; start < len(c.ids); start += batchLimit {
			end := min(start+batchLimit, len(c.ids))
			err := mb.svc.Users.Messages.BatchModify("me", &gmail.BatchModifyMessagesRequest{
				Ids: c.ids[start:end], AddLabelIds: c.add, RemoveLabelIds: c.remove,
			}).Context(ctx).Do()
			if err != nil {
				auditf("%s op=%s FAILED after %d ids: %v", rec.Tool, rec.OpID, start, err)
				return fmt.Errorf("op %s partially applied (%d of %d messages in this step): %w; undo it with undo(op_id)", rec.OpID, start, len(c.ids), err)
			}
		}
	}
	auditf("%s op=%s messages=%d add=%v remove=%v undo_of=%s", rec.Tool, rec.OpID, len(rec.IDs), rec.Add, rec.Remove, rec.UndoOf)
	return nil
}

func dedupe(in []string) []string {
	seen := make(map[string]bool, len(in))
	var out []string
	for _, s := range in {
		if s != "" && !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}
