package chalkctl

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	"filippo.io/age"
	"go.yaml.in/yaml/v4"

	"github.com/chalkos-dev/chalkos/pkg/agefile"
	"github.com/chalkos-dev/chalkos/pkg/clustersecrets"
	"github.com/chalkos-dev/chalkos/pkg/sdk/secretsource"
)

type secretSource struct {
	provider string
	path     string
	pointer  string
	// inferred is set if the provider was derived from the file name instead of a provider URI.
	inferred bool
}

func clusterSecretsSource(input string) (secretSource, error) {
	source, err := parseSecretSource(input, "", false)
	if err == nil && source.pointer != "" {
		return secretSource{}, errors.New("--secrets requires a dedicated cluster secrets file; selectors are only for Secret documents")
	}
	return source, err
}

var providerPrefix = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9+.-]*://`)

func parseSecretSource(input, base string, requireURI bool) (secretSource, error) {
	var source secretSource
	if prefix := providerPrefix.FindString(input); prefix != "" {
		source.provider = strings.ToLower(strings.TrimSuffix(prefix, "://"))
		switch source.provider {
		case "file", "sops", "age":
		default:
			return secretSource{}, fmt.Errorf("unknown secrets provider %q", source.provider)
		}
		rawPath, fragment, _ := strings.Cut(input[len(prefix):], "#")
		path, err := url.PathUnescape(rawPath)
		if err != nil || path == "" || strings.Contains(rawPath, "?") || strings.ContainsRune(path, 0) {
			return secretSource{}, errors.New("invalid local path in secrets source URI")
		}
		pointer, err := url.PathUnescape(fragment)
		if err != nil || (pointer != "" && !strings.HasPrefix(pointer, "/")) {
			return secretSource{}, errors.New("the fragment in a secrets source URI must be a JSON Pointer")
		}
		source.path, source.pointer = path, pointer
	} else {
		if requireURI {
			return secretSource{}, errors.New("a Secret source must use a provider URI such as file://, sops:// or age://")
		}
		if input == "-" {
			return secretSource{path: "-"}, nil
		}
		source.path, source.inferred = input, true
		switch name := filepath.Base(input); {
		case strings.HasSuffix(name, ".age"):
			source.provider = "age"
		case strings.Contains(name, ".enc.") && !strings.HasSuffix(name, ".enc."):
			source.provider = "sops"
		default:
			source.provider = "file"
		}
	}
	if !filepath.IsAbs(source.path) {
		source.path = filepath.Join(base, source.path)
	}
	path, err := filepath.Abs(source.path)
	if err != nil {
		return secretSource{}, err
	}
	source.path = path
	return source, nil
}

// secretSources caches file reads and decryptions, so that all nodes and consumers in one command
// see the same data.
type secretSources struct {
	ctx        context.Context
	app        *app
	identities []string
	mu         sync.Mutex
	files      map[secretSource][]byte
	// stdinData is standard input as read, and stdinPlain is its plaintext. Both are nil until
	// read.
	stdinData, stdinPlain []byte
}

type secretSourcesKey struct{}

func sourcesIn(ctx context.Context) *secretSources {
	sources, _ := ctx.Value(secretSourcesKey{}).(*secretSources)
	return sources
}

func (s *secretSources) read(source secretSource) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := secretSource{provider: source.provider, path: source.path, inferred: source.inferred}
	if data, ok := s.files[key]; ok {
		return data, nil
	}
	var data []byte
	var err error
	if source.provider == "sops" {
		data, err = runSOPS(s.ctx, s.app.stderr, nil, "decrypt", source.path)
		if err != nil {
			return nil, err
		}
	} else {
		data, err = os.ReadFile(source.path)
		if err != nil {
			return nil, err
		}
		format, _ := clustersecrets.DetectFormat(data)
		encrypted := format == clustersecrets.FormatAge || format == clustersecrets.FormatArmoredAge
		if !encrypted {
			s.app.warnReadable(source.path, "secrets")
		}
		switch {
		case source.provider == "file" && encrypted && !source.inferred:
			return nil, errors.New("the file is age-encrypted; name it with age://")
		case source.provider == "age" || encrypted:
			// For a file named on the command line, the content decides whether it is encrypted,
			// not the file name.
			data, err = agefile.Decrypt(data, func() ([]age.Identity, error) {
				return s.app.ageIdentities(s.ctx, s.identities)
			})
			if err != nil {
				return nil, err
			}
		}
	}
	if s.files == nil {
		s.files = make(map[secretSource][]byte)
	}
	s.files[key] = data
	return data, nil
}

// runSOPS runs sops with input on its standard input and returns its standard output, which may
// contain plaintext. sops's own messages, such as why it could not decrypt, go to stderr.
func runSOPS(ctx context.Context, stderr io.Writer, input []byte, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "sops", args...)
	if input != nil {
		cmd.Stdin = bytes.NewReader(input)
	}
	cmd.Stderr = stderr
	data, err := cmd.Output()
	if errors.Is(err, exec.ErrNotFound) {
		return nil, errors.New("the sops provider requires sops on PATH")
	}
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		return nil, fmt.Errorf("sops %s failed: %w; its messages are above", args[0], err)
	}
	return data, nil
}

func selectSecret(data []byte, pointer string) (*yaml.Node, error) {
	// Load refuses a stream of more than one document.
	var doc yaml.Node
	if yaml.Load(data, &doc) != nil || len(doc.Content) != 1 {
		return nil, errors.New("a secret selector requires a single YAML or JSON document")
	}
	node := doc.Content[0]
	if pointer == "" {
		return node, nil
	}
	for _, part := range strings.Split(strings.TrimPrefix(pointer, "/"), "/") {
		for index := 0; index < len(part); index++ {
			if part[index] == '~' {
				index++
				if index == len(part) || (part[index] != '0' && part[index] != '1') {
					return nil, errors.New("invalid JSON Pointer escape")
				}
			}
		}
		key := strings.ReplaceAll(strings.ReplaceAll(part, "~1", "/"), "~0", "~")
		var next *yaml.Node
		switch node.Kind {
		case yaml.MappingNode:
			for index := 0; index < len(node.Content); index += 2 {
				k := node.Content[index]
				if k.Tag == "!!str" && k.Value == key {
					if next != nil {
						return nil, errors.New("secret selector matches a duplicate key")
					}
					next = node.Content[index+1]
				}
			}
		case yaml.SequenceNode:
			index, err := strconv.Atoi(key)
			if err == nil && index >= 0 && index < len(node.Content) && strconv.Itoa(index) == key {
				next = node.Content[index]
			}
		}
		if next == nil {
			return nil, errors.New("secret selector does not match a value")
		}
		node = next
	}
	return node, nil
}

func (s *secretSources) secretValue(value, base string) (string, error) {
	source, err := parseSecretSource(value, base, true)
	if err != nil {
		return "", err
	}
	data, err := s.read(source)
	if err != nil {
		return "", err
	}
	if source.pointer == "" {
		if !utf8.Valid(data) {
			return "", errors.New("the secret source is not UTF-8 text")
		}
		return string(data), nil
	}
	node, err := selectSecret(data, source.pointer)
	if err != nil {
		return "", err
	}
	if node.Kind != yaml.ScalarNode || node.Tag != "!!str" {
		return "", errors.New("the secret selector must resolve to a string")
	}
	return node.Value, nil
}

func (s *secretSources) bundle(source secretSource) (clustersecrets.Secrets, error) {
	data, err := s.read(source)
	if err != nil {
		return clustersecrets.Secrets{}, err
	}
	data, err = clusterBundleJSON(data)
	if err != nil {
		return clustersecrets.Secrets{}, err
	}
	return clustersecrets.ReadJSON(data)
}

func clusterBundleJSON(data []byte) ([]byte, error) {
	if json.Valid(data) {
		return data, nil
	}
	node, err := selectSecret(data, "")
	if err != nil {
		return nil, err
	}
	if node.Kind != yaml.MappingNode {
		return nil, errors.New("the cluster bundle must be an object")
	}
	var value map[string]any
	if node.Load(&value) != nil {
		return nil, errors.New("cannot decode the cluster bundle")
	}
	data, err = json.Marshal(value)
	if err != nil {
		return nil, errors.New("cannot decode the cluster bundle")
	}
	return data, nil
}

var _ secretsource.Resolver = (*secretSources)(nil)

// Value reads the secret at uri. A relative path is resolved against the directory of file.
func (s *secretSources) Value(uri, file string) (string, error) {
	return s.secretValue(uri, filepath.Dir(file))
}

// Placeholder reports whether uri is a sops:// or age:// source. Commands that do not decrypt use a
// placeholder for it.
func (s *secretSources) Placeholder(uri string) bool {
	source, err := parseSecretSource(uri, "", true)
	return err == nil && source.provider != "file"
}

// resolverIn returns the command's secret sources as a secretsource.Resolver. If there are none it
// returns an untyped nil, not a nil *secretSources, so that secretsource.Resolve refuses a Secret's
// sources.
func resolverIn(ctx context.Context) secretsource.Resolver {
	if s := sourcesIn(ctx); s != nil {
		return s
	}
	return nil
}

// stdin reads standard input from in and returns it both as read (data) and as plaintext (plain).
// If data is not age-encrypted, plain is the same as data, whatever it contains.
//
// The input is read and decrypted only once for each command. A command may need the secrets file
// twice, for example to check it and then to reach the nodes. It gets the same bytes both times and
// the user is asked for a key only once. With a nil receiver nothing is cached.
func (s *secretSources) stdin(in io.Reader, identities func() ([]age.Identity, error)) (data, plain []byte, err error) {
	if s == nil {
		if data, err = io.ReadAll(in); err != nil {
			return nil, nil, err
		}
		plain, err = plaintext(data, identities)
		return data, plain, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stdinData == nil {
		if s.stdinData, err = io.ReadAll(in); err != nil {
			return nil, nil, err
		}
	}
	if s.stdinPlain == nil {
		if s.stdinPlain, err = plaintext(s.stdinData, identities); err != nil {
			return nil, nil, err
		}
	}
	return s.stdinData, s.stdinPlain, nil
}

// plaintext decrypts data with identities if it is age-encrypted. Otherwise it returns data
// unchanged.
func plaintext(data []byte, identities func() ([]age.Identity, error)) ([]byte, error) {
	if format, err := clustersecrets.DetectFormat(data); err != nil || format == clustersecrets.FormatJSON {
		return data, nil
	}
	return agefile.Decrypt(data, identities)
}
