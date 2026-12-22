package units

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/chalkos-dev/chalkos/pkg/tool"
)

// ApplyLinks makes udev reload its rules and the .link files of the Link documents. It then replays
// the add events of the physical ports in sysClassNet and waits until udev has handled them.
// Physical ports are the devices that have a bus parent.
//
// An add event also makes systemd-sysctl apply the device's sysctl.d settings again. On virtual
// devices that would undo what networkd and a CNI have set, so they get no event.
func ApplyLinks(ctx context.Context, r tool.Runner, sysClassNet string) error {
	if _, err := tool.Run(ctx, r, "udevadm", "control", "--reload"); err != nil {
		return err
	}
	entries, err := os.ReadDir(sysClassNet)
	if err != nil {
		return err
	}
	var devices []string
	for _, e := range entries {
		d := filepath.Join(sysClassNet, e.Name())
		if _, err := os.Stat(filepath.Join(d, "device")); err == nil {
			devices = append(devices, d)
		} else if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	if len(devices) == 0 {
		return nil
	}
	_, err = tool.Run(ctx, r, "udevadm", append([]string{"trigger", "--action=add", "--settle"}, devices...)...)
	return err
}
