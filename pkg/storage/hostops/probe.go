package hostops

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/chalkos-dev/chalkos/pkg/tool"
)

// The TYPE that blkid reports for a LUKS device and for an ext4 file system.
const (
	ContentLUKS = "crypto_LUKS"
	ContentExt4 = "ext4"
)

// Probe returns the properties that blkid finds on a device, such as PTTYPE and TYPE. The map is
// empty if it finds nothing.
func Probe(ctx context.Context, run tool.Runner, dev string) (map[string]string, error) {
	out, err := tool.Run(ctx, run, "blkid", "-p", "-o", "export", dev)
	if foundNothing(err) {
		return map[string]string{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("probe the disk %s: %w", dev, err)
	}
	props := map[string]string{}
	for _, line := range strings.Split(string(out), "\n") {
		if k, v, ok := strings.Cut(line, "="); ok {
			props[k] = v
		}
	}
	return props, nil
}

// Content waits until udev has processed its events and returns the TYPE that blkid finds on a
// device, such as crypto_LUKS or ext4. It is empty if blkid finds nothing.
func Content(ctx context.Context, run tool.Runner, dev string) (string, error) {
	if _, err := tool.Run(ctx, run, "udevadm", "settle", "--timeout=30"); err != nil {
		return "", err
	}
	t, err := Type(ctx, run, dev)
	if foundNothing(err) {
		return "", nil
	}
	return t, err
}

// Type returns the TYPE that blkid finds on a device, without waiting for udev. Unlike for Content,
// it is an error if blkid finds nothing.
func Type(ctx context.Context, run tool.Runner, dev string) (string, error) {
	out, err := tool.Run(ctx, run, "blkid", "-p", "-o", "value", "-s", "TYPE", dev)
	if err != nil {
		return "", fmt.Errorf("probe %s: %w", dev, err)
	}
	return strings.TrimSpace(string(out)), nil
}

// foundNothing reports whether blkid failed because it found no signature. It then exits with 2 and
// prints nothing. It also exits with 2 if it cannot read the device, but then it prints an error.
func foundNothing(err error) bool {
	te, ok := errors.AsType[*tool.Error](err)
	return ok && te.Code == 2 && strings.TrimSpace(te.Stderr) == ""
}
