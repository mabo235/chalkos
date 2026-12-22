package main

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
)

// Renderers and validators written in jq, for chalkosLib.render.jq and chalkosLib.validate.jq. jq
// reads the input on standard input and prints the file or the report.

// renderJQ runs the jq program at path program with the binary jq on stdin and writes the output to
// out/file. Strings are written raw, without quotes.
func renderJQ(jq, program, file string, stdin io.Reader, out string) error {
	if !filepath.IsLocal(file) {
		return fmt.Errorf("%q is no file name below $OUT", file)
	}
	path := filepath.Join(out, file)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	err = runJQ(jq, "--raw-output", program, stdin, f)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

// runJQ runs the jq program at path program on stdin and prints its output on stdout. flag sets the
// output format. jq's standard error goes to the journal.
func runJQ(jq, flag, program string, stdin io.Reader, stdout io.Writer) error {
	cmd := exec.Command(jq, flag, "--from-file", program)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("jq program %s: %w", program, err)
	}
	return nil
}
