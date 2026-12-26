package main

import (
	"path/filepath"
	"strings"
	"testing"
)

const testFigure = `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 10 10">
  <title>A disk</title>
  <desc>Two slots.</desc>
  <g data-part="slot-a"><rect class="cf-box"/><text data-label="slot-a">v1</text></g>
  <g data-part="slot-b"><rect class="cf-box"/><text data-label="slot-b">empty</text></g>
</svg>
`

const testSim = `{"start": "a", "states": {"a": {"lit": ["slot-a"], "set": {"slot-b": "empty"}, "text": {"slot-a": "v1"}}}}`

// testPage is a page that shows the figure fig-disk in its lines 3 to 6. body starts at line 8.
func testPage(body string) string {
	return "# Page\n\n" +
		"<figure class=\"course-figure\" id=\"fig-disk\">\n" +
		"--8<-- \"docs/figures/disk.svg\"\n" +
		"<figcaption>A disk.</figcaption>\n" +
		"</figure>\n\n" + body
}

// testSteps is a list of one step, whose attributes are in the box's fourth line.
func testSteps(lit, set, text string) string {
	return "<div class=\"course-steps\" data-figure=\"fig-disk\" markdown>\n\n" +
		"1. chalkd writes the slot.\n" +
		"   { data-lit=\"" + lit + "\" data-set=\"" + set + "\" data-text=\"" + text + "\" }\n\n" +
		"</div>\n"
}

// testExplore is a list of one entry, whose term is in the box's third line.
func testExplore(figure, part string) string {
	return "<div class=\"course-explore\" data-figure=\"" + figure + "\" markdown>\n\n" +
		"Slot A { data-part=\"" + part + "\" }\n:   The running store.\n\n" +
		"</div>\n"
}

func TestCheckFigures(t *testing.T) {
	sim := "<div class=\"course-sim\" data-figure=\"fig-disk\">\n" +
		"<script type=\"application/json\">\n--8<-- \"docs/figures/sim.json\"\n</script>\n</div>\n"
	trail := "<div class=\"course-trail\" markdown>\n\n```text\nwave 1: db-1\n```\n\n</div>\n"

	for _, tc := range []struct {
		name, page, svg, sim string
		want                 []string
	}{
		{name: "every name exists",
			page: testPage(testSteps("slot-a slot-b", "slot-b=staged", "slot-b='store of v2'") + testExplore("fig-disk", "slot-a") + sim + trail)},
		{name: "markup in a code block is not checked",
			page: testPage("````markdown\n<figure class=\"course-figure\" id=\"fig-shown\">\n</figure>\n\n```text\nwave 1: db-1\n```\n\n<div class=\"course-steps\" markdown>\n</div>\n````\n")},
		{name: "a step lights an unknown part", page: testPage(testSteps("slot-a slot-c", "slot-b=staged", "")),
			want: []string{`page.md:11: figure fig-disk has no part "slot-c"`}},
		{name: "a step sets an unknown part", page: testPage(testSteps("", "slot-c=staged", "")),
			want: []string{`page.md:11: figure fig-disk has no part "slot-c"`}},
		{name: "a step rewrites an unknown label", page: testPage(testSteps("", "", "note='store of v2'")),
			want: []string{`page.md:11: figure fig-disk has no label "note"`}},
		{name: "an entry names an unknown part", page: testPage(testExplore("fig-disk", "esp")),
			want: []string{`page.md:10: figure fig-disk has no part "esp"`}},
		{name: "a container names an unknown figure", page: testPage(testExplore("fig-none", "slot-a")),
			want: []string{`page.md:8: the page shows no figure "fig-none"`}},
		{name: "a container names no figure", page: testPage("<div class=\"course-steps\" markdown>\n\n1. A step.\n\n</div>\n"),
			want: []string{`page.md:8: course-steps names no figure in data-figure`}},
		{name: "a state of the simulator names what the figure lacks", page: testPage(sim),
			sim:  `{"start": "a", "states": {"a": {"lit": ["slot-a", "var"], "set": {"slot-b": "empty", "state": "x"}, "text": {"slot-a": "v1", "gone": "x"}}}}`,
			want: []string{`sim.json: state a: figure fig-disk has no part "var"`, `has no part "state"`, `has no label "gone"`}},
		{name: "a figure has no description", page: testPage(""), svg: strings.Replace(testFigure, "  <desc>Two slots.</desc>\n", "", 1),
			want: []string{`disk.svg has no <desc>`}},
		{name: "a figure sets a colour", page: testPage(""), svg: strings.Replace(testFigure, `<rect class="cf-box"/>`, `<rect class="cf-box" fill="#fff"/>`, 1),
			want: []string{`disk.svg:4: <rect> sets fill; a figure takes its colours from the theme's classes`}},
		{name: "a figure includes no SVG", page: "<figure class=\"course-figure\" id=\"fig-disk\">\n</figure>\n",
			want: []string{`page.md:1: figure fig-disk includes no SVG`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			writeTestFile(t, root, "docs/page.md", tc.page)
			svg := tc.svg
			if svg == "" {
				svg = testFigure
			}
			writeTestFile(t, root, "docs/figures/disk.svg", svg)
			simData := tc.sim
			if simData == "" {
				simData = testSim
			}
			writeTestFile(t, root, "docs/figures/sim.json", simData)
			// A page of the planning directory is not checked.
			writeTestFile(t, root, "docs/superpowers/plan.md", "<div class=\"course-steps\" markdown>\n</div>\n")

			err := checkFigures(filepath.Join(root, "docs"), root)
			if len(tc.want) == 0 {
				if err != nil {
					t.Fatalf("checkFigures = %v, want no error", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("checkFigures = nil, want %q", tc.want)
			}
			for _, want := range tc.want {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("checkFigures = %v, want it to name %q", err, want)
				}
			}
		})
	}
}

func TestAttributePairs(t *testing.T) {
	got := attributePairs(`slot-b=staged entry-2='boots v2; 3 tries left' empty=`)
	want := [][2]string{{"slot-b", "staged"}, {"entry-2", "boots v2; 3 tries left"}, {"empty", ""}}
	if len(got) != len(want) {
		t.Fatalf("attributePairs = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("pair %d = %v, want %v", i, got[i], want[i])
		}
	}
}
