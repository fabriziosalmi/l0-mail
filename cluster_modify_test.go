package main

import (
	"context"
	"strings"
	"testing"

	"google.golang.org/api/gmail/v1"
)

func TestModifyClusterExactSetAndUndo(t *testing.T) {
	ctx := context.Background()
	mb, f := newIndexMailbox(t, "full", nil)
	in := modifyClusterIn{clusterScope: clusterScope{By: "sender", Label: "INBOX"}, Key: "notifications@github.com", Add: []string{"pulizia/github"}, Remove: []string{"INBOX"}}

	if _, _, err := mb.modifyCluster(ctx, nil, in); err == nil || !strings.Contains(err.Error(), "first sync is incomplete") {
		t.Fatalf("before any sync: err=%v", err)
	}
	ix, _ := mb.index()
	if _, err := runSync(ctx, mb, ix, 24, 0, 0, nil); err != nil {
		t.Fatal(err)
	}

	_, prev, err := mb.modifyCluster(ctx, nil, in)
	if err != nil {
		t.Fatal(err)
	}
	if !prev.Preview || prev.Count != 2 || len(prev.Samples) != 2 || prev.ConfirmToken == "" || prev.Samples[0].From != "GitHub <notifications@github.com>" {
		t.Fatalf("preview %+v", prev)
	}

	// A new GitHub mail arrives between preview and apply.
	f.msgs["b9"] = idxMsg("b9", 0, []string{"INBOX", "UNREAD"}, "GitHub <notifications@github.com>", "[me/l0-mail] Run failed: CI - main (0aa0aa0)")
	f.historyID = 1100
	f.history = []*gmail.History{{MessagesAdded: []*gmail.HistoryMessageAdded{{Message: &gmail.Message{Id: "b9"}}}}}
	in.ConfirmToken = prev.ConfirmToken
	if _, _, err := mb.modifyCluster(ctx, nil, in); err == nil || !strings.Contains(err.Error(), "differs from the preview") {
		t.Fatalf("changed set applied: err=%v", err)
	}
	if len(f.batches) != 0 {
		t.Fatal("batchModify ran on a changed set")
	}
	f.history = nil

	in.ConfirmToken = ""
	_, prev, err = mb.modifyCluster(ctx, nil, in)
	if err != nil || prev.Count != 3 {
		t.Fatalf("second preview %+v err=%v", prev, err)
	}
	in.ConfirmToken = prev.ConfirmToken
	_, done, err := mb.modifyCluster(ctx, nil, in)
	if err != nil || done.OpID == "" || done.Count != 3 {
		t.Fatalf("apply %+v err=%v", done, err)
	}
	if len(f.batches) != 1 || strings.Join(f.batches[0].Ids, ",") != "a1,a2,b9" ||
		strings.Join(f.batches[0].AddLabelIds, ",") != "Label_7" || strings.Join(f.batches[0].RemoveLabelIds, ",") != "INBOX" {
		t.Fatalf("batch %+v", f.batches)
	}
	if _, _, err := mb.modifyCluster(ctx, nil, in); err == nil {
		t.Error("token reused")
	}

	_, u, err := mb.undo(ctx, nil, undoIn{OpID: done.OpID})
	if err != nil || u.Messages != 6 {
		t.Fatalf("undo %+v err=%v", u, err)
	}
	var restored, unlabelled string
	for _, b := range f.batches[1:] {
		if strings.Join(b.AddLabelIds, ",") == "INBOX" {
			restored = strings.Join(b.Ids, ",")
		}
		if strings.Join(b.RemoveLabelIds, ",") == "Label_7" {
			unlabelled = strings.Join(b.Ids, ",")
		}
	}
	if restored != "a1,a2,b9" || unlabelled != "a1,a2,b9" {
		t.Errorf("undo restored=%q unlabelled=%q", restored, unlabelled)
	}
}

func TestModifyClusterBySubjectTemplate(t *testing.T) {
	ctx := context.Background()
	mb, f := newIndexMailbox(t, "full", nil)
	ix, _ := mb.index()
	if _, err := runSync(ctx, mb, ix, 24, 0, 0, nil); err != nil {
		t.Fatal(err)
	}
	in := modifyClusterIn{clusterScope: clusterScope{By: "subject", UnreadOnly: true}, Key: "[me/l0-mail] run failed: ci - main (#)", Remove: []string{"UNREAD"}}
	_, prev, err := mb.modifyCluster(ctx, nil, in)
	if err != nil || prev.Count != 2 {
		t.Fatalf("%+v err=%v", prev, err)
	}
	in.ConfirmToken = prev.ConfirmToken
	if _, _, err := mb.modifyCluster(ctx, nil, in); err != nil {
		t.Fatal(err)
	}
	if strings.Join(f.batches[0].Ids, ",") != "a1,a2" {
		t.Errorf("batch %+v", f.batches[0])
	}
	if _, _, err := mb.modifyCluster(ctx, nil, modifyClusterIn{clusterScope: clusterScope{By: "sender"}, Key: "x@y.z", Add: []string{"TRASH"}}); err == nil {
		t.Error("TRASH accepted")
	}
}
