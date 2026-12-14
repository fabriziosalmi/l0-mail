package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"google.golang.org/api/gmail/v1"
)

func TestSafeFilename(t *testing.T) {
	cases := map[string]string{
		"Invoice 000000000102.pdf": "Invoice 000000000102.pdf",
		"../../etc/passwd":         "passwd",
		`..\..\win.pdf`:            "win.pdf",
		".hidden.pdf":              "hidden.pdf",
		"fattura:n°1?.pdf":         "fattura_n_1_.pdf",
		"":                         "attachment",
	}
	for in, want := range cases {
		if got := safeFilename(in); got != want {
			t.Errorf("safeFilename(%q)=%q want %q", in, got, want)
		}
	}
}

func TestResolveDestStaysInRoot(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"../x", "a/../../x", "/tmp", "link", "link/sub"} {
		if _, err := resolveDest(root, bad); err == nil {
			t.Errorf("resolveDest(%q) should fail", bad)
		}
	}
	got, err := resolveDest(root, "hosting")
	if err != nil {
		t.Fatal(err)
	}
	realRoot, _ := filepath.EvalSymlinks(root)
	if !strings.HasPrefix(got, realRoot) {
		t.Errorf("got %s outside %s", got, realRoot)
	}
	if _, err := resolveDest("", "x"); err == nil {
		t.Error("empty root must disable downloads")
	}
}

func TestWriteUniqueNeverOverwrites(t *testing.T) {
	dir := t.TempDir()
	p1, _, existed, err := writeUnique(dir, "a.pdf", []byte("one"))
	if err != nil || existed {
		t.Fatal(err, existed)
	}
	p2, _, existed, _ := writeUnique(dir, "a.pdf", []byte("one"))
	if p2 != p1 || !existed {
		t.Errorf("same content should be reported as existing: %s %v", p2, existed)
	}
	p3, _, existed, _ := writeUnique(dir, "a.pdf", []byte("two"))
	if p3 == p1 || existed || filepath.Base(p3) != "a (1).pdf" {
		t.Errorf("different content should get a new name, got %s", p3)
	}
	if b, _ := os.ReadFile(p1); string(b) != "one" {
		t.Error("original file was modified")
	}
}

func TestInvoiceMimes(t *testing.T) {
	cases := []struct {
		file, declared string
		want           bool
	}{
		{"fattura.pdf", "application/octet-stream", true},
		{"ABCDE0000000001.xml", "text/xml", true},
		{"IT01234567890_abc.xml.p7m", "application/octet-stream", true},
		{"embed0", "image/png", false},
		{"logo.png", "image/png", false},
	}
	for _, c := range cases {
		if got := mimeWanted(nil, effectiveMime(c.file, c.declared)); got != c.want {
			t.Errorf("%s (%s): wanted=%v want %v", c.file, c.declared, got, c.want)
		}
	}
}

// Rule: the old download_root is still read and becomes the root "spese";
// every root needs a lowercase name and an absolute path.
func TestDownloadRootsConfig(t *testing.T) {
	legacy := &Config{DownloadRoot: "/Users/x/SPESE/"}
	roots, err := legacy.downloadRoots()
	if err != nil || len(roots) != 1 || roots["spese"] != "/Users/x/SPESE" {
		t.Fatalf("legacy download_root should become spese, got %v %v", roots, err)
	}
	both := &Config{DownloadRoot: "/a", DownloadRoots: map[string]string{"spese": "/a", "lavoro": "/b"}}
	if roots, err := both.downloadRoots(); err != nil || roots["spese"] != "/a" || roots["lavoro"] != "/b" {
		t.Errorf("same spese in both keys should merge, got %v %v", roots, err)
	}
	bad := map[string]*Config{
		"spese disagrees": {DownloadRoot: "/a", DownloadRoots: map[string]string{"spese": "/other"}},
		"relative path":   {DownloadRoots: map[string]string{"lavoro": "Downloads/l0-mail"}},
		"uppercase name":  {DownloadRoots: map[string]string{"Lavoro": "/b"}},
		"name with slash": {DownloadRoots: map[string]string{"a/b": "/b"}},
	}
	for what, c := range bad {
		if _, err := c.downloadRoots(); err == nil {
			t.Errorf("%s: config should be refused", what)
		}
	}
	if roots, err := (&Config{}).downloadRoots(); err != nil || len(roots) != 0 {
		t.Errorf("no roots configured should mean none, got %v %v", roots, err)
	}
}

// Rule: without root, only invoice types may go, and they go to spese.
// Anything else (including "*") must name its root.
func TestChooseRootDefaultOnlyForInvoices(t *testing.T) {
	roots := map[string]string{"spese": "/s", "lavoro": "/l"}
	for _, mimes := range [][]string{nil, {"application/pdf"}, {"APPLICATION/XML", "application/pkcs7-mime"}} {
		name, path, err := chooseRoot(roots, "", mimes)
		if err != nil || name != "spese" || path != "/s" {
			t.Errorf("%v without root: got %s %s %v, want spese", mimes, name, path, err)
		}
	}
	for _, mimes := range [][]string{{"*"}, {"text/csv"}, {"application/pdf", "text/csv"}} {
		_, _, err := chooseRoot(roots, "", mimes)
		if err == nil || !strings.Contains(err.Error(), "root is required") || !strings.Contains(err.Error(), "lavoro, spese") {
			t.Errorf("%v without root must fail and list the roots, got %v", mimes, err)
		}
	}
	if name, path, err := chooseRoot(roots, "lavoro", []string{"*"}); err != nil || name != "lavoro" || path != "/l" {
		t.Errorf("explicit root: got %s %s %v", name, path, err)
	}
	if name, _, err := chooseRoot(roots, "lavoro", nil); err != nil || name != "lavoro" {
		t.Errorf("explicit root with invoice types: got %s %v", name, err)
	}
	if _, _, err := chooseRoot(roots, "nope", nil); err == nil {
		t.Error("unknown root must fail")
	}
	if _, _, err := chooseRoot(map[string]string{"lavoro": "/l"}, "", nil); err == nil {
		t.Error("invoices without a spese root must fail")
	}
	if _, _, err := chooseRoot(nil, "", nil); err == nil {
		t.Error("no roots must disable downloads")
	}
}

// Rule: the protections hold for every configured root, not just spese.
func TestResolveDestStaysInEveryRoot(t *testing.T) {
	outside := t.TempDir()
	c := &Config{DownloadRoots: map[string]string{"spese": t.TempDir(), "lavoro": t.TempDir()}}
	roots, err := c.downloadRoots()
	if err != nil {
		t.Fatal(err)
	}
	for name, root := range roots {
		if err := os.Symlink(outside, filepath.Join(root, "link")); err != nil {
			t.Fatal(err)
		}
		for _, bad := range []string{"../x", "a/../../x", "/tmp", "link", "link/sub"} {
			if _, err := resolveDest(root, bad); err == nil {
				t.Errorf("%s: resolveDest(%q) should fail", name, bad)
			}
		}
	}
	if entries, _ := os.ReadDir(outside); len(entries) != 0 {
		t.Errorf("something was created outside the roots: %v", entries)
	}
}

// Rule: the tool answers with the root used and the absolute directory, and
// routes the file there. Runs through MCP so the output schema is checked.
func TestDownloadThroughProtocolReportsRoot(t *testing.T) {
	ctx := context.Background()
	mb, f := newFakeMailbox(t, nil)
	spese, lavoro := t.TempDir(), t.TempDir()
	mb.roots = map[string]string{"spese": spese, "lavoro": lavoro}
	csv := base64.URLEncoding.EncodeToString([]byte("a,b\n"))
	f.parts = map[string][]*gmail.MessagePart{"aa1": {
		{Filename: "table.csv", MimeType: "text/csv", Body: &gmail.MessagePartBody{Data: csv}},
	}}
	s := mcp.NewServer(&mcp.Implementation{Name: "l0-mail", Version: "test"}, nil)
	registerTools(s, mb)
	st, ct := mcp.NewInMemoryTransports()
	if _, err := s.Connect(ctx, st, nil); err != nil {
		t.Fatal(err)
	}
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "t"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	call := func(args map[string]any) *mcp.CallToolResult {
		res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "download_attachments", Arguments: args})
		if err != nil {
			t.Fatalf("protocol error: %v", err)
		}
		return res
	}

	// A CSV with "*" and no root is refused, nothing is written.
	if res := call(map[string]any{"message_id": "aa1", "dest_dir": "clientco", "mime_types": []string{"*"}}); !res.IsError {
		t.Error("mime_types * without root must be an error")
	}
	if entries, _ := os.ReadDir(spese); len(entries) != 0 {
		t.Errorf("spese must stay empty, has %v", entries)
	}
	// Escaping a non-default root is refused too.
	if res := call(map[string]any{"message_id": "aa1", "root": "lavoro", "dest_dir": "../x", "mime_types": []string{"*"}}); !res.IsError {
		t.Error("dest_dir ../x under lavoro must be an error")
	}

	res := call(map[string]any{"message_id": "aa1", "root": "lavoro", "dest_dir": "clientco", "mime_types": []string{"*"}})
	if res.IsError {
		t.Fatalf("tool error: %+v", res.Content)
	}
	b, _ := json.Marshal(res.StructuredContent)
	var out downloadOut
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	realLavoro, _ := filepath.EvalSymlinks(lavoro)
	wantDir := filepath.Join(realLavoro, "clientco")
	if out.Root != "lavoro" || out.Dir != wantDir || !filepath.IsAbs(out.Dir) {
		t.Errorf("got root=%q dir=%q, want lavoro %s", out.Root, out.Dir, wantDir)
	}
	if len(out.Files) != 1 || out.Files[0].Path != filepath.Join(wantDir, "table.csv") {
		t.Fatalf("files: %+v", out.Files)
	}
	if data, err := os.ReadFile(out.Files[0].Path); err != nil || string(data) != "a,b\n" {
		t.Errorf("file content: %q %v", data, err)
	}
}

// The sender chooses the file name: no name may stop the server, and a file
// accepted as an invoice must not be saved as a script.
func TestDownloadHostileNames(t *testing.T) {
	ctx := context.Background()
	mb, f := newFullMailbox(t, nil)
	mb.roots = map[string]string{"spese": t.TempDir()}
	m := textMsg("a1", "b1", "v@vendor.example", "invoice", "", "b")
	names := []string{"invoice." + strings.Repeat("a", 160), strings.Repeat("e", 300) + ".pdf", "invoice.pdf.command",
		strings.Repeat(string(rune(0xE8)), 200), "...", "a\nb.pdf", "../../x.pdf"}
	for i, n := range names {
		m.Payload.Parts = append(m.Payload.Parts, &gmail.MessagePart{Filename: n, MimeType: "application/pdf", Body: b64(strings.Repeat("x", i+1))})
	}
	f.msgs["a1"] = m
	_, out, err := mb.downloadAttachments(ctx, nil, downloadIn{MessageID: "a1", DestDir: "x"})
	if err != nil || len(out.Files) != len(names) {
		t.Fatalf("%+v %v", out, err)
	}
	for i, s := range out.Files {
		base := filepath.Base(s.Path)
		if filepath.Dir(s.Path) != out.Dir || filepath.Ext(base) != ".pdf" || len(base) > maxName+4 {
			t.Errorf("%.30q saved as %q", names[i], s.Path)
		}
		if st, err := os.Stat(s.Path); err != nil || st.Mode().Perm() != 0o600 {
			t.Errorf("%s: %v %v", base, st.Mode(), err)
		}
	}
}

func TestSafeFilenameLongExtension(t *testing.T) {
	if got := safeFilename("x." + strings.Repeat("a", 400)); len(got) != maxName {
		t.Errorf("%d characters", len(got))
	}
}

func TestSafeFilenameKeepsLetters(t *testing.T) {
	accent, japanese := "Citt"+string(rune(0xE0)), string([]rune{0x8ACB, 0x6C42, 0x66F8})
	for in, want := range map[string]string{
		accent + ".pdf":                  accent + ".pdf",
		"Citta" + string(rune(0x300)):    accent,
		japanese + ".pdf":                japanese + ".pdf",
		"invoice.pdf ":                   "invoice.pdf",
		"a" + string(rune(0x202E)) + "b": "a_b",
		strings.Repeat(japanese, 60):     strings.Repeat(japanese, 16) + string([]rune(japanese)[:2]),
	} {
		if got := safeFilename(in); got != want {
			t.Errorf("%+q -> %+q, want %+q", in, got, want)
		}
	}
}
