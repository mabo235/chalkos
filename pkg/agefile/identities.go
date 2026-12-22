package agefile

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"filippo.io/age"
	"filippo.io/age/agessh"
	"filippo.io/age/plugin"
	"github.com/google/shlex"
)

// The environment variables SOPS reads its age identities from.
const (
	KeyEnv        = "SOPS_AGE_KEY"
	KeyCmdEnv     = "SOPS_AGE_KEY_CMD"
	KeyFileEnv    = "SOPS_AGE_KEY_FILE"
	SSHKeyFileEnv = "SOPS_AGE_SSH_PRIVATE_KEY_FILE"
	SSHKeyCmdEnv  = "SOPS_AGE_SSH_PRIVATE_KEY_CMD"
)

// Lookup finds age identities, either in given files or in the places where SOPS looks for them.
type Lookup struct {
	// UI talks to the user for age plugins.
	UI *plugin.ClientUI
	// Passphrase asks for the passphrase of the encrypted SSH key in file.
	Passphrase func(ctx context.Context, file string) SSHPassphrase
	// Warn is called for each source that yields no identity. The lookup then continues with the
	// next source.
	Warn func(error)
	// Opened, when set, is called with each identity file before it is parsed.
	Opened func(file string)
	// Legacy, when set, is called each time an X25519 or SSH key decrypts a file, because these are
	// not post-quantum.
	Legacy func(warning string)
}

// File parses an identity file: age identities, one per line, or an SSH private key. Its errors
// contain the file name but never its contents.
func (l Lookup) File(ctx context.Context, file string) ([]age.Identity, error) {
	data, err := os.ReadFile(file)
	if err != nil {
		return nil, err
	}
	if l.Opened != nil {
		l.Opened(file)
	}
	ids, err := ParseIdentities(data, l.UI, l.passphrase(ctx, file), func() ([]byte, error) { return os.ReadFile(file + ".pub") })
	if err != nil {
		return nil, fmt.Errorf("identity %s: %w", file, err)
	}
	return l.markLegacy(file, ids), nil
}

// markLegacy wraps the identities in ids that are not post-quantum, so that each decryption with
// one of them warns. source is where the identities came from.
//
// chalkos no longer encrypts to X25519 and SSH identities. They still decrypt for one more release,
// so that operators can move their secrets to post-quantum keys. Remove them in the next release.
func (l Lookup) markLegacy(source string, ids []age.Identity) []age.Identity {
	if l.Legacy == nil {
		return ids
	}
	for n, id := range ids {
		var kind string
		switch id.(type) {
		case *age.X25519Identity:
			kind = "an X25519"
		case *agessh.Ed25519Identity, *agessh.RSAIdentity, *agessh.EncryptedSSHIdentity:
			kind = "an SSH"
		default:
			continue
		}
		warning := fmt.Sprintf("%s: decrypted with %s identity, which is not post-quantum and stops decrypting in the next chalkos release; move the secrets to a post-quantum key, as %s shows", source, kind, MigrationDoc)
		ids[n] = legacyIdentity{Identity: id, used: func() { l.Legacy(warning) }}
	}
	return ids
}

// legacyIdentity wraps an identity that is not post-quantum and calls used after each successful
// decryption.
type legacyIdentity struct {
	age.Identity
	used func()
}

func (i legacyIdentity) Unwrap(stanzas []*age.Stanza) ([]byte, error) {
	key, err := i.Identity.Unwrap(stanzas)
	if err == nil {
		i.used()
	}
	return key, err
}

// Identities returns the identities of all the files, and fails if one does not load. When files is
// empty, it reads every place where SOPS v3.13 looks for age identities:
//
//   - SOPS_AGE_KEY: identities, separated by whitespace or newlines;
//   - SOPS_AGE_KEY_CMD: a command whose output is identities. It is split into words like a shell
//     command but does not run in a shell;
//   - SOPS_AGE_KEY_FILE: an identity file;
//   - sops/age/keys.txt in the user config directory;
//   - SOPS_AGE_SSH_PRIVATE_KEY_FILE: an SSH private key;
//   - SOPS_AGE_SSH_PRIVATE_KEY_CMD: a command whose output is an unencrypted SSH private key;
//   - ~/.ssh/id_ed25519 and ~/.ssh/id_rsa.
//
// The identities of all sources are combined. As in SOPS, a source that fails or has no identity is
// reported to Warn and skipped. The lookup fails only when no identity was found, with an error
// that lists the errors of the sources. A default file that does not exist is skipped silently.
//
// Cancelling ctx stops the commands. Their standard error goes to the user's. Unlike in SOPS, the
// commands do not get SOPS_AGE_RECIPIENT, because an age file does not name its recipients.
func (l Lookup) Identities(ctx context.Context, files []string) ([]age.Identity, error) {
	var ids []age.Identity
	if len(files) > 0 {
		for _, f := range files {
			parsed, err := l.File(ctx, f)
			if err != nil {
				return nil, err
			}
			ids = append(ids, parsed...)
		}
		return ids, nil
	}
	var errs []error
	add := func(source string, parsed []age.Identity, err error) {
		ids = append(ids, parsed...)
		if err == nil {
			return
		}
		if source != "" {
			err = fmt.Errorf("%s: %w", source, err)
		}
		errs = append(errs, err)
		if l.Warn != nil {
			l.Warn(err)
		}
	}
	command := func(source, command string, ui *plugin.ClientUI) {
		out, err := run(ctx, command)
		if err != nil {
			add(source, nil, err)
			return
		}
		parsed, err := ParseIdentities(out, ui, nil, nil)
		add(source, l.markLegacy(source, parsed), err)
	}
	if v := os.Getenv(KeyEnv); v != "" {
		parsed, err := ParseIdentities(splitWords(v), l.UI, nil, nil)
		add(KeyEnv, l.markLegacy(KeyEnv, parsed), err)
	}
	if v := os.Getenv(KeyCmdEnv); v != "" {
		command(KeyCmdEnv, v, l.UI)
	}
	if v := os.Getenv(KeyFileEnv); v != "" {
		parsed, err := l.File(ctx, v)
		add(KeyFileEnv, parsed, err)
	}
	defaultFile := func(file string) {
		if _, err := os.Stat(file); errors.Is(err, fs.ErrNotExist) {
			return
		}
		// age may be unable to use a default key, such as an encrypted SSH key in the old format
		// without its .pub file. That is only a warning, because another key may still decrypt the
		// file.
		parsed, err := l.File(ctx, file)
		add("", parsed, err)
	}
	if dir, err := configDir(); err == nil {
		defaultFile(filepath.Join(dir, "sops", "age", "keys.txt"))
	}
	if v := os.Getenv(SSHKeyFileEnv); v != "" {
		parsed, err := l.File(ctx, v)
		add(SSHKeyFileEnv, parsed, err)
	}
	if v := os.Getenv(SSHKeyCmdEnv); v != "" {
		command(SSHKeyCmdEnv, v, nil)
	}
	if home, err := os.UserHomeDir(); err == nil {
		defaultFile(filepath.Join(home, ".ssh", "id_ed25519"))
		defaultFile(filepath.Join(home, ".ssh", "id_rsa"))
	}
	if len(ids) == 0 {
		err := fmt.Errorf("no usable age identity was found; pass --identity, or set one up where SOPS finds it, such as with %s", KeyFileEnv)
		if len(errs) > 0 {
			return nil, fmt.Errorf("%w:\n%w", err, errors.Join(errs...))
		}
		return nil, err
	}
	return ids, nil
}

func (l Lookup) passphrase(ctx context.Context, file string) SSHPassphrase {
	if l.Passphrase == nil {
		return nil
	}
	return l.Passphrase(ctx, file)
}

// configDir is the user config directory as SOPS finds it: os.UserConfigDir, except that
// XDG_CONFIG_HOME applies on macOS too.
func configDir() (string, error) {
	if dir := os.Getenv("XDG_CONFIG_HOME"); dir != "" && runtime.GOOS == "darwin" {
		return dir, nil
	}
	return os.UserConfigDir()
}

// splitWords puts each whitespace-separated word of SOPS_AGE_KEY on its own line and skips comment
// lines. SOPS allows several identities on one line there.
func splitWords(s string) []byte {
	var out bytes.Buffer
	for line := range strings.Lines(s) {
		if strings.HasPrefix(line, "#") {
			continue
		}
		for _, w := range strings.Fields(line) {
			out.WriteString(w + "\n")
		}
	}
	return out.Bytes()
}

// run splits the command into words as SOPS does, runs it and returns its output. The command
// writes its standard error to the user's, so that it can ask for something. Cancelling ctx kills
// it.
func run(ctx context.Context, command string) ([]byte, error) {
	args, err := shlex.Split(command)
	if err != nil {
		return nil, fmt.Errorf("split the command: %w", err)
	}
	if len(args) == 0 {
		return nil, errors.New("the command is empty")
	}
	cmd := exec.CommandContext(ctx, args[0], args[1:]...)
	cmd.Stderr = os.Stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("run %s: %w", args[0], err)
	}
	return out, nil
}
