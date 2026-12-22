package config

import (
	"encoding/json"
	"fmt"
	"strings"
)

// Encoded holds documents as chalkctl sends them. Text contains them as JSON documents separated by
// ---. Version is the hash chalkd computes from that text. Documents are the documents as chalkd
// reads them back.
type Encoded struct {
	Documents []Document
	Text      string
	Version   string
}

// Encode writes docs as the YAML stream chalkctl sends, then reads it back as chalkd does. The
// returned documents and version therefore match the text exactly.
func Encode(docs []Document) (Encoded, error) {
	parts := make([]string, 0, len(docs))
	for _, d := range docs {
		b, err := json.Marshal(d.Object)
		if err != nil {
			return Encoded{}, fmt.Errorf("%s: %w", d, err)
		}
		parts = append(parts, string(b))
	}
	text := strings.Join(parts, "\n---\n") + "\n"
	read, err := Parse(strings.NewReader(text))
	if err != nil {
		return Encoded{}, err
	}
	version, err := Hash(read)
	if err != nil {
		return Encoded{}, err
	}
	return Encoded{Documents: read, Text: text, Version: version}, nil
}
