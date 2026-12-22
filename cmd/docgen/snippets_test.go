package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Each refused document is reported at its first line on the page, and a syntax error at its own
// line. That also holds after an included section of several lines.
//
// These are not reported: valid documents, objects of another API, fragments, lists, documents that
// include a valid section of a file, and everything under superpowers. A cluster file's guard is
// skipped.
func TestCheckYAML(t *testing.T) {
	err := checkYAML("testdata/snippets/docs", "testdata/snippets/schemas")
	if err == nil {
		t.Fatal("checkYAML found no refused document")
	}
	// A problem with several causes lists them on indented lines.
	var got []string
	for _, line := range strings.Split(err.Error(), "\n")[1:] {
		if !strings.HasPrefix(line, " ") {
			got = append(got, line)
		}
	}
	want := []struct{ prefix, contains string }{
		{"testdata/snippets/docs/page.md:16: ", `Node "w2"`},
		{"testdata/snippets/docs/page.md:26: ", `does not accept kind "Manifest" of apiVersion "storage.chalkos.dev/v1alpha1"`},
		{"testdata/snippets/docs/page.md:47: ", `Rack "rack"`},
		{"testdata/snippets/docs/page.md:56: ", "document 1"},
		{"testdata/snippets/docs/page.md:86: ", `Node "w5"`},
		{"testdata/snippets/docs/page.md:94: ", "document 1"},
		{"testdata/snippets/docs/page.md:125: ", `Node "w7"`},
		{"testdata/snippets/docs/page.md:142: ", `Node "w9"`},
		{"testdata/snippets/docs/page.md:155: ", "document 2"},
		{"testdata/snippets/docs/page.md:163: ", `Node "w11"`},
	}
	if len(got) != len(want) {
		t.Fatalf("problems:\n%s\nwant %d", strings.Join(got, "\n"), len(want))
	}
	for i, w := range want {
		if !strings.HasPrefix(got[i], w.prefix) || !strings.Contains(got[i], w.contains) {
			t.Errorf("problem %d: %q, want it to start with %q and contain %q", i, got[i], w.prefix, w.contains)
		}
	}
}

// A block whose title is a .nix file is written as a whole file and another block as a fragment.
// The file name has the page's path and the block's first line. Blocks under superpowers and blocks
// that only include a section of a file are not written.
func TestWriteNix(t *testing.T) {
	out := t.TempDir()
	if err := writeNix("testdata/snippets/docs", out); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(out)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	want := "testdata_snippets_docs_page.md_62.nix"
	if got := strings.Join(names, " "); got != want+" testdata_snippets_docs_page.md_68.fragment.nix" {
		t.Fatalf("written: %s", got)
	}
	data, err := os.ReadFile(filepath.Join(out, want))
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "{\n  outputs = _: { };\n}\n" {
		t.Errorf("content %q", data)
	}
}
