package main

import (
	"context"
	"sort"
	"strings"
	"testing"
	"time"
)

func labelsOf(f *fakeGmail, id string) string {
	ls := append([]string{}, f.msgs[id]...)
	sort.Strings(ls)
	return strings.Join(ls, ",")
}

func TestBulkModifyPreviewApplyUndo(t *testing.T) {
	mb, f := newFakeMailbox(t, nil)
	ctx := context.Background()
	f.msgs["aa1"] = []string{"INBOX", "UNREAD", "Label_1"} // already labelled
	before := map[string]string{}
	for id := range f.msgs {
		before[id] = labelsOf(f, id)
	}

	_, prev, err := mb.bulkModify(ctx, nil, bulkIn{Query: "from:x", Add: []string{"Fatture"}, Remove: []string{"INBOX", "UNREAD"}})
	if err != nil {
		t.Fatal(err)
	}
	if !prev.Preview || prev.Count != 3 || prev.ConfirmToken == "" || len(prev.Samples) != 3 || len(f.batches) != 0 {
		t.Fatalf("preview %+v batches=%d", prev, len(f.batches))
	}
	_, done, err := mb.bulkModify(ctx, nil, bulkIn{Query: "from:x", Add: []string{"Fatture"}, Remove: []string{"INBOX", "UNREAD"}, ConfirmToken: prev.ConfirmToken})
	if err != nil {
		t.Fatal(err)
	}
	if done.Preview || done.OpID == "" || done.Count != 3 {
		t.Fatalf("apply %+v", done)
	}
	for id := range f.msgs {
		if l := labelsOf(f, id); l != "Label_1" {
			t.Errorf("%s after apply: %s", id, l)
		}
	}
	// Token is single use.
	if _, _, err := mb.bulkModify(ctx, nil, bulkIn{Query: "from:x", Add: []string{"Fatture"}, Remove: []string{"INBOX", "UNREAD"}, ConfirmToken: prev.ConfirmToken}); err == nil {
		t.Error("token reused")
	}

	_, u, err := mb.undo(ctx, nil, undoIn{OpID: done.OpID})
	if err != nil {
		t.Fatal(err)
	}
	if u.UndoOf != done.OpID {
		t.Errorf("undo %+v", u)
	}
	for id, want := range before {
		if got := labelsOf(f, id); got != want {
			t.Errorf("%s after undo: %s want %s", id, got, want)
		}
	}
	if _, _, err := mb.undo(ctx, nil, undoIn{OpID: done.OpID}); err == nil {
		t.Error("double undo must be refused")
	}
	if _, _, err := mb.undo(ctx, nil, undoIn{OpID: u.OpID}); err == nil {
		t.Error("undo of an undo must be refused")
	}
}

func TestBulkModifyTokenRefusals(t *testing.T) {
	mb, f := newFakeMailbox(t, nil)
	ctx := context.Background()
	req := bulkIn{Query: "from:x", Add: []string{"Fatture"}}

	// Set changed between preview and apply.
	_, prev, _ := mb.bulkModify(ctx, nil, req)
	f.msgs["cc1"] = []string{"INBOX"}
	r2 := req
	r2.ConfirmToken = prev.ConfirmToken
	if _, _, err := mb.bulkModify(ctx, nil, r2); err == nil || !strings.Contains(err.Error(), "differ") {
		t.Errorf("changed set: %v", err)
	}

	// Different change than previewed.
	_, prev, _ = mb.bulkModify(ctx, nil, req)
	r3 := bulkIn{Query: "from:x", Add: []string{"Fatture"}, Remove: []string{"INBOX"}, ConfirmToken: prev.ConfirmToken}
	if _, _, err := mb.bulkModify(ctx, nil, r3); err == nil {
		t.Error("different action accepted with old token")
	}

	// Expired.
	_, prev, _ = mb.bulkModify(ctx, nil, req)
	mb.pending[prev.ConfirmToken].expires = time.Now().Add(-time.Second)
	r4 := req
	r4.ConfirmToken = prev.ConfirmToken
	if _, _, err := mb.bulkModify(ctx, nil, r4); err == nil || !strings.Contains(err.Error(), "expired") {
		t.Errorf("expired: %v", err)
	}

	// Made-up token, empty query, forbidden label.
	r5 := req
	r5.ConfirmToken = "deadbeef"
	if _, _, err := mb.bulkModify(ctx, nil, r5); err == nil {
		t.Error("unknown token accepted")
	}
	if _, _, err := mb.bulkModify(ctx, nil, bulkIn{Query: " ", Add: []string{"Fatture"}}); err == nil {
		t.Error("empty query accepted")
	}
	if _, _, err := mb.bulkModify(ctx, nil, bulkIn{Query: "x", Add: []string{"TRASH"}}); err == nil {
		t.Error("TRASH accepted")
	}
	if len(f.batches) != 0 {
		t.Errorf("refused calls reached batchModify: %d", len(f.batches))
	}
}

func TestUndoModifyLabels(t *testing.T) {
	mb, f := newFakeMailbox(t, nil)
	ctx := context.Background()
	_, out, err := mb.modifyLabels(ctx, nil, modifyIn{MessageIDs: []string{"aa1", "aa2"}, Add: []string{"Fatture"}, Remove: []string{"UNREAD", "INBOX"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := mb.undo(ctx, nil, undoIn{OpID: out.OpID}); err != nil {
		t.Fatal(err)
	}
	if got := labelsOf(f, "aa1"); got != "INBOX,UNREAD" {
		t.Errorf("aa1 %s", got)
	}
	if got := labelsOf(f, "aa2"); got != "INBOX" {
		t.Errorf("aa2 %s", got)
	}
}

func TestUndoRefusesOtherProfile(t *testing.T) {
	mb, _ := newFakeMailbox(t, nil)
	ctx := context.Background()
	_, out, _ := mb.modifyLabels(ctx, nil, modifyIn{MessageIDs: []string{"aa1"}, Add: []string{"Fatture"}})
	mb.profileName = "restricted"
	if _, _, err := mb.undo(ctx, nil, undoIn{OpID: out.OpID}); err == nil {
		t.Error("undo across profiles must be refused")
	}
}

func TestUndoLegacyRecord(t *testing.T) {
	mb, f := newFakeMailbox(t, nil)
	mb.profileName = "full"
	f.msgs["aa1"] = []string{"INBOX", "Label_1"}
	f.msgs["aa2"] = []string{"INBOX", "Label_1"}
	// Shape of the records written by the first modify_labels release.
	if err := appendOp(opRecord{OpID: "op_legacy", Tool: "modify_labels", Add: []string{"Label_1"},
		Before: map[string][]string{"aa1": {"INBOX"}, "aa2": {"INBOX", "Label_1"}}}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := mb.undo(context.Background(), nil, undoIn{OpID: "op_legacy"}); err != nil {
		t.Fatal(err)
	}
	if got := labelsOf(f, "aa1"); got != "INBOX" {
		t.Errorf("aa1 %s", got)
	}
	if got := labelsOf(f, "aa2"); got != "INBOX,Label_1" {
		t.Errorf("aa2 had the label before and must keep it: %s", got)
	}
}

func TestCountMessages(t *testing.T) {
	mb, _ := newFakeMailbox(t, nil)
	_, out, err := mb.countMessages(context.Background(), nil, countIn{Queries: []string{"a", "b"}})
	if err != nil || len(out.Results) != 2 || out.Results[0].Count != 3 {
		t.Fatalf("%+v %v", out, err)
	}
	if _, _, err := mb.countMessages(context.Background(), nil, countIn{}); err == nil {
		t.Error("empty query list accepted")
	}
}

// in:inbox and in:inbox is:unread are answered from the INBOX totals, in one
// request, and only for the full profile. The fake list ignores the query
// and returns all 3 messages, so a paged count of the unread inbox says 3.
func TestCountInboxFromLabelTotals(t *testing.T) {
	mb, f := newFakeMailbox(t, nil)
	_, out, err := mb.countMessages(context.Background(), nil, countIn{Queries: []string{"in:inbox", "Is:Unread  IN:INBOX"}})
	if err != nil || out.Results[0].Count != 3 || out.Results[1].Count != 1 {
		t.Fatalf("%+v %v", out, err)
	}
	if got := strings.Join(f.requests, ","); strings.Contains(got, "/messages") || strings.Count(got, "/labels/INBOX") != 2 {
		t.Errorf("requests %s", got)
	}

	for _, q := range []string{"in:inbox from:x", "label:Fatture", "is:unread", "in:inbox -is:unread"} {
		if _, ok := inboxOnly(q); ok {
			t.Errorf("%q taken as an inbox-only count", q)
		}
	}

	mb, f = newFakeMailbox(t, clientProfile)
	if _, _, err := mb.countMessages(context.Background(), nil, countIn{Queries: []string{"in:inbox"}}); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(f.requests, ","); strings.Contains(got, "/labels/INBOX") || !strings.Contains(got, "/messages") {
		t.Errorf("restricted profile used the label totals: %s", got)
	}
}
