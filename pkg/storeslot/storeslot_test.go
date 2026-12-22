package storeslot

import (
	"bytes"
	"io"
	"strings"
	"testing"

	"github.com/chalkos-dev/chalkos/pkg/imagepart"
	"github.com/chalkos-dev/chalkos/pkg/storage/gpt"
)

// TestSlotLabels checks that the ID in a slot's labels is the first 16 hex digits of the root hash,
// and that it can be read back. Retired and foreign slots have no such ID.
func TestSlotLabels(t *testing.T) {
	root := bytes.Repeat([]byte{0x3f, 0xa9}, 16)
	if got := LabelID(root); got != "3fa93fa93fa93fa9" {
		t.Fatalf("LabelID = %s", got)
	}
	for _, tc := range []struct {
		verity, data, want string
	}{
		{"store-verity_3fa93fa93fa93fa9", "store_3fa93fa93fa93fa9", "3fa93fa93fa93fa9"},
		{"_empty", "_empty", ""},
		{"store-verity_3fa93fa93fa93fa9", "store_81bd02c4a9e1aa00", ""},
		{"store-verity", "store", ""},
	} {
		s := Slot{Verity: gpt.Partition{Name: tc.verity}, Data: gpt.Partition{Name: tc.data}}
		if got := s.Label(); got != tc.want {
			t.Errorf("the label of %s and %s = %q, want %q", tc.verity, tc.data, got, tc.want)
		}
	}
}

// skipStream counts the bytes that Skip skipped without reading them.
type skipStream struct {
	io.Reader
	skipped int64
}

func (s *skipStream) Skip(n int64) error { s.skipped += n; return nil }

// TestSkipPassesOverASkipper checks that Skip does not read the store and hash tree if the stream
// can skip them, as in a pull for layers that are not fetched yet.
func TestSkipPassesOverASkipper(t *testing.T) {
	s := &skipStream{Reader: strings.NewReader("uki")}
	if err := Skip(Image{Store: imagepart.Part{Size: 3}, Verity: imagepart.Part{Size: 2}}, s); err != nil || s.skipped != 5 {
		t.Fatalf("Skip = %v, skipped %d", err, s.skipped)
	}
	if rest, _ := io.ReadAll(s); string(rest) != "uki" {
		t.Errorf("the stream goes on with %q", rest)
	}
}
