package main

import (
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// The course's pages show figures and name their parts: a step lights parts and rewrites labels,
// an entry of an explore list describes one part, and the slot simulator's states do both.
// docs/contribute/writing-docs.md describes the markup. checkFigures keeps the pages and the
// figures together, since a name that a figure lacks does nothing in the page and says nothing.

// figure holds the names a page may use of one SVG.
type figure struct {
	parts, labels map[string]bool
}

var (
	figureOpen    = regexp.MustCompile(`<figure class="course-figure" id="([^"]+)"`)
	boxOpen       = regexp.MustCompile(`<div class="(course-steps|course-explore|course-trail|course-sim)"([^>]*)>`)
	boxFigure     = regexp.MustCompile(`data-figure="([^"]+)"`)
	snippetLine   = regexp.MustCompile(`^\s*--8<-- "([^"]+)"`)
	boxAttribute  = regexp.MustCompile(`data-(lit|set|text|part)="([^"]*)"`)
	attributePair = regexp.MustCompile(`([^\s=]+)=(?:'([^']*)'|(\S*))`)
)

// attributePairs reads the value of data-set or data-text, such as slot-b=staged
// entry-2='3 tries left', as the page's script reads it.
func attributePairs(value string) [][2]string {
	var pairs [][2]string
	for _, m := range attributePair.FindAllStringSubmatch(value, -1) {
		pairs = append(pairs, [2]string{m[1], m[2] + m[3]})
	}
	return pairs
}

// checkFigures fails when a page below dir names a part or label its figure lacks, a figure the
// page does not show, or shows a figure whose SVG has no title and description or sets a colour.
// A page includes an SVG, and the simulator's states, by a path below root.
func checkFigures(dir, root string) error {
	files, err := markdownFiles(dir)
	if err != nil {
		return err
	}
	c := figureCheck{root: root, svgs: map[string]*figure{}}
	for _, file := range files {
		data, err := os.ReadFile(file)
		if err != nil {
			return err
		}
		name, err := filepath.Rel(root, file)
		if err != nil {
			name = file
		}
		if err := c.page(name, outsideFences(strings.Split(string(data), "\n"))); err != nil {
			return err
		}
	}
	if len(c.problems) > 0 {
		return errors.New(strings.Join(c.problems, "\n"))
	}
	return nil
}

// outsideFences returns the lines with those of fenced code blocks emptied, so that markup a page
// only shows, as the guide to writing the course does, is not checked. A trail's own code block
// is emptied with them, and its lines name no part.
func outsideFences(lines []string) []string {
	out := make([]string, len(lines))
	fence := ""
	for i, line := range lines {
		t := strings.TrimSpace(line)
		ticks := t[:len(t)-len(strings.TrimLeft(t, "`"))]
		switch {
		case fence == "" && len(ticks) >= 3:
			fence = ticks
		case fence != "" && ticks == t && len(ticks) >= len(fence):
			fence = ""
		case fence == "":
			out[i] = line
		}
	}
	return out
}

type figureCheck struct {
	root     string
	svgs     map[string]*figure
	problems []string
}

func (c *figureCheck) problemf(format string, args ...any) {
	c.problems = append(c.problems, fmt.Sprintf(format, args...))
}

// page checks one page: first the figures it shows, then the boxes that name them.
func (c *figureCheck) page(name string, lines []string) error {
	figures := map[string]*figure{}
	for i := 0; i < len(lines); i++ {
		m := figureOpen.FindStringSubmatch(lines[i])
		if m == nil {
			continue
		}
		start := i
		var svg string
		for ; i < len(lines) && !strings.Contains(lines[i], "</figure>"); i++ {
			if s := snippetLine.FindStringSubmatch(lines[i]); s != nil && strings.HasSuffix(s[1], ".svg") {
				svg = s[1]
			}
		}
		if svg == "" {
			c.problemf("%s:%d: figure %s includes no SVG", name, start+1, m[1])
			continue
		}
		f, err := c.svg(svg)
		if err != nil {
			return err
		}
		figures[m[1]] = f
	}

	for i := 0; i < len(lines); i++ {
		m := boxOpen.FindStringSubmatch(lines[i])
		if m == nil {
			continue
		}
		start := i
		end := i
		for end < len(lines) && strings.TrimSpace(lines[end]) != "</div>" {
			end++
		}
		i = end
		if m[1] == "course-trail" {
			continue
		}
		id := boxFigure.FindStringSubmatch(m[2])
		if id == nil {
			c.problemf("%s:%d: %s names no figure in data-figure", name, start+1, m[1])
			continue
		}
		f := figures[id[1]]
		if f == nil {
			c.problemf("%s:%d: the page shows no figure %q", name, start+1, id[1])
			continue
		}
		for n := start + 1; n < end; n++ {
			where := fmt.Sprintf("%s:%d", name, n+1)
			for _, a := range boxAttribute.FindAllStringSubmatch(lines[n], -1) {
				switch a[1] {
				case "lit":
					c.names(where, id[1], "part", f.parts, strings.Fields(a[2]))
				case "part":
					c.names(where, id[1], "part", f.parts, []string{a[2]})
				case "set":
					c.names(where, id[1], "part", f.parts, firsts(attributePairs(a[2])))
				case "text":
					c.names(where, id[1], "label", f.labels, firsts(attributePairs(a[2])))
				}
			}
			if s := snippetLine.FindStringSubmatch(lines[n]); s != nil && strings.HasSuffix(s[1], ".json") {
				if err := c.states(s[1], id[1], f); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func firsts(pairs [][2]string) []string {
	names := make([]string, len(pairs))
	for i, p := range pairs {
		names[i] = p[0]
	}
	return names
}

// names reports each name that the figure does not have.
func (c *figureCheck) names(where, id, kind string, has map[string]bool, names []string) {
	for _, name := range names {
		if !has[name] {
			c.problemf("%s: figure %s has no %s %q", where, id, kind, name)
		}
	}
}

// states checks the states of a simulator, the JSON file at path below the root, against the
// figure they are shown on.
func (c *figureCheck) states(path, id string, f *figure) error {
	data, err := os.ReadFile(filepath.Join(c.root, path))
	if err != nil {
		return err
	}
	var graph struct {
		States map[string]struct {
			Lit       []string
			Set, Text map[string]string
		}
	}
	if err := json.Unmarshal(data, &graph); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	ids := make([]string, 0, len(graph.States))
	for state := range graph.States {
		ids = append(ids, state)
	}
	slices.Sort(ids)
	for _, state := range ids {
		s := graph.States[state]
		where := fmt.Sprintf("%s: state %s", path, state)
		c.names(where, id, "part", f.parts, s.Lit)
		c.names(where, id, "part", f.parts, sortedKeys(s.Set))
		c.names(where, id, "label", f.labels, sortedKeys(s.Text))
	}
	return nil
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

// svg reads the figure at path below the root, once, and reports what is wrong with the drawing
// itself: a missing title or description, which a screen reader reads in place of the drawing, and
// a colour of its own, which would not follow the site's two schemes.
func (c *figureCheck) svg(path string) (*figure, error) {
	if f, ok := c.svgs[path]; ok {
		return f, nil
	}
	file, err := os.Open(filepath.Join(c.root, path))
	if err != nil {
		return nil, err
	}
	defer file.Close()
	f := &figure{parts: map[string]bool{}, labels: map[string]bool{}}
	c.svgs[path] = f
	described := map[string]bool{}
	d := xml.NewDecoder(file)
	for {
		token, err := d.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		el, ok := token.(xml.StartElement)
		if !ok {
			continue
		}
		described[el.Name.Local] = true
		line, _ := d.InputPos()
		for _, a := range el.Attr {
			switch a.Name.Local {
			case "data-part":
				f.parts[a.Value] = true
			case "data-label":
				f.labels[a.Value] = true
			case "fill", "stroke", "color", "style":
				c.problemf("%s:%d: <%s> sets %s; a figure takes its colours from the theme's classes", path, line, el.Name.Local, a.Name.Local)
			}
		}
	}
	for _, name := range []string{"title", "desc"} {
		if !described[name] {
			c.problemf("%s has no <%s>", path, name)
		}
	}
	return f, nil
}
