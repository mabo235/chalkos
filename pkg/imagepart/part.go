// Package imagepart describes the parts in which an image is sent by their size and SHA-256, and
// receives them from a stream. The parts are the store, the store's hash tree, the UKI and the boot
// loader.
package imagepart

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"io"
)

// Part is a part of an image, with its size in bytes and the SHA-256 of its content.
type Part struct {
	Size   int64
	SHA256 []byte
}

// chunk is the number of bytes that are read and written at a time.
const chunk = 4 << 20

// Receive reads exactly the part's size from r, writes it to w and then checks its SHA-256. It does
// not read past the part. what is the part's name for errors. The bytes are written to w before the
// SHA-256 is checked, so after an error the content of w must not be trusted.
func (p Part) Receive(w io.Writer, r io.Reader, what string) error {
	if p.Size < 0 {
		return fmt.Errorf("the %s has a negative size %d", what, p.Size)
	}
	sum := sha256.New()
	buf := make([]byte, min(chunk, p.Size))
	for left := p.Size; left > 0; {
		b := buf[:min(int64(len(buf)), left)]
		if _, err := io.ReadFull(r, b); err != nil {
			return fmt.Errorf("receive the %s: %w", what, err)
		}
		sum.Write(b)
		if _, err := w.Write(b); err != nil {
			return fmt.Errorf("write the %s: %w", what, err)
		}
		left -= int64(len(b))
	}
	if got := sum.Sum(nil); !bytes.Equal(got, p.SHA256) {
		return fmt.Errorf("the %s's SHA-256 is %x, want %x", what, got, p.SHA256)
	}
	return nil
}
