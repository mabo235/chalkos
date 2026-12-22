package chalkbuild

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/spf13/cobra"

	"github.com/chalkos-dev/chalkos/pkg/cli"
	"github.com/chalkos-dev/chalkos/pkg/config"
	"github.com/chalkos-dev/chalkos/pkg/kinddiff"
	"github.com/chalkos-dev/chalkos/pkg/schema"
)

func compareCommand() *cobra.Command {
	var check, asJSON bool
	cmd := &cobra.Command{
		Use:     "compare PREVIOUS CANDIDATE [EXAMPLE.yaml ...]",
		Short:   "Compare two image directories' config kinds and effective defaults",
		Long:    "Compare schemas by group and kind. Check saved YAML documents independently against each image. Review CEL and references separately with full config validation. No document is rewritten.",
		Example: "  chalkbuild compare --check ./previous ./result examples/node.yaml",
		Args:    cli.MinimumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			previous, err := schema.LoadSchemas(filepath.Join(args[0], "schemas"))
			if err != nil {
				return fmt.Errorf("previous image: %w", err)
			}
			candidate, err := schema.LoadSchemas(filepath.Join(args[1], "schemas"))
			if err != nil {
				return fmt.Errorf("candidate image: %w", err)
			}
			changes, err := kinddiff.Compare(previous, candidate)
			if err != nil {
				return err
			}
			examples := []kinddiff.Example{}
			for _, path := range args[2:] {
				docs, err := readExamples(path)
				if err != nil {
					return err
				}
				for i, d := range docs {
					examples = append(examples, kinddiff.Evaluate(previous, candidate, fmt.Sprintf("%s#%d", path, i+1), d))
				}
			}
			out := cmd.OutOrStdout()
			if asJSON {
				if err := json.NewEncoder(out).Encode(struct {
					Changes  []kinddiff.Change  `json:"changes"`
					Examples []kinddiff.Example `json:"examples"`
				}{changes, examples}); err != nil {
					return err
				}
			} else {
				fmt.Fprintf(out, "Contract changes %d, saved documents %d\n", len(changes), len(examples))
				for _, c := range changes {
					fmt.Fprintf(out, "%s %s %s %s. %s\n", c.Severity, c.Kind, c.Path, c.Change, c.Guidance)
				}
				for _, e := range examples {
					fmt.Fprintf(out, "%q %q previousValid=%t candidateValid=%t changed=%v\n", e.Source, e.Kind, e.PreviousValid, e.CandidateValid, e.Changed)
				}
			}
			if check {
				for _, c := range changes {
					if c.Severity == kinddiff.Unverified {
						return errors.New("cannot establish compatibility of changed patterns or formats")
					}
					if c.Severity == kinddiff.Breaking {
						return errors.New("breaking kind changes require migration")
					}
				}
				for _, e := range examples {
					if !e.PreviousValid || !e.CandidateValid || len(e.Changed) > 0 {
						return errors.New("saved documents must validate and retain effective values on both images")
					}
				}
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&check, "check", false, "Fail on breaking changes, unverified patterns or formats, rejected examples or changed effective values")
	cmd.Flags().BoolVar(&asJSON, "json", false, "Write the report as JSON")
	return cmd
}

func readExamples(path string) ([]config.Document, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	docs, err := config.Parse(file)
	if err != nil || len(docs) == 0 {
		return nil, fmt.Errorf("%q: expected valid nonempty config documents", path)
	}
	return docs, nil
}
