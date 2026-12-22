package chalkctl

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"

	"github.com/spf13/pflag"

	nodev1 "github.com/chalkos-dev/chalkos/pkg/api/node/v1"
	"github.com/chalkos-dev/chalkos/pkg/clustersecrets"
	"github.com/chalkos-dev/chalkos/pkg/sdk/deliver"
	"github.com/chalkos-dev/chalkos/pkg/storage"
)

// fallbackSecret returns the secret for the second keyslot of the node's encrypted volumes. This is
// the node's derived recovery key or the operator's password. A password typed on the terminal is
// asked for twice.
func (a *app) fallbackSecret(ctx context.Context, t *target, fallback, passwordFile string) (string, error) {
	switch fallback {
	case storage.FallbackNone:
		return "", nil
	case storage.FallbackRecoveryKey:
		if t.creds.secrets == nil {
			return "", fmt.Errorf("node %s unlocks with its recovery key when its TPM fails, which only the secrets file gives; pass --secrets", t.name)
		}
		return clustersecrets.RecoveryKey(t.secrets.RecoverySecret, t.name)
	case storage.FallbackPassword:
		return a.password(ctx, t, passwordFile)
	}
	return "", fmt.Errorf("node %s has the unknown fallback %q", t.name, fallback)
}

// password returns the password that unlocks the node when its TPM fails. It is the content of
// passwordFile, or else what the operator types twice on the terminal.
func (a *app) password(ctx context.Context, t *target, passwordFile string) (string, error) {
	if passwordFile == "" {
		return a.askPassword(ctx, t.name)
	}
	data, err := os.ReadFile(passwordFile)
	if err != nil {
		return "", err
	}
	// Remove only one final line ending, LF or CRLF. Everything else belongs to the password.
	password := strings.TrimSuffix(strings.TrimSuffix(string(data), "\n"), "\r")
	if password == "" {
		return "", fmt.Errorf("%s is empty", passwordFile)
	}
	return password, nil
}

func (a *app) askPassword(ctx context.Context, node string) (string, error) {
	read := func(prompt string) (string, error) {
		p, err := a.readSecret(ctx, prompt)
		if errors.Is(err, errNoTerminal) {
			return "", fmt.Errorf("node %s unlocks with a password when its TPM fails and there is no terminal to ask for it; pass --password-file", node)
		}
		return string(p), err
	}
	password, err := read(fmt.Sprintf("Password that unlocks %s when its TPM fails: ", node))
	if err != nil {
		return "", err
	}
	if password == "" {
		return "", errors.New("the password is empty")
	}
	again, err := read("Repeat the password: ")
	if err != nil {
		return "", err
	}
	if again != password {
		return "", errors.New("the passwords differ")
	}
	return password, nil
}

// fallbackOf returns the fallback secret if delivering the config would enroll it, or else an empty
// string. The secret is enrolled on an encrypted volume that is missing from the node's status st,
// and on the volume that reset recreates. section is the storage section of the new config.
//
// A password typed on the terminal is asked for twice, because the node can check it only against
// an existing fallback keyslot.
func (a *app) fallbackOf(ctx context.Context, st *nodev1.StatusResponse, t *target, section storage.Section, passwordFile, reset string) (string, error) {
	var existing []string
	for _, v := range st.Volumes {
		existing = append(existing, v.Name)
	}
	if !fallbackNeeded(section, existing, reset) {
		return "", nil
	}
	return a.fallbackSecret(ctx, t, section.Fallback, passwordFile)
}

// fallbackNeeded is a short name for deliver.FallbackNeeded.
var fallbackNeeded = deliver.FallbackNeeded

func registerPasswordFile(fs *pflag.FlagSet, p *string) {
	fs.StringVar(p, "password-file", "", "file holding the password of a node whose fallback is a password")
}

// prompting allows only one password prompt at a time when config is delivered to several nodes at
// once. Each password and its confirmation then stay together.
var prompting sync.Mutex

// fallbackGiver returns a function that gives the SDK's front ends a node's fallback secret. This
// is the recovery key from the secrets file, or the password from passwordFile or the terminal. The
// terminal asks for one node at a time.
func (a *app) fallbackGiver(s nodeSet, passwordFile string) deliver.Fallback {
	return func(ctx context.Context, node, fallback string) (string, error) {
		t, err := s.target(node)
		if err != nil {
			return "", err
		}
		if passwordFile == "" {
			prompting.Lock()
			defer prompting.Unlock()
		}
		return a.fallbackSecret(ctx, t, fallback, passwordFile)
	}
}
