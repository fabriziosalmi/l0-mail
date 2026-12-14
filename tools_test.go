package main

import (
	"context"
	"sort"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"google.golang.org/api/gmail/v1"
)

// The exposed tool surface is part of the safety contract: adding a tool
// must be a deliberate change to this list.
func TestToolSurface(t *testing.T) {
	ctx := context.Background()
	s := mcp.NewServer(&mcp.Implementation{Name: "l0-mail", Version: "test"}, nil)
	registerTools(s, &mailbox{})
	st, ct := mcp.NewInMemoryTransports()
	if _, err := s.Connect(ctx, st, nil); err != nil {
		t.Fatal(err)
	}
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "t"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	res, err := cs.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tool := range res.Tools {
		names = append(names, tool.Name)
		// "filter" left this list in v0.3: filters
		// may label, archive and mark read; the guard refuses forward and
		// trash actions in the request body.
		for _, bad := range []string{"send", "delete", "trash", "forward", "setting", "remove_filter"} {
			if strings.Contains(strings.ToLower(tool.Name), bad) {
				t.Errorf("tool %q must not exist", tool.Name)
			}
		}
	}
	sort.Strings(names)
	want := "bulk_modify,clusters,count_messages,create_draft,create_filter,create_label,download_attachments,get_draft,get_message,get_thread,inbox_stats,list_drafts,list_filters,list_labels,modify_cluster,modify_labels,search_threads,sync_index,undo,update_draft"
	if got := strings.Join(names, ","); got != want {
		t.Errorf("tool surface changed:\n got  %s\n want %s", got, want)
	}
}

// Calling tools through the MCP protocol runs the SDK's output schema
// validation, which direct method calls in other tests skip. Every
// registered tool must have a call here.
func TestToolsThroughProtocol(t *testing.T) {
	ctx := context.Background()
	mb, f := newFullMailbox(t, nil)
	f.filters = append(f.filters,
		&gmail.Filter{Id: "ANe1", Criteria: &gmail.FilterCriteria{From: "a@b.example"}, Action: &gmail.FilterAction{AddLabelIds: []string{"Label_1"}}},
		&gmail.Filter{Id: "ANe2", Criteria: &gmail.FilterCriteria{From: "no-action@b.example"}}, // Gmail can return a filter without an action
	)
	f.msgs["a1"] = textMsg("a1", "b1", "v@vendor.example", "Invoice", "hello", "hello")
	f.msgs["a1"].Payload.Parts = []*gmail.MessagePart{{Filename: "i.pdf", MimeType: "application/pdf", Body: b64("x")}}
	mb.roots = map[string]string{"spese": t.TempDir()}
	cs := connect(t, mb)
	called := map[string]bool{}
	call := func(name string, args map[string]any) map[string]any {
		t.Helper()
		called[name] = true
		res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
		if err != nil {
			t.Fatalf("%s: protocol error: %v", name, err)
		}
		if res.IsError {
			t.Fatalf("%s: tool error: %s", name, res.Content[0].(*mcp.TextContent).Text)
		}
		out, _ := res.StructuredContent.(map[string]any)
		return out
	}
	// The preview, then the same call with its token.
	confirm := func(name string, args map[string]any) {
		t.Helper()
		token, _ := call(name, args)["confirm_token"].(string)
		if token == "" {
			t.Fatalf("%s: the preview gave no token", name)
		}
		args["confirm_token"] = token
		call(name, args)
	}
	none := map[string]any{}
	call("list_filters", none)
	call("list_labels", none)
	call("count_messages", map[string]any{"queries": []string{"x"}})
	call("search_threads", map[string]any{"query": "x"})
	call("get_thread", map[string]any{"id": "b1"})
	call("get_message", map[string]any{"id": "a1", "include_headers": true})
	call("download_attachments", map[string]any{"message_id": "a1", "dest_dir": "x"})
	call("create_label", map[string]any{"name": "Invoices"})
	call("create_label", map[string]any{"name": "New"})
	op := call("modify_labels", map[string]any{"message_ids": []string{"a1"}, "add": []string{"Invoices"}})
	call("undo", map[string]any{"op_id": op["op_id"]})
	confirm("bulk_modify", map[string]any{"query": "x", "add": []string{"Invoices"}})
	confirm("create_filter", map[string]any{"from": "a@b.example", "add_labels": []string{"Invoices"}})
	call("sync_index", none)
	call("inbox_stats", none)
	call("clusters", map[string]any{"by": "sender", "min_count": 1})
	confirm("modify_cluster", map[string]any{"by": "sender", "key": "v@vendor.example", "remove": []string{"INBOX"}})
	d := call("create_draft", map[string]any{"to": "a@b.example", "subject": "s", "body": "b"})
	call("update_draft", map[string]any{"draft_id": d["draft_id"], "body": "c"})
	call("get_draft", map[string]any{"draft_id": d["draft_id"]})
	call("list_drafts", none)

	res, err := cs.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range res.Tools {
		if !called[tool.Name] {
			t.Errorf("%s is registered but not called here", tool.Name)
		}
	}
}
