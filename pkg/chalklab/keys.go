package chalklab

import (
	"context"
	"fmt"
	"path/filepath"

	"github.com/chalkos-dev/chalkos/pkg/secureboot"
)

// createKeys creates the lab's Secure Boot test keys PK, KEK and db in dir, like chalkctl
// secureboot new. Only the owner can read them. It also creates a firmware variable store from
// templateVars with the keys enrolled and Secure Boot on.
func (a *app) createKeys(ctx context.Context, dir, labName, templateVars string) error {
	if err := secureboot.NewKeys(dir, "chalklab "+labName); err != nil {
		return err
	}
	keys, err := secureboot.LoadKeys(dir)
	if err != nil {
		return err
	}
	owner := secureboot.GUIDString(keys.Owner)
	if _, err := a.output(ctx, "virt-fw-vars", "--loglevel", "warning", "--input", templateVars, "--output", filepath.Join(dir, "OVMF_VARS.fd"),
		"--set-pk", owner, filepath.Join(dir, "PK.crt"),
		"--add-kek", owner, filepath.Join(dir, "KEK.crt"),
		"--add-db", owner, filepath.Join(dir, "db.crt"),
		"--secure-boot"); err != nil {
		return fmt.Errorf("enroll the lab's keys: %w", err)
	}
	return nil
}
