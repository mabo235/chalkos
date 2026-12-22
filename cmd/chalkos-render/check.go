package main

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
)

// Checks of outputs. A check is a program that reads the files a renderer wrote into $OUT and fails
// to refuse them. chalkd runs checks without a shell, so these commands put the files' paths into
// the arguments of a service's own config check. They also check what the service's check accepts
// but the renderer never writes.

// check runs the check command line args on the files in out.
func check(args []string, out string) error {
	if len(args) == 0 {
		return errUsage
	}
	switch {
	case args[0] == "run" && len(args) > 1:
		return runCheck(expand(args[1:], out, ""))
	case args[0] == "each" && len(args) > 2:
		return checkEach(args[1], args[2:], out)
	case args[0] == "chrony" && len(args) == 2:
		return checkChrony(args[1], out)
	}
	return errUsage
}

// expand returns args with $OUT replaced by out and, if file is not empty, $FILE by file.
func expand(args []string, out, file string) []string {
	pairs := []string{"$OUT", out}
	if file != "" {
		pairs = append(pairs, "$FILE", file)
	}
	r := strings.NewReplacer(pairs...)
	expanded := make([]string, len(args))
	for i, a := range args {
		expanded[i] = r.Replace(a)
	}
	return expanded
}

// maxCheckOutput limits how many bytes of a failed command's output its error includes.
const maxCheckOutput = 8 << 10

// runCheck runs the command argv without input. If it fails, the error includes the start of its
// standard output and standard error, since a service's check may print to either. The error only
// goes to the journal.
func runCheck(argv []string) error {
	cmd := exec.Command(argv[0], argv[1:]...)
	var printed bytes.Buffer
	cmd.Stdout, cmd.Stderr = &printed, &printed
	err := cmd.Run()
	if err == nil {
		return nil
	}
	text := printed.Bytes()
	if len(text) > maxCheckOutput {
		text = text[:maxCheckOutput]
	}
	return fmt.Errorf("%s refused the files (%w): %s", filepath.Base(argv[0]), err, bytes.TrimSpace(text))
}

// checkEach runs argv once for every file in out that matches glob, in the order of their names,
// with $FILE replaced by the file's path. It passes if no file matches.
func checkEach(glob string, argv []string, out string) error {
	if !filepath.IsLocal(glob) {
		return fmt.Errorf("%q matches no files below $OUT", glob)
	}
	files, err := filepath.Glob(filepath.Join(out, glob))
	if err != nil {
		return err
	}
	for _, f := range files {
		if err := runCheck(expand(argv, out, f)); err != nil {
			return fmt.Errorf("%s: %w", filepath.Base(f), err)
		}
	}
	return nil
}

// checkLines refuses the file out/name if one of its lines does not match line. A missing file
// passes. The error uses what to describe a matching line.
func checkLines(out, name string, line *regexp.Regexp, what string) error {
	f, err := os.Open(filepath.Join(out, name))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer f.Close()
	s := bufio.NewScanner(f)
	for n := 1; s.Scan(); n++ {
		if !line.MatchString(s.Text()) {
			return fmt.Errorf("%s:%d is no %s", name, n, what)
		}
	}
	return s.Err()
}

// chronyParse checks a config that contains only directive with chronyd -p, which parses it without
// starting chrony.
func chronyParse(chronyd, directive string) error {
	f, err := os.CreateTemp("", "chalkos-check-chrony-*.conf")
	if err != nil {
		return err
	}
	conf := f.Name()
	defer os.Remove(conf)
	_, err = f.WriteString(directive + "\n")
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	return runCheck([]string{chronyd, "-p", "-f", conf})
}

// chronySource matches a line of servers.sources, as the template of the common output chrony
// writes it. The check is needed because chronyd -p accepts other directives in a sourcedir file,
// which chrony then ignores.
var chronySource = regexp.MustCompile(`^server [A-Za-z0-9][A-Za-z0-9.:-]* iburst( nts)?( port [0-9]+)?$`)

// checkChrony checks the output chrony: chronyd must parse servers.sources, and each line must be a
// server.
func checkChrony(chronyd, out string) error {
	if err := chronyParse(chronyd, "include "+filepath.Join(out, "servers.sources")); err != nil {
		return err
	}
	return checkLines(out, "servers.sources", chronySource, "server of a host")
}
