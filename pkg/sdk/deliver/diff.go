package deliver

import (
	"cmp"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/chalkos-dev/chalkos/pkg/config"
)

// docChange is a document that differs between a node's config slot and the cluster files. It is
// added ('+'), removed ('-') or changed ('~'). For a changed document, fields lists the
// differences.
type docChange struct {
	op     byte
	doc    config.Document
	fields []fieldChange
}

// fieldChange is a field that differs, with its path and its old and new value as JSON. A value is
// empty where the field is missing. The values of secret fields are not shown.
type fieldChange struct {
	path           []string
	name, old, new string
	secret         bool
}

// Changes lists what delivering the cluster files' config would change in a slot, ordered by
// apiVersion, kind and name.
type Changes []docChange

// Compare compares node, the documents of a slot, with want, those of the cluster files. Both are
// compared as delivered, without defaults, so writing out a default counts as a change. Both are
// redacted, so secrets are compared by hash.
func Compare(node, want config.Redacted) Changes {
	was := map[config.ID]config.Document{}
	for _, d := range node.Documents() {
		was[d.ID()] = d
	}
	var changes Changes
	for _, d := range want.Documents() {
		old, ok := was[d.ID()]
		delete(was, d.ID())
		if !ok {
			changes = append(changes, docChange{op: '+', doc: d})
			continue
		}
		if fields := diffFields(old, d); len(fields) > 0 {
			changes = append(changes, docChange{op: '~', doc: d, fields: fields})
		}
	}
	for _, d := range was {
		changes = append(changes, docChange{op: '-', doc: d})
	}
	slices.SortFunc(changes, func(a, b docChange) int {
		return cmp.Or(cmp.Compare(a.doc.APIVersion, b.doc.APIVersion), cmp.Compare(a.doc.Kind, b.doc.Kind), cmp.Compare(a.doc.Name, b.doc.Name))
	})
	return changes
}

// diffFields lists the fields that differ between two versions of a document, by path.
func diffFields(old, new config.Document) []fieldChange {
	a, b := config.Leaves(old.Object), config.Leaves(new.Object)
	var fields []fieldChange
	for k, la := range a {
		lb, ok := b[k]
		if ok && la.Value == lb.Value {
			continue
		}
		f := fieldChange{path: la.Path, name: config.ShowPath(old.Object, la.Path), old: la.Value, new: lb.Value}
		f.secret = config.SecretField(old, f.path) || config.SecretField(new, f.path)
		fields = append(fields, f)
	}
	for k, lb := range b {
		if _, ok := a[k]; !ok {
			fields = append(fields, fieldChange{path: lb.Path, name: config.ShowPath(new.Object, lb.Path), new: lb.Value, secret: config.SecretField(new, lb.Path)})
		}
	}
	slices.SortFunc(fields, func(x, y fieldChange) int { return config.ComparePaths(x.path, y.path) })
	return fields
}

// Summary returns the line a delivery prints before it changes a node. It counts the documents
// added, removed and changed, and names the removed ones.
func (c Changes) Summary() string {
	if len(c) == 0 {
		return "config unchanged"
	}
	var added, changed int
	var removed []string
	for _, d := range c {
		switch d.op {
		case '+':
			added++
		case '-':
			removed = append(removed, d.doc.String())
		default:
			changed++
		}
	}
	line := fmt.Sprintf("config %d added, %d removed", added, len(removed))
	if len(removed) > 0 {
		line += " (" + strings.Join(removed, ", ") + ")"
	}
	return fmt.Sprintf("%s, %d changed", line, changed)
}

// Write writes the whole diff between the node's config and the cluster files', using WriteRemoved.
func (c Changes) Write(w io.Writer) {
	c.WriteRemoved(w, "on the node, not in the cluster files")
}

// WriteRemoved writes the diff with one line per document and per changed field. A field shows its
// old and new value, or only that a secret changed. removed is the text that says where a removed
// document exists and where it does not.
func (c Changes) WriteRemoved(w io.Writer, removed string) {
	for _, d := range c {
		switch d.op {
		case '+':
			fmt.Fprintf(w, "+ %s\n", d.doc)
		case '-':
			fmt.Fprintf(w, "- %s (%s)\n", d.doc, removed)
		default:
			fmt.Fprintf(w, "~ %s\n", d.doc)
			for _, f := range d.fields {
				if f.secret {
					fmt.Fprintf(w, "    %s: changed\n", f.name)
					continue
				}
				fmt.Fprintf(w, "    %s: %s → %s\n", f.name, cmp.Or(f.old, "(none)"), cmp.Or(f.new, "(none)"))
			}
		}
	}
}
