package chalkctl

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"

	"github.com/chalkos-dev/chalkos/pkg/clustersecrets"
)

type sopsSecretsFile struct {
	ctx        context.Context
	stderr     io.Writer
	format     string
	ciphertext []byte
	plaintext  []byte
}

func readSOPSSecretsFile(ctx context.Context, stderr io.Writer, path string, data []byte, change changeFlags) (*secretsFile, error) {
	secrets, sops, err := decodeSOPS(ctx, stderr, path, data)
	if err != nil {
		return nil, err
	}
	f := &secretsFile{secrets: secrets, path: path, out: path, sops: sops}
	return f, f.configurePublic(change)
}

// decodeSOPS decrypts data, the contents of the SOPS file at path, with sops. It returns the
// secrets and the state needed to patch the file later.
func decodeSOPS(ctx context.Context, stderr io.Writer, path string, data []byte) (clustersecrets.Secrets, *sopsSecretsFile, error) {
	format := "yaml"
	if json.Valid(data) {
		format = "json"
	}
	plain, err := runSOPS(ctx, stderr, data, "decrypt", "--input-type", format, "--output-type", format, "/dev/stdin")
	if err != nil {
		return clustersecrets.Secrets{}, nil, fmt.Errorf("%s: %w", path, err)
	}
	plain, err = clusterBundleJSON(plain)
	if err != nil {
		return clustersecrets.Secrets{}, nil, fmt.Errorf("%s: %w", path, err)
	}
	secrets, err := clustersecrets.ReadJSON(plain)
	if v, ok := errors.AsType[*clustersecrets.VersionError](err); ok {
		return clustersecrets.Secrets{}, nil, versionError(path, v)
	}
	if err != nil {
		return clustersecrets.Secrets{}, nil, fmt.Errorf("%s: %w", path, err)
	}
	return secrets, &sopsSecretsFile{ctx: ctx, stderr: stderr, format: format, ciphertext: data, plaintext: plain}, nil
}

// encode patches a private copy of the ciphertext, so that SOPS keeps the file's encryption
// settings and keys. The caller replaces the original only after every change has succeeded.
func (f *sopsSecretsFile) encode(plain []byte) ([]byte, error) {
	before, err := sopsFields(f.plaintext)
	if err != nil {
		return nil, err
	}
	after, err := sopsFields(plain)
	if err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp("", "chalkos-sops-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "secrets."+f.format)
	if err := os.WriteFile(path, f.ciphertext, 0o600); err != nil {
		return nil, err
	}
	for _, key := range slices.Sorted(maps.Keys(after)) {
		if bytes.Equal(before[key], after[key]) {
			continue
		}
		pointer := fmt.Sprintf("[%q]", key)
		if _, err := runSOPS(f.ctx, f.stderr, after[key], "set", "--value-stdin", "--input-type", f.format, "--output-type", f.format, path, pointer); err != nil {
			return nil, fmt.Errorf("update SOPS field %s: %w", key, err)
		}
	}
	for _, key := range slices.Sorted(maps.Keys(before)) {
		if _, ok := after[key]; ok {
			continue
		}
		pointer := fmt.Sprintf("[%q]", key)
		if _, err := runSOPS(f.ctx, f.stderr, nil, "unset", "--input-type", f.format, "--output-type", f.format, path, pointer); err != nil {
			return nil, fmt.Errorf("remove SOPS field %s: %w", key, err)
		}
	}
	return os.ReadFile(path)
}

func sopsFields(plain []byte) (map[string][]byte, error) {
	var values map[string]json.RawMessage
	if err := json.Unmarshal(plain, &values); err != nil {
		return nil, err
	}
	fields := make(map[string][]byte, len(values))
	for key, value := range values {
		var compact bytes.Buffer
		if err := json.Compact(&compact, value); err != nil {
			return nil, err
		}
		fields[key] = compact.Bytes()
	}
	return fields, nil
}
