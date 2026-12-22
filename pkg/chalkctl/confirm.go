package chalkctl

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/chalkos-dev/chalkos/pkg/chalkctl/flavor"
	"github.com/chalkos-dev/chalkos/pkg/strs"
)

// declare completes the help and flags of the commands below root from the Meta of each:
//
//   - A command's help gets a paragraph about the credentials it needs.
//   - A command that asks for confirmation gets --yes and a sentence about when it asks.
//   - A group's help gets a paragraph about the credentials of its commands.
//   - clientNew's help gets the list of commands a client file works for.
func declare(root, clientNew *cobra.Command) {
	var clientCommands []string
	var walk func(cmd *cobra.Command)
	walk = func(cmd *cobra.Command) {
		for _, c := range cmd.Commands() {
			walk(c)
		}
		if cmd == root || isGroup(cmd) && !cmd.HasSubCommands() {
			return
		}
		if cmd.HasSubCommands() {
			cmd.Long = paragraphs(cmd.Long, fill(groupCredentials(cmd)))
			return
		}
		m := flavor.MetaOf(cmd)
		if m.Credentials.Role() != "" {
			clientCommands = append(clientCommands, commandName(cmd))
		}
		p := "The command needs " + needs(m.Credentials) + "."
		if strings.Contains(strings.Join(strings.Fields(cmd.Long), " "), p) {
			// The help of a command from a shared package, such as version, may already say so.
			p = ""
		}
		if m.Confirms != "" {
			cmd.Flags().Bool("yes", false, "go ahead without asking; without a terminal the command refuses unless it is given")
			p += " It " + m.Confirms + "; without a terminal it refuses unless --yes is given."
		}
		if p != "" {
			cmd.Long = paragraphs(cmd.Long, fill(p))
		}
	}
	walk(root)
	paras := strings.Split(clientNew.Long, "\n\n")
	for i, p := range paras {
		if strings.Contains(p, "%s") {
			paras[i] = fill(fmt.Sprintf(p, strs.And(slices.Sorted(slices.Values(clientCommands)))))
		}
	}
	clientNew.Long = strings.Join(paras, "\n\n")
}

// commandName returns the command's path without chalkctl, such as "node reboot".
func commandName(cmd *cobra.Command) string {
	return strings.TrimPrefix(cmd.CommandPath(), cmd.Root().Name()+" ")
}

// groupAnnotation marks a group whose subcommands depend on the command line, such as run with its
// flavors. Such a group may have no subcommands.
const groupAnnotation = "chalkctl.group"

// isGroup reports whether cmd has subcommands or is marked as a group.
func isGroup(cmd *cobra.Command) bool {
	return cmd.HasSubCommands() || cmd.Annotations[groupAnnotation] != ""
}

// needs returns the credentials as the end of the sentence "The command needs ...".
func needs(c flavor.Credentials) string {
	switch c {
	case flavor.NoCredentials:
		return "no secrets file or client file"
	case flavor.SecretsFile:
		return "the secrets file"
	case flavor.Operator, flavor.Admin:
		return "an " + string(c) + " client file or the secrets file"
	case flavor.Reader:
		return "a reader client file or the secrets file"
	}
	panic(fmt.Sprintf("chalkctl: a command declares no credentials or unknown ones: %q", c))
}

// credentialsOrder is the order in which a group's help lists its commands' credentials.
var credentialsOrder = []flavor.Credentials{flavor.SecretsFile, flavor.Admin, flavor.Operator, flavor.Reader, flavor.NoCredentials}

// groupCredentials returns the sentence in a group's help about the credentials of its commands.
func groupCredentials(group *cobra.Command) string {
	by := map[flavor.Credentials][]string{}
	n := 0
	for _, c := range group.Commands() {
		if c.HasSubCommands() || !c.IsAvailableCommand() {
			continue
		}
		cred := flavor.MetaOf(c).Credentials
		by[cred] = append(by[cred], commandName(c))
		n++
	}
	if len(by) == 1 {
		for cred := range by {
			if n == 1 {
				return "Its command needs " + needs(cred) + "."
			}
			return "Its commands need " + needs(cred) + "."
		}
	}
	var parts []string
	for _, cred := range credentialsOrder {
		if names := by[cred]; len(names) > 0 {
			verb := " needs "
			if len(names) > 1 {
				verb = " need "
			}
			parts = append(parts, strs.And(names)+verb+needs(cred))
		}
	}
	return strings.Join(parts, "; ") + "."
}

// fill wraps text at 100 characters, like the other help texts.
func fill(text string) string {
	var b strings.Builder
	line := 0
	for _, w := range strings.Fields(text) {
		switch {
		case line == 0:
		case line+1+len(w) > 100:
			b.WriteByte('\n')
			line = 0
		default:
			b.WriteByte(' ')
			line++
		}
		b.WriteString(w)
		line += len(w)
	}
	return b.String()
}

// paragraphs appends a paragraph to text.
func paragraphs(text, paragraph string) string {
	if text == "" {
		return paragraph
	}
	return text + "\n\n" + paragraph
}

// errNotConfirmed is returned when the user declines a confirmation.
var errNotConfirmed = errors.New("not confirmed; nothing was changed")

// confirm asks on the terminal before the command does something destructive. what describes it as
// a clause, such as "storage reset wipes the volume data of w1". The user must answer y or yes, or
// type typed exactly when it is not empty, such as the node's name. Any other answer is an error.
// --yes skips the question. Without a terminal and --yes, confirm fails and tells the user about
// --yes.
func (a *app) confirm(ctx context.Context, what, typed string) error {
	if a.yes {
		return nil
	}
	prompt := "chalkctl: " + what + ".\nGo ahead? [y/N] "
	if typed != "" {
		prompt = fmt.Sprintf("chalkctl: %s.\nType %s to go ahead: ", what, typed)
	}
	answer, err := a.askLine(ctx, prompt)
	switch {
	case errors.Is(err, errNoTerminal):
		return fmt.Errorf("%s, and there is no terminal to ask whether to go ahead; pass --yes to go ahead", what)
	case err != nil:
		return err
	}
	answer = strings.TrimSpace(answer)
	if typed != "" && answer == typed || typed == "" && (strings.EqualFold(answer, "y") || strings.EqualFold(answer, "yes")) {
		return nil
	}
	return errNotConfirmed
}

// askLine asks for a line on the terminal and returns it without its line break. It uses a.ask if
// set. Otherwise it prompts on standard error and reads standard input, and returns errNoTerminal
// when that is not a terminal.
func (a *app) askLine(ctx context.Context, prompt string) (string, error) {
	if a.ask != nil {
		return a.ask(ctx, prompt)
	}
	in, ok := a.stdin.(*os.File)
	if !ok || !term.IsTerminal(int(in.Fd())) {
		return "", errNoTerminal
	}
	fmt.Fprint(a.stderr, prompt)
	line, err := readInterruptible(ctx, func() ([]byte, error) {
		line, err := bufio.NewReader(in).ReadBytes('\n')
		if errors.Is(err, io.EOF) {
			err = nil
		}
		return line, err
	}, func() {})
	if errors.Is(err, errInterrupted) {
		fmt.Fprintln(a.stderr)
	}
	return strings.TrimSuffix(string(line), "\n"), err
}
