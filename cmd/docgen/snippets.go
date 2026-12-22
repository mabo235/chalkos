package main

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"go.yaml.in/yaml/v4"

	"github.com/chalkos-dev/chalkos/pkg/config"
	"github.com/chalkos-dev/chalkos/pkg/constants"
	"github.com/chalkos-dev/chalkos/pkg/fleet"
	"github.com/chalkos-dev/chalkos/pkg/schema"
)

// checkYAML validates the config documents in the YAML blocks of the docs against the schemas in
// schemasDir, with the parser chalkctl uses for a node's files. It fails for a block that is not
// YAML.
//
// It only checks chalkos groups (chalkos.dev and its subdomains) and groups the schemas declare. An
// undeclared chalkos kind therefore fails.
//
// Section includes are expanded first, as on the site. A block of whole-file includes parses as a
// string and passes. Problems have the page's line of the document or the syntax error; for an
// included section that is the line of the include.
func checkYAML(dir, schemasDir string) error {
	schemas, err := schema.LoadSchemas(schemasDir)
	if err != nil {
		return err
	}
	groups := map[string]bool{}
	for _, k := range schemas.Kinds() {
		groups[k.Group()] = true
	}
	var problems []string
	err = eachBlock(dir, []string{"yaml", "yml"}, func(path string, b codeBlock) error {
		lines, source, err := expandSections(b.lines)
		if err != nil {
			problems = append(problems, problem(path, b.first, err))
			return nil
		}
		// The guard of a cluster file is not valid YAML, so blank it as chalkctl does.
		if text, guarded, err := fleet.StripGuard([]byte(strings.Join(lines, "\n"))); err == nil && guarded {
			lines = strings.Split(string(text), "\n")
		}
		docs, line, err := blockDocuments(lines)
		if err != nil {
			problems = append(problems, problem(path, b.first+sourceLine(source, line)-1, err))
			return nil
		}
		for _, d := range docs {
			group, _, _ := strings.Cut(d.doc.APIVersion, "/")
			// The simulator's scenarios and models are files for chalksim and not part of a node's
			// config.
			if group == "sim.chalkos.dev" || !constants.CoreGroup(group) && !groups[group] {
				continue
			}
			if err := schemas.Validate(d.doc.Object); err != nil {
				problems = append(problems, problem(path, b.first+sourceLine(source, d.line)-1, err))
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	if len(problems) > 0 {
		return errors.New("config documents in the documentation that the schemas refuse:\n" + strings.Join(problems, "\n"))
	}
	return nil
}

// blockDocument is a config document of a YAML block and the line of the block it starts on.
type blockDocument struct {
	line int
	doc  config.Document
}

// blockDocuments parses the documents of a YAML block with config.Parse. It leaves out documents
// that are not objects, such as a fragment of a list. On an error, it returns the line of the block
// with the error.
func blockDocuments(lines []string) ([]blockDocument, int, error) {
	loader, err := yaml.NewLoader(strings.NewReader(strings.Join(lines, "\n")))
	if err != nil {
		return nil, 1, err
	}
	var docs []blockDocument
	for i := 1; ; i++ {
		var n yaml.Node
		err := loader.Load(&n)
		if errors.Is(err, io.EOF) {
			return docs, 0, nil
		}
		if err != nil {
			line := 1
			if loadErr, ok := errors.AsType[*yaml.LoadError](err); ok {
				// Prefer the start of the construct with the error, such as the [ of a flow
				// sequence. The error's own position can be one line past the end of the block.
				line = max(1, min(cmp.Or(loadErr.ContextMark.Line, loadErr.Mark.Line), len(lines)))
			}
			return nil, line, fmt.Errorf("document %d: %w", i, err)
		}
		root := &n
		if n.Kind == yaml.DocumentNode && len(n.Content) > 0 {
			root = n.Content[0]
		}
		if root.Kind != yaml.MappingNode {
			continue
		}
		// Give config.Parse each document as its own text, so that it reads it as chalkctl does.
		data, err := yaml.Dump(root)
		if err == nil {
			var parsed []config.Document
			if parsed, err = config.Parse(bytes.NewReader(data)); err == nil {
				for _, d := range parsed {
					docs = append(docs, blockDocument{line: root.Line, doc: d})
				}
				continue
			}
		}
		return nil, root.Line, fmt.Errorf("document %d: %w", i, err)
	}
}

// writeNix writes each Nix block of the docs under dir to outDir. A block whose title is a .nix
// file name is a whole file and becomes <page>_<line>.nix. Any other block is an expression or a
// module's attributes and becomes <page>_<line>.fragment.nix. <page> is the page's path with /
// replaced by _, and <line> the block's first line. A block with only snippet includes is skipped,
// because an image build already evaluates the included files.
func writeNix(dir, outDir string) error {
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return err
	}
	return eachBlock(dir, []string{"nix"}, func(path string, b codeBlock) error {
		if snippetsOnly(b.lines) {
			return nil
		}
		kind := ".fragment"
		if strings.HasSuffix(b.title, ".nix") {
			kind = ""
		}
		name := fmt.Sprintf("%s_%d%s.nix", strings.ReplaceAll(filepath.ToSlash(path), "/", "_"), b.first, kind)
		if err := os.WriteFile(filepath.Join(outDir, name), []byte(strings.Join(b.lines, "\n")+"\n"), 0o644); err != nil {
			return err
		}
		return nil
	})
}

// snippetInclude matches a line that includes a file or a section of one with pymdownx.snippets.
var snippetInclude = regexp.MustCompile(`^\s*--8<--\s`)

// snippetsOnly reports whether all lines of a block are snippet includes or blank.
func snippetsOnly(lines []string) bool {
	found := false
	for _, l := range lines {
		if strings.TrimSpace(l) == "" {
			continue
		}
		if !snippetInclude.MatchString(l) {
			return false
		}
		found = true
	}
	return found
}

// problem formats err with the page and line. If the error has several lines, one per cause, they
// are indented under the first.
func problem(path string, line int, err error) string {
	return fmt.Sprintf("%s:%d: %s", path, line, strings.ReplaceAll(err.Error(), "\n", "\n    "))
}

// snippetSection matches a line that includes a section of a file, as pymdownx.snippets reads it.
// The groups are the indentation, the file relative to the site's root, and the section's name.
var snippetSection = regexp.MustCompile(`^([ \t]*)--8<--\s+"([^":]+):([A-Za-z0-9_-]+)"\s*$`)

// expandSections replaces each section include with the section's lines, dedented and then indented
// like the include, as zensical.toml configures it. Paths are relative to docgen's working
// directory, the site's root. source has the line in lines that each output line comes from,
// counted from 1. A section's lines come from their include line.
func expandSections(lines []string) (out []string, source []int, err error) {
	for i, l := range lines {
		m := snippetSection.FindStringSubmatch(l)
		if m == nil {
			out, source = append(out, l), append(source, i+1)
			continue
		}
		section, err := fileSection(m[2], m[3])
		if err != nil {
			return nil, nil, err
		}
		for _, s := range section {
			if strings.TrimSpace(s) != "" {
				s = m[1] + s
			}
			out, source = append(out, s), append(source, i+1)
		}
	}
	return out, source, nil
}

// sourceLine returns the line of a block that line n of its expanded lines comes from. source is
// the result of expandSections. For a line past the end, such as that of an error at the end of the
// text, it counts on from the block's last line.
func sourceLine(source []int, n int) int {
	if n < 1 {
		return 1
	}
	if n <= len(source) {
		return source[n-1]
	}
	last := 0
	if len(source) > 0 {
		last = source[len(source)-1]
	}
	return last + n - len(source)
}

// fileSection reads the lines between the markers "--8<-- [start:<name>]" and "--8<-- [end:<name>]"
// of a file and removes their common indentation.
func fileSection(path, name string) ([]string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var section []string
	in, found := false, false
	for _, l := range strings.Split(string(data), "\n") {
		switch {
		case strings.Contains(l, "--8<-- [start:"+name+"]"):
			in, found = true, true
		case strings.Contains(l, "--8<-- [end:"+name+"]"):
			in = false
		case in:
			section = append(section, l)
		}
	}
	if !found {
		return nil, fmt.Errorf("%s has no section %s", path, name)
	}
	indent := -1
	for _, l := range section {
		if strings.TrimSpace(l) == "" {
			continue
		}
		if n := len(l) - len(strings.TrimLeft(l, " \t")); indent < 0 || n < indent {
			indent = n
		}
	}
	for i, l := range section {
		if strings.TrimSpace(l) == "" {
			section[i] = ""
		} else {
			section[i] = l[indent:]
		}
	}
	return section, nil
}
