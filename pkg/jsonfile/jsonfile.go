// Package jsonfile reads JSON files that may be missing from an image, such as its facts, effects
// and outputs. It also decodes JSON strictly.
package jsonfile

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"slices"
)

// Read decodes the JSON file at path into v. If the file is missing, v does not change.
func Read(path string, v any) error {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := json.Unmarshal(data, v); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return nil
}

// ReadDefs reads the definitions in the JSON file at path, by name, and decodes them like
// ParseDefs. A missing file has no definitions. The returned error joins all errors of check, in
// name order. Each starts with path, what and the definition's name.
func ReadDefs[T any](path, what string, check func(name string, def T) error) (map[string]T, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return map[string]T{}, nil
	}
	if err != nil {
		return nil, err
	}
	return ParseDefs(path, data, what, check)
}

// ParseDefs is like ReadDefs for data, the content of the file at path. It uses DecodeStrict, so a
// file with a field that T does not have is refused.
func ParseDefs[T any](path string, data []byte, what string, check func(name string, def T) error) (map[string]T, error) {
	defs := map[string]T{}
	if err := DecodeStrict(data, &defs); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if defs == nil {
		// The file contains null.
		defs = map[string]T{}
	}
	var errs []error
	for _, name := range slices.Sorted(maps.Keys(defs)) {
		if err := check(name, defs[name]); err != nil {
			errs = append(errs, fmt.Errorf("%s: %s %s: %w", path, what, name, err))
		}
	}
	if len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	return defs, nil
}

// ErrTrailingData is returned by DecodeStrict and DecodeExact if there is data after the JSON
// value.
var ErrTrailingData = errors.New("data after the JSON value")

// DecodeStrict decodes the JSON value in data into v. It refuses fields that v does not have. If
// anything follows the value, it returns ErrTrailingData.
func DecodeStrict(data []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	return decode(dec, v)
}

// DecodeExact decodes the JSON value in data into v and keeps numbers exact as json.Number, the
// form used in documents and facts. If anything follows the value, it returns ErrTrailingData.
func DecodeExact(data []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	return decode(dec, v)
}

func decode(dec *json.Decoder, v any) error {
	if err := dec.Decode(v); err != nil {
		return err
	}
	if _, err := dec.Token(); err != io.EOF {
		return ErrTrailingData
	}
	return nil
}
