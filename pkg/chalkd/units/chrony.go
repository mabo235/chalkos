package units

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/chalkos-dev/chalkos/pkg/atomicfile"
	"github.com/chalkos-dev/chalkos/pkg/config"
	"github.com/chalkos-dev/chalkos/pkg/config/slot"
	"github.com/chalkos-dev/chalkos/pkg/tool"
	"github.com/chalkos-dev/chalkos/pkg/tool/systemctl"
)

// ChronyDHCP writes the time servers announced by DHCP to chrony's sources file and tells chronyd
// to reload it. Each server is a line "server <host> iburst". The servers come from networkd's
// state of each link in linksDir.
//
// They are only used if the node's TimeSync in runDir sets dhcp. Otherwise the file is empty. It is
// also empty if the config cannot be read, and the error is written to stderr.
//
// A failed reload is ignored. For example, chronyd may not be running yet, and it reads the file
// when it starts.
func ChronyDHCP(ctx context.Context, r tool.Runner, runDir, linksDir, file string, stderr io.Writer) error {
	dhcp, err := timeSyncDHCP(runDir)
	if err != nil {
		fmt.Fprintf(stderr, "chalkd chrony-dhcp: %v; taking no time servers from DHCP\n", err)
	}
	var servers []string
	if dhcp {
		if servers, err = dhcpServers(linksDir); err != nil {
			return err
		}
	}
	var b bytes.Buffer
	for _, s := range servers {
		fmt.Fprintf(&b, "server %s iburst\n", s)
	}
	if err := atomicfile.Replace(file, b.Bytes(), 0o644); err != nil {
		return err
	}
	_, _ = tool.Run(ctx, r, "chronyc", "reload", "sources")
	return nil
}

// timeSyncDHCP reports whether the node's TimeSync in runDir sets dhcp. It returns false if there
// is no TimeSync.
func timeSyncDHCP(runDir string) (bool, error) {
	docs, err := slot.ReadRuntime(runDir)
	if err != nil {
		return false, err
	}
	d, ok := config.Documents(docs).Single(config.TimeAPI, "TimeSync")
	if !ok {
		return false, nil
	}
	var spec struct {
		DHCP bool `json:"dhcp"`
	}
	if err := d.DecodeSpec(&spec); err != nil {
		return false, fmt.Errorf("%s: %w", d, err)
	}
	return spec.DHCP, nil
}

// dhcpServers returns the time servers in the NTP= lines of networkd's state files in linksDir,
// sorted and without duplicates. It returns none if networkd has written no state.
func dhcpServers(linksDir string) ([]string, error) {
	entries, err := os.ReadDir(linksDir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var servers []string
	for _, e := range entries {
		if !e.Type().IsRegular() {
			continue
		}
		data, err := os.ReadFile(filepath.Join(linksDir, e.Name()))
		if errors.Is(err, fs.ErrNotExist) {
			// networkd removed the link's state after the directory was read.
			continue
		}
		if err != nil {
			return nil, err
		}
		lines := bufio.NewScanner(bytes.NewReader(data))
		for lines.Scan() {
			if v, ok := strings.CutPrefix(lines.Text(), "NTP="); ok {
				servers = append(servers, strings.Fields(v)...)
			}
		}
	}
	slices.Sort(servers)
	return slices.Compact(servers), nil
}

// ReloadSources tells chronyd to read its sources again. It does nothing if chronyd is not running,
// because chronyd reads them when it starts.
func ReloadSources(ctx context.Context, r tool.Runner) error {
	if _, err := systemctl.IsActive(ctx, r, "chronyd.service"); err != nil {
		return nil
	}
	_, err := tool.Run(ctx, r, "chronyc", "reload", "sources")
	return err
}
