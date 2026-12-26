// Command docgen writes the pages of chalkos's documentation that are generated from its command
// line tools and config schemas. It also checks the commands, config documents and Nix files that
// the pages show.
//
//	docgen cli DIR ZENSICAL_TOML DOCS_DIR
//
// writes a page per command of chalkctl, chalklab, chalkbuild and chalkcfg to DIR. It writes their
// navigation to ZENSICAL_TOML, between the lines "# BEGIN docgen cli" and "# END docgen cli". Links
// to the site in the help become links to the pages in DOCS_DIR. Their text is the page's title or
// the heading the anchor points to.
//
//	docgen kinds PAGE SCHEMAS_DIR [SCHEMA_FILE...]
//
// writes the config kinds page to PAGE. The kinds come from the JSON Schemas in SCHEMAS_DIR, an
// image's schemas directory, and from the given schema files, those of chalkctl's and chalklab's
// own files.
//
//	docgen options DIR TEMPLATES_DIR ARGUMENTS_JSON OPTIONS_JSON
//
// writes the pages of mkImages's arguments, of the image options and of the extension API to DIR.
// ARGUMENTS_JSON and OPTIONS_JSON are nixosOptionsDoc's optionsJSON of the arguments and of the
// node modules' options. Each page starts with TEMPLATES_DIR/<page>.head.md and may have a
// <page>.tail.md before its sources. It fails if an option belongs to no section of the pages.
//
//	docgen builtins PAGE IMAGE
//
// writes the page of built-in change rules, facts, validators, outputs, effects and diagnostics to
// PAGE. IMAGE is the system.build.chalkosRulesImage of an image without a flavor, so it only has
// the built-ins that every image has.
//
//	docgen check DOCS_DIR
//
// fails when a shell code block in the Markdown files under DOCS_DIR uses a command or flag that
// chalkctl, chalklab, chalkbuild or chalkcfg does not have. It skips DOCS_DIR/superpowers.
//
//	docgen yaml DOCS_DIR SCHEMAS_DIR
//
// fails when a YAML block of those files has a config document that the schemas in SCHEMAS_DIR
// refuse. It checks documents of the chalkos groups and of the groups the schemas declare.
//
//	docgen nix DOCS_DIR OUT_DIR
//
// writes the Nix blocks of those files to OUT_DIR, for a Nix parser to check.
//
//	docgen packages PAGE ROOT
//
// fails when a directory of Go code below ROOT/cmd or ROOT/pkg has no row in the tables of PAGE,
// the contributors' list of programs and packages.
//
//	docgen cards OUT_DIR DOCS_DIR PAGE...
//
// writes the index pages PAGE, given as paths below DOCS_DIR, to OUT_DIR and fills their regions of
// cards. The opening line of a region, <!-- docgen cards: PAGE... -->, lists the pages. Each card
// has the title and description from a page's front matter. A page is read from OUT_DIR if it
// exists there. An index page with a grid of cards outside such a region fails.
//
//	docgen abbr GLOSSARY OUT
//
// writes the terms of the glossary page GLOSSARY to OUT as Markdown abbreviations. The site appends
// them to every page, so that a term shows its definition as a tooltip.
//
//	docgen slots OUT
//
// writes the states of the course's slot simulator to OUT as JSON: every state a node reaches while
// it is upgraded and its boots end healthy, unhealthy or hung, with the names of its UKIs and the
// lines of its status.
//
//	docgen pipeline OUT IMAGE NODE_FILE
//
// writes the states of the course's delivery simulator to OUT as JSON: what a delivery of config to
// a node does, for each mistake and failure the reader can choose. IMAGE is the directory of an
// image's contract, with the kinds Rack and Hardware of examples/extensions, and NODE_FILE is the
// config file of that example's node. docgen runs the image's renderers and their checks.
//
//	docgen figures DOCS_DIR ROOT
//
// fails when a page of the course names a part or a label that its figure does not have, a figure
// that the page does not show, or a figure without a title and a description. A page includes a
// figure's SVG by its path below ROOT.
package main

import (
	"errors"
	"fmt"
	"os"

	"github.com/spf13/cobra"

	"github.com/chalkos-dev/chalkos/pkg/chalkbuild"
	"github.com/chalkos-dev/chalkos/pkg/chalkcfg"
	"github.com/chalkos-dev/chalkos/pkg/chalkctl"
	"github.com/chalkos-dev/chalkos/pkg/chalklab"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "docgen:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	switch {
	case len(args) == 4 && args[0] == "cli":
		return writeCLI(programs(), args[1], args[2], args[3])
	case len(args) >= 3 && args[0] == "kinds":
		return writeKinds(args[1], args[2], args[3:])
	case len(args) == 5 && args[0] == "options":
		return writeOptions(args[1], args[2], args[3], args[4])
	case len(args) == 3 && args[0] == "builtins":
		return writeBuiltins(args[1], args[2])
	case len(args) == 2 && args[0] == "check":
		return check(programs, args[1])
	case len(args) == 3 && args[0] == "yaml":
		return checkYAML(args[1], args[2])
	case len(args) == 3 && args[0] == "nix":
		return writeNix(args[1], args[2])
	case len(args) == 3 && args[0] == "packages":
		return checkPackages(args[1], args[2])
	case len(args) == 3 && args[0] == "abbr":
		return writeAbbr(args[1], args[2])
	case len(args) >= 3 && args[0] == "cards":
		return writeCards(args[1], args[2], args[3:])
	case len(args) == 2 && args[0] == "slots":
		return writeSlots(args[1])
	case len(args) == 4 && args[0] == "pipeline":
		return writePipeline(args[1], args[2], args[3])
	case len(args) == 3 && args[0] == "figures":
		return checkFigures(args[1], args[2])
	}
	return errors.New("usage: docgen cli DIR ZENSICAL_TOML DOCS_DIR | docgen kinds PAGE SCHEMAS_DIR [SCHEMA_FILE...] | docgen options DIR TEMPLATES_DIR ARGUMENTS_JSON OPTIONS_JSON | docgen builtins PAGE IMAGE | docgen check DOCS_DIR | docgen yaml DOCS_DIR SCHEMAS_DIR | docgen nix DOCS_DIR OUT_DIR | docgen packages PAGE ROOT | docgen abbr GLOSSARY OUT | docgen cards OUT_DIR DOCS_DIR PAGE... | docgen slots OUT | docgen pipeline OUT IMAGE NODE_FILE | docgen figures DOCS_DIR ROOT")
}

// programs returns the four command trees with cobra's help and completion commands. The completion
// command gets docgen's description, because cobra creates it bound to the running program's
// output. chalkcfg has no completion command, as nobody logs in to nodes.
func programs() []*cobra.Command {
	roots := []*cobra.Command{chalkctl.New(chalkctl.Options{}), chalklab.NewCommand(), chalkbuild.NewCommand(), chalkcfg.NewCommand()}
	for _, root := range roots {
		root.InitDefaultHelpCmd()
		if root.CompletionOptions.DisableDefaultCmd {
			continue
		}
		root.InitDefaultCompletionCmd()
		completion, _, _ := root.Find([]string{"completion"})
		completion.Short = completionShort
		completion.Long = fmt.Sprintf(completionLong, root.Name())
		completion.Example = fmt.Sprintf(completionExample, root.Name())
		for _, shell := range completion.Commands() {
			if f := shell.Flags().Lookup("no-descriptions"); f != nil {
				f.Usage = noDescriptionsUsage
			}
		}
	}
	return roots
}

// The description and example of a program's completion command, which take the program's name, and
// the help of the shells' --no-descriptions.
const (
	completionShort = "Write a shell completion script"
	completionLong  = `Writes a script that completes %[1]s's commands and flags in bash, fish, PowerShell or zsh.
The table of shells says how to load it into the current session and into every new one. The
command needs no secrets file or client file.`
	completionExample = `  # Complete %[1]s's commands in every new bash session.
  %[1]s completion bash > ~/.local/share/bash-completion/completions/%[1]s`
	noDescriptionsUsage = "complete commands and flags without their descriptions"
)
