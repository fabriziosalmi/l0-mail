package main

import (
	"context"
	"strings"
	"testing"
)

func TestCreateFilterPreviewThenCreate(t *testing.T) {
	mb, f := newFakeMailbox(t, nil)
	ctx := context.Background()
	in := filterIn{From: "notifications@github.com", Subject: "Run failed", AddLabels: []string{"Fatture"}, RemoveLabels: []string{"INBOX"}}
	_, pv, err := mb.createFilter(ctx, nil, in)
	if err != nil {
		t.Fatal(err)
	}
	if !pv.Preview || pv.ConfirmToken == "" || pv.EquivalentQuery != "from:(notifications@github.com) subject:(Run failed)" || len(f.filters) != 0 {
		t.Fatalf("preview %+v filters=%d", pv, len(f.filters))
	}
	if pv.ExistingMatches == nil {
		t.Error("preview has no existing_matches")
	}
	// A different filter cannot use this token.
	other := in
	other.RemoveLabels = []string{"INBOX", "UNREAD"}
	other.ConfirmToken = pv.ConfirmToken
	if _, _, err := mb.createFilter(ctx, nil, other); err == nil {
		t.Error("token accepted for a different filter")
	}
	// The token was consumed by the refused attempt: preview again.
	_, pv, _ = mb.createFilter(ctx, nil, in)
	in.ConfirmToken = pv.ConfirmToken
	_, out, err := mb.createFilter(ctx, nil, in)
	if err != nil || out.FilterID == "" || len(f.filters) != 1 {
		t.Fatalf("create %+v err=%v filters=%d", out, err, len(f.filters))
	}
	// The create call does not count: a 0 there read as "matches nothing".
	if out.ExistingMatches != nil {
		t.Errorf("create reports existing_matches=%d", *out.ExistingMatches)
	}
	got := f.filters[0]
	if got.Action.Forward != "" || strings.Join(got.Action.AddLabelIds, ",") != "Label_1" || strings.Join(got.Action.RemoveLabelIds, ",") != "INBOX" {
		t.Errorf("created %+v", got.Action)
	}
	if _, _, err := mb.createFilter(ctx, nil, in); err == nil {
		t.Error("token reused")
	}
	_, list, err := mb.listFilters(ctx, nil, struct{}{})
	if err != nil || len(list.Filters) != 1 {
		t.Errorf("list %+v %v", list, err)
	}
}

func TestCreateFilterRefusals(t *testing.T) {
	mb, f := newFakeMailbox(t, nil)
	ctx := context.Background()
	for _, in := range []filterIn{
		{AddLabels: []string{"Fatture"}},                    // no criteria
		{From: "a@b.c"},                                     // no action
		{From: "a@b.c", AddLabels: []string{"TRASH"}},       // trash
		{From: "a@b.c", AddLabels: []string{"SPAM"}},        // spam
		{From: "a@b.c", AddLabels: []string{"nonexistent"}}, // unknown label
	} {
		if _, _, err := mb.createFilter(ctx, nil, in); err == nil {
			t.Errorf("%+v accepted", in)
		}
	}
	restricted, _ := newFakeMailbox(t, &Profile{DenyTerms: []string{"x"}})
	if _, _, err := restricted.createFilter(ctx, nil, filterIn{From: "a@b.c", AddLabels: []string{"Fatture"}}); err == nil {
		t.Error("restricted profile created a filter")
	}
	if _, _, err := restricted.listFilters(ctx, nil, struct{}{}); err == nil {
		t.Error("restricted profile listed filters")
	}
	if len(f.filters) != 0 {
		t.Errorf("refused calls created %d filters", len(f.filters))
	}
}
