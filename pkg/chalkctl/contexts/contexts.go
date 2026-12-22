// Package contexts reads and writes chalkctl's contexts. These are named entries in the user's
// config file, $XDG_CONFIG_HOME/chalkos/config.yaml. Each entry says which cluster files, cluster,
// and client file or secrets file a command uses. The config file contains names and paths, never
// key material. The client files chalkctl writes for contexts are beside it, at
// clients/<context>.json.
//
// chalkctl and chalklab share this package, so that both use the same format and file modes.
package contexts

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"go.yaml.in/yaml/v4"

	"github.com/chalkos-dev/chalkos/pkg/atomicfile"
)

const (
	// Version is the version of the config file this package reads and writes.
	Version = 1
	// Env is the environment variable that selects the context of a shell.
	Env = "CHALKOSCONTEXT"
	// FileName is the config file's name in its directory.
	FileName = "config.yaml"
	// ClientsDir is the directory beside the config file for the client files chalkctl writes for
	// contexts.
	ClientsDir = "clients"
)

// Context selects a cluster in some cluster files and the credentials for it. Every field may be
// empty.
type Context struct {
	// File is the absolute path of the cluster files, which are a file or a folder.
	File string `yaml:"file,omitempty" json:"file,omitempty"`
	// Cluster is the name of the cluster in those files.
	Cluster string `yaml:"cluster,omitempty" json:"cluster,omitempty"`
	// Client is the path of a client file. A relative path starts at the config file's directory.
	Client string `yaml:"client,omitempty" json:"client,omitempty"`
	// Secrets is a secrets file or provider URI, like chalkctl's --secrets, except that "-" is not
	// allowed.
	Secrets string `yaml:"secrets,omitempty" json:"secrets,omitempty"`
}

// Config is the config file: the contexts by name, and the current context.
type Config struct {
	Version int `yaml:"version"`
	// Current is the context in effect unless --context or $CHALKOSCONTEXT selects another.
	Current  string              `yaml:"current,omitempty"`
	Contexts map[string]*Context `yaml:"contexts,omitempty"`

	dir string
}

// namePattern matches the valid names of contexts.
var namePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]*$`)

// ValidName returns an error if name is not a valid context name.
func ValidName(name string) error {
	if !namePattern.MatchString(name) {
		return fmt.Errorf("%q is no context name: use lowercase letters, digits, dots and dashes, starting with a letter or digit", name)
	}
	return nil
}

// Dir returns the directory of the config file: $XDG_CONFIG_HOME/chalkos, or else
// ~/.config/chalkos. It is empty when neither is known.
func Dir() string {
	if x := os.Getenv("XDG_CONFIG_HOME"); x != "" {
		return filepath.Join(x, "chalkos")
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return filepath.Join(home, ".config", "chalkos")
	}
	return ""
}

// Load reads the config file in dir. If the file is missing, it returns an empty config, and Save
// creates the file.
func Load(dir string) (*Config, error) {
	c := &Config{Version: Version, dir: dir}
	if dir == "" {
		return c, nil
	}
	data, err := os.ReadFile(c.Path())
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return c, nil
	case err != nil:
		return nil, err
	}
	if err := c.decode(data); err != nil {
		return nil, fmt.Errorf("%s: %w", c.Path(), err)
	}
	return c, nil
}

func (c *Config) decode(data []byte) error {
	var version struct {
		Version int `yaml:"version"`
	}
	if err := yaml.Load(data, &version); err != nil {
		return err
	}
	if version.Version != Version {
		return fmt.Errorf("version %d is not supported (want %d); write the file again with chalkctl context set", version.Version, Version)
	}
	if err := yaml.Load(data, c, yaml.WithKnownFields(), yaml.WithUniqueKeys(), yaml.WithSingleDocument()); err != nil {
		return err
	}
	for _, name := range c.Names() {
		if err := ValidName(name); err != nil {
			return err
		}
		if c.Contexts[name] == nil {
			c.Contexts[name] = &Context{}
		}
		if err := c.Contexts[name].check(); err != nil {
			return fmt.Errorf("context %s: %w", name, err)
		}
	}
	if c.Current != "" && c.Contexts[c.Current] == nil {
		return fmt.Errorf("current names the context %s, which the file does not hold", c.Current)
	}
	return nil
}

// check returns an error for a context chalkctl could not use.
func (x *Context) check() error {
	if x.Secrets == "-" {
		return errors.New("secrets can't be -: a later command can't read standard input in its place")
	}
	if x.File != "" && !filepath.IsAbs(x.File) {
		return fmt.Errorf("file %s is not an absolute path", x.File)
	}
	return nil
}

// Dir returns the directory of the config file.
func (c *Config) Dir() string { return c.dir }

// Path returns the path of the config file.
func (c *Config) Path() string { return filepath.Join(c.dir, FileName) }

// Names returns the names of the contexts, sorted.
func (c *Config) Names() []string { return slices.Sorted(maps.Keys(c.Contexts)) }

// Get returns the context with the name, or an error if the file has none.
func (c *Config) Get(name string) (*Context, error) {
	x := c.Contexts[name]
	if x == nil {
		return nil, fmt.Errorf("context %s does not exist; chalkctl context list shows the contexts", name)
	}
	return x, nil
}

// Set creates or replaces the context with the name. The first context in the file becomes the
// current one.
func (c *Config) Set(name string, x Context) error {
	if err := ValidName(name); err != nil {
		return err
	}
	if err := x.check(); err != nil {
		return fmt.Errorf("context %s: %w", name, err)
	}
	if c.Contexts == nil {
		c.Contexts = map[string]*Context{}
	}
	if len(c.Contexts) == 0 && c.Current == "" {
		c.Current = name
	}
	c.Contexts[name] = &x
	return nil
}

// Delete removes the context with the name. It also deletes the client file the context owns and
// returns its path, or an empty string if there is none. Deleting the current context clears
// Current. The config file itself changes only at Save.
func (c *Config) Delete(name string) (string, error) {
	x, err := c.Get(name)
	if err != nil {
		return "", err
	}
	delete(c.Contexts, name)
	if c.Current == name {
		c.Current = ""
	}
	if x.Client == "" || !c.Owned(x.Client) {
		return "", nil
	}
	path := c.ClientPath(x.Client)
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	return path, nil
}

// ClientPath returns the absolute path of a context's client file. A relative path starts at the
// config file's directory.
func (c *Config) ClientPath(client string) string {
	if client == "" || filepath.IsAbs(client) {
		return client
	}
	return filepath.Join(c.dir, client)
}

// Owned reports whether chalkctl wrote the client file for a context, under clients/. Such a file
// is deleted with its context.
func (c *Config) Owned(client string) bool {
	rel, err := filepath.Rel(filepath.Join(c.dir, ClientsDir), c.ClientPath(client))
	return err == nil && rel != "." && !strings.HasPrefix(rel, "..") && !strings.Contains(rel, string(filepath.Separator))
}

// OwnedClient returns the path of the client file chalkctl writes for the context with the name. It
// is relative to the config file's directory, like Context.Client.
func OwnedClient(name string) string { return filepath.Join(ClientsDir, name+".json") }

// WriteClient writes data to the client file chalkctl keeps for the context with the name. The file
// has mode 0600, and new directories get mode 0700. It returns the path for Context.Client,
// relative to the config file's directory.
func (c *Config) WriteClient(name string, data []byte) (string, error) {
	if err := ValidName(name); err != nil {
		return "", err
	}
	if c.dir == "" {
		return "", errors.New("there is no config directory: set $XDG_CONFIG_HOME or $HOME")
	}
	if err := atomicfile.MkdirAll(filepath.Join(c.dir, ClientsDir), 0o700); err != nil {
		return "", err
	}
	rel := OwnedClient(name)
	if err := atomicfile.WriteFile(c.ClientPath(rel), data, 0o600); err != nil {
		return "", err
	}
	return rel, nil
}

// Encode returns the content of the config file.
func (c *Config) Encode() ([]byte, error) {
	c.Version = Version
	return yaml.Dump(c, yaml.WithLineWidth(-1))
}

// Save writes the config file atomically with mode 0600. It creates a missing directory with mode
// 0700.
func (c *Config) Save() error {
	if c.dir == "" {
		return errors.New("there is no config directory: set $XDG_CONFIG_HOME or $HOME")
	}
	data, err := c.Encode()
	if err != nil {
		return err
	}
	if err := atomicfile.MkdirAll(c.dir, 0o700); err != nil {
		return err
	}
	return atomicfile.WriteFile(c.Path(), data, 0o600)
}
