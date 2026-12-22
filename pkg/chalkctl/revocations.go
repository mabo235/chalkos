package chalkctl

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/chalkos-dev/chalkos/pkg/chalkctl/flavor"
	"github.com/chalkos-dev/chalkos/pkg/clustersecrets"
	"github.com/chalkos-dev/chalkos/pkg/sdk/runsetup"
)

// moveCutoff moves the cutoff of the revoked node t past a certificate issued at issued, and prints
// a note. It changes the secrets file. With --ignore-revoked a revoked node gets a new certificate,
// and moving the cutoff keeps it revoked. The returned secrets are those now in the file; the
// delivery must use their trust bundle.
func (a *app) moveCutoff(ctx context.Context, sf flavor.SecretsFlags, t *target, issued time.Time) (clustersecrets.Secrets, error) {
	path, err := a.secretsPath(ctx, sf)
	if err != nil {
		return clustersecrets.Secrets{}, err
	}
	if path == "-" {
		return clustersecrets.Secrets{}, fmt.Errorf("%s is revoked, and the certificate it would get moves its cutoff, which the secrets file from standard input can't be written back with; name the file with --secrets", t.name)
	}
	var e clustersecrets.Revocation
	moved := false
	s, err := a.updateSecrets(ctx, sf, func(s *clustersecrets.Secrets) error {
		e, moved, err = s.MoveCutoff(t.name, issued)
		if err == nil && !moved {
			return errUnchanged
		}
		return err
	})
	if err != nil {
		return s, err
	}
	// Keep the secrets that were read back, even if another command had already moved the cutoff.
	// Their lists are the ones to push and deliver.
	t.secrets = s
	if t.creds.secrets != nil {
		*t.creds.secrets = s
	}
	if moved {
		fmt.Fprintf(a.stderr, "chalkctl: %s stays revoked: its cutoff moves to %s, past the certificate it gets (trust generation %d)\n",
			t.name, e.IssuedBefore.UTC().Format(time.RFC3339), s.TrustGeneration)
	}
	return s, nil
}

// sayPushed prints the result of pushing a trust bundle.
func (a *app) sayPushed(r runsetup.PushReport) {
	for _, line := range r.Lines() {
		fmt.Fprintln(a.stdout, line)
	}
}

// clearPending removes names from the cluster's pending revocations in the secrets file.
func (a *app) clearPending(ctx context.Context, sf flavor.SecretsFlags, s nodeSet, names []string) error {
	path, err := a.secretsPath(ctx, sf)
	if err != nil {
		return err
	}
	if path == "-" {
		return errors.New("the secrets file from standard input can't be written back")
	}
	secrets, err := a.updateSecrets(context.WithoutCancel(ctx), sf, func(secrets *clustersecrets.Secrets) error {
		changed := false
		for _, name := range names {
			changed = secrets.ClearPending(name) || changed
		}
		if !changed {
			return errUnchanged
		}
		return nil
	})
	if err != nil {
		return err
	}
	*s.creds.secrets = secrets
	return nil
}

// errUnchanged is returned by a change that has nothing to do. updateSecretsFile then writes
// nothing.
var errUnchanged = errors.New("the secrets file is unchanged")

// updateSecrets changes the secrets file of sf in place, see updateSecretsFile.
func (a *app) updateSecrets(ctx context.Context, sf flavor.SecretsFlags, change func(s *clustersecrets.Secrets) error) (clustersecrets.Secrets, error) {
	file, err := a.openSecretsPerWrite(ctx, sf, changeFlags{})
	if err != nil {
		return clustersecrets.Secrets{}, err
	}
	defer file.Close()
	return a.updateSecretsFile(ctx, file, change)
}

// updateSecretsFile applies change to the secrets file and returns the file's secrets afterwards.
// It locks the file only for this write and reads it again first, because a rotation of another
// cluster may have written it in the meantime. The file must come from openSecretsPerWrite. If
// change returns errUnchanged, nothing is written.
//
// change runs twice. The first run works on the file as it is now, read without the lock; this is
// safe because writes replace the file atomically. If that run returns errUnchanged or another
// error, the file is neither locked nor written. A command that changes nothing therefore also
// works with a read-only file, such as one in the Nix store. Otherwise change runs again under the
// lock.
func (a *app) updateSecretsFile(ctx context.Context, file *secretsFile, change func(s *clustersecrets.Secrets) error) (clustersecrets.Secrets, error) {
	if file.perWrite {
		data, err := os.ReadFile(file.path)
		if err != nil {
			return file.secrets, fmt.Errorf("read the secrets file: %w", err)
		}
		s, err := (&fileStore{a: a, ctx: ctx, file: file}).codec(ctx).Decode(data)
		if err != nil {
			return file.secrets, err
		}
		if err := change(&s); errors.Is(err, errUnchanged) {
			return s, nil
		} else if err != nil {
			return file.secrets, err
		}
	}
	var unchanged clustersecrets.Secrets
	err := (&fileStore{a: a, ctx: ctx, file: file}).write(ctx, func(s *clustersecrets.Secrets) error {
		err := change(s)
		if errors.Is(err, errUnchanged) {
			unchanged = *s
		}
		return err
	})
	if errors.Is(err, errUnchanged) {
		return unchanged, nil
	}
	return file.secrets, err
}
