package main

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// checkPackages fails when a Go directory below cmd/ or pkg/ of root has no row in the tables of
// the page at path, or when a row names a directory without Go code.
//
// A Go directory has a .go file other than a test and is not below testdata. A row names its
// directories in code spans in the first cell: cmd/<program> for a program, and a path relative to
// pkg/ for a package. A parent package's row does not cover its subpackages.
func checkPackages(path, root string) error {
	page, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	named := map[string]bool{}
	for _, line := range strings.Split(string(page), "\n") {
		cells := strings.Split(line, "|")
		if !strings.HasPrefix(line, "|") || len(cells) < 3 {
			continue
		}
		for _, m := range codeSpan.FindAllStringSubmatch(cells[1], -1) {
			named[strings.TrimSuffix(m[1], "/")] = true
		}
	}
	exists := map[string]bool{}
	var missing, stale []string
	for _, top := range []string{"cmd", "pkg"} {
		dirs, err := goDirs(filepath.Join(root, top))
		if err != nil {
			return err
		}
		for _, dir := range dirs {
			name := dir
			if top == "cmd" {
				name = "cmd/" + dir
			}
			exists[name] = true
			if !named[name] {
				missing = append(missing, top+"/"+dir)
			}
		}
	}
	for name := range named {
		if !exists[name] {
			if !strings.HasPrefix(name, "cmd/") {
				name = "pkg/" + name
			}
			stale = append(stale, name)
		}
	}
	slices.Sort(stale)
	var problems []string
	if len(missing) > 0 {
		problems = append(problems, path+" has no row for these directories of Go code; add one to the table of their area:\n"+strings.Join(missing, "\n"))
	}
	if len(stale) > 0 {
		problems = append(problems, path+" has rows for these directories, which hold no Go code; remove them:\n"+strings.Join(stale, "\n"))
	}
	if len(problems) > 0 {
		return errors.New(strings.Join(problems, "\n"))
	}
	return nil
}

// codeSpan matches a code span of Markdown.
var codeSpan = regexp.MustCompile("`([^`]+)`")

// goDirs returns the directories below dir that have a .go file other than a test, relative to dir
// and sorted. It skips testdata.
func goDirs(dir string) ([]string, error) {
	var dirs []string
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && d.Name() == "testdata" {
			return filepath.SkipDir
		}
		if d.IsDir() || !strings.HasSuffix(d.Name(), ".go") || strings.HasSuffix(d.Name(), "_test.go") {
			return nil
		}
		rel, err := filepath.Rel(dir, filepath.Dir(path))
		if err != nil {
			return err
		}
		if rel = filepath.ToSlash(rel); !slices.Contains(dirs, rel) {
			dirs = append(dirs, rel)
		}
		return nil
	})
	slices.Sort(dirs)
	return dirs, err
}
