package chalkctl

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"

	nodev1 "github.com/chalkos-dev/chalkos/pkg/api/node/v1"
	"github.com/chalkos-dev/chalkos/pkg/chalkctl/flavor"
	"github.com/chalkos-dev/chalkos/pkg/cli"
	"github.com/chalkos-dev/chalkos/pkg/client"
	"github.com/chalkos-dev/chalkos/pkg/poll"
	"github.com/chalkos-dev/chalkos/pkg/sdk"
	"github.com/chalkos-dev/chalkos/pkg/secureboot"
)

func (a *app) securebootNewCommand() *cobra.Command {
	var name string
	cmd := a.command(&cobra.Command{
		Use:         "new <dir>",
		Short:       "Create Secure Boot keys: PK, KEK and db",
		Long:        securebootNewLong,
		Example:     securebootNewExample,
		Args:        cli.ExactArgs(1),
		Annotations: flavor.Meta{Credentials: flavor.NoCredentials}.Annotations(),
	}, func(a *app, ctx context.Context, pos []string) error { return a.securebootNew(pos[0], name) })
	cmd.Flags().StringVar(&name, "name", "", "name the certificates' common names begin with (default the directory's base name)")
	return cmd
}

func (a *app) securebootNew(dir, name string) error {
	if name == "" {
		abs, err := filepath.Abs(dir)
		if err != nil {
			return err
		}
		name = filepath.Base(abs)
	}
	if err := secureboot.NewKeys(dir, name); err != nil {
		return err
	}
	fmt.Fprintf(a.stdout, "wrote Secure Boot keys to %s: PK, KEK and db, each a .key and a .crt, and owner.txt\n", dir)
	fmt.Fprintf(a.stdout, "sign images with: chalkbuild sign --key %s --cert %s <in> <out>\n", filepath.Join(dir, "db.key"), filepath.Join(dir, "db.crt"))
	fmt.Fprintf(a.stdout, "keep %s offline and backed up: whoever holds PK.key or KEK.key controls which images this firmware boots\n", dir)
	return nil
}

type securebootEnrollFlags struct {
	cluster               flavor.ClusterFlags
	secrets               flavor.SecretsFlags
	client, address       string
	pin                   pinFlags
	keys                  string
	microsoft, skipChecks bool
	optionROMs            bool
	dbHashes              []string
	timeout               time.Duration
}

func (a *app) securebootEnrollCommand() *cobra.Command {
	var f securebootEnrollFlags
	cmd := a.command(&cobra.Command{
		Use:         "enroll",
		Short:       "Enrol Secure Boot keys in the firmware of a node in maintenance mode whose firmware is in Setup Mode",
		Long:        securebootEnrollLong,
		Example:     securebootEnrollExample,
		Args:        cli.NoArgs,
		Annotations: flavor.Meta{Credentials: flavor.Admin}.Annotations(),
	}, func(a *app, ctx context.Context, pos []string) error { return a.securebootEnroll(ctx, f) })
	cli.Details(cmd, securebootEnrollDetails)
	fs := cmd.Flags()
	fs.StringVar(&f.keys, "keys", "", "directory of the keys, as chalkctl secureboot new writes it")
	fs.BoolVar(&f.microsoft, "microsoft", false, "also enrol Microsoft's KEK CAs and its UEFI and option ROM CAs, which sign the firmware of graphics and network cards and other boot loaders")
	fs.BoolVar(&f.optionROMs, "option-roms", false, "also enrol in db the SHA-256 digests of the option ROMs the node's firmware loaded, as its TPM event log lists them")
	fs.StringArrayVar(&f.dbHashes, "db-hash", nil, "also enrol in db this SHA-256 Authenticode digest of an image, 64 hex digits, optionally after sha256: (repeatable)")
	fs.BoolVar(&f.skipChecks, "skip-checks", false, "enrol the keys even if Secure Boot would refuse the boot loader or UKI the node booted, or an option ROM it loaded, under them")
	fs.StringVar(&f.address, "address", "", "address of the node's chalkd, host or host:port")
	f.cluster.Register(fs)
	f.secrets.Cluster = &f.cluster
	f.secrets.Register(fs)
	fs.StringVar(&f.client, "client", "", "client file of an admin to authenticate with instead of the secrets file")
	f.pin.register(fs)
	fs.DurationVar(&f.timeout, "timeout", 10*time.Minute, "how long to wait for the node to boot again with Secure Boot on")
	cmd.MarkFlagRequired("keys")
	cmd.MarkFlagRequired("address")
	return cmd
}

func (a *app) securebootEnroll(ctx context.Context, f securebootEnrollFlags) error {
	if f.timeout <= 0 {
		return cli.Usagef("--timeout must be positive")
	}
	var hashes [][]byte
	for _, s := range f.dbHashes {
		h, err := hex.DecodeString(strings.TrimPrefix(s, "sha256:"))
		if err != nil || len(h) != sha256.Size {
			return cli.Usagef("--db-hash %s is not a SHA-256 digest of 64 hex digits", s)
		}
		hashes = addHash(hashes, h)
	}
	keys, err := secureboot.LoadEnrolmentKeys(f.keys)
	if err != nil {
		return err
	}
	// If the image of a node in maintenance mode contains a Bootstrap CA, the node requires a
	// client certificate from it. That can be a bootstrap client's certificate, or the one from the
	// secrets file or client file.
	m, err := a.addressClients(ctx, flavor.NodeFlags{ClusterFlags: f.cluster, Secrets: f.secrets, Client: f.client}, f.pin)
	if err != nil {
		return err
	}
	conn, err := a.dialPinned(f.pin, f.address, "--address", f.address, m)
	if err != nil {
		return err
	}
	defer conn.Close()
	info, err := conn.Info(ctx, &nodev1.InfoRequest{})
	if err != nil {
		// If none of chalkctl's certificates came from the node's CA, the last one is sent. If the
		// node refuses that one, none of them can work.
		if len(m.certs) > 0 && client.RefusesCertificate(ctx, err, f.address, &m.certs[len(m.certs)-1]) {
			return fmt.Errorf("reach %s: the node accepts installers of another Bootstrap CA than those that issued chalkctl's certificates"+bootstrapRemedy, f.address)
		}
		return fmt.Errorf("reach %s: %w", f.address, err)
	}
	before := conn.Fingerprint()
	if f.pin.insecure {
		fmt.Fprintf(a.stderr, "chalkctl: the node's certificate fingerprint is %s\n", before)
	}
	if info.Mode != nodev1.Mode_MODE_MAINTENANCE {
		return fmt.Errorf("the node at %s is installed; Secure Boot keys are enrolled in maintenance mode, before the install", f.address)
	}
	if f.optionROMs {
		drivers, err := conn.SecureBootDrivers(ctx, &nodev1.SecureBootDriversRequest{})
		if err != nil {
			return fmt.Errorf("list the option ROMs: %w", err)
		}
		switch {
		case drivers.NoEventLog != "":
			fmt.Fprintf(a.stderr, "chalkctl: the node lists no option ROMs: %s\n", drivers.NoEventLog)
		case len(drivers.Drivers) == 0:
			fmt.Fprintln(a.stdout, "option ROMs the firmware measured: none")
		default:
			fmt.Fprintln(a.stdout, "option ROMs the firmware measured:")
		}
		for _, d := range drivers.Drivers {
			fmt.Fprintf(a.stdout, "  sha256:%x %s\n", d.Sha256, d.DevicePath)
			hashes = addHash(hashes, d.Sha256)
		}
	}
	req, err := enrolmentRequest(keys, f.microsoft, hashes, f.skipChecks, time.Now())
	if err != nil {
		return err
	}
	resp, err := conn.EnrollSecureBoot(client.Unbounded(ctx), req)
	if err != nil {
		return fmt.Errorf("enroll the keys: %w", err)
	}
	if resp.DriversUnchecked != "" {
		fmt.Fprintf(a.stderr, "chalkctl: the node did not check its option ROMs against the new db: %s\n", resp.DriversUnchecked)
	}
	for _, db := range []struct {
		name string
		list []string
	}{{"db before", resp.DbBefore}, {"db after", resp.DbAfter}, {"KEK before", resp.KekBefore}, {"KEK after", resp.KekAfter}} {
		if len(db.list) == 0 {
			fmt.Fprintf(a.stdout, "%s: empty\n", db.name)
			continue
		}
		fmt.Fprintf(a.stdout, "%s:\n", db.name)
		for _, s := range db.list {
			fmt.Fprintf(a.stdout, "  %s\n", s)
		}
	}
	fmt.Fprintln(a.stdout, "the node reboots with Secure Boot enforced")
	after, err := a.waitSecureBoot(ctx, f.address, m, before, f.timeout)
	if err != nil {
		return err
	}
	// The node created a new maintenance certificate when it booted again. The connection that read
	// it verified nothing, so the user has to compare the fingerprint with the node's console.
	fmt.Fprintf(a.stderr, "chalkctl: the node's certificate fingerprint is now %s; compare it with the node's console and install with --fingerprint %s\n", after, after)
	fmt.Fprintln(a.stdout, "Secure Boot is on; install the node with chalkctl install")
	return nil
}

// enrolmentRequest signs the updates of db, KEK and PK with the time now. The certificates for db
// and KEK are appended to what the firmware already has. KEK signs db, and PK signs KEK and itself.
// Writing PK ends Setup Mode.
//
// With microsoft set, Microsoft's CAs are added to db and KEK. hashes are SHA-256 digests of images
// and are added to db.
func enrolmentRequest(k secureboot.Keys, microsoft bool, hashes [][]byte, skipChecks bool, now time.Time) (*nodev1.EnrollSecureBootRequest, error) {
	db := append(secureboot.X509SignatureLists(k.Owner, k.DB.Cert), secureboot.SHA256SignatureList(k.Owner, hashes...)...)
	kek := secureboot.X509SignatureLists(k.Owner, k.KEK.Cert)
	if microsoft {
		db = append(db, secureboot.X509SignatureLists(secureboot.MicrosoftOwner, secureboot.MicrosoftDB()...)...)
		kek = append(kek, secureboot.X509SignatureLists(secureboot.MicrosoftOwner, secureboot.MicrosoftKEK()...)...)
	}
	sign := func(name string, vendor [16]byte, attrs uint32, data []byte, signer secureboot.KeyPair) ([]byte, error) {
		u, err := secureboot.SignUpdate(secureboot.Update{Name: name, Vendor: vendor, Attributes: attrs, Data: data}, now, signer.Cert, signer.Key)
		if err != nil {
			return nil, fmt.Errorf("sign the update of %s: %w", name, err)
		}
		return u, nil
	}
	req := &nodev1.EnrollSecureBootRequest{Force: skipChecks}
	var err error
	if req.Db, err = sign("db", secureboot.ImageSecurityDatabase, secureboot.AttrAppend, db, k.KEK); err != nil {
		return nil, err
	}
	if req.Kek, err = sign("KEK", secureboot.GlobalVariable, secureboot.AttrAppend, kek, k.PK); err != nil {
		return nil, err
	}
	if req.Pk, err = sign("PK", secureboot.GlobalVariable, secureboot.AttrReplace, secureboot.X509SignatureLists(k.Owner, k.PK.Cert), k.PK); err != nil {
		return nil, err
	}
	return req, nil
}

// waitSecureBoot waits until the node at addr has booted again with Secure Boot on. It returns the
// fingerprint of the node's new certificate.
//
// In maintenance mode the node creates a new certificate on every boot. chalkctl cannot know it in
// advance, so it accepts any certificate, and one that differs from before means the node has
// rebooted. Only a new boot counts, because some firmware reports Secure Boot as on as soon as PK
// is written. If the node boots again without Secure Boot, the wait ends with an error.
func (a *app) waitSecureBoot(ctx context.Context, addr string, m maintenanceClients, before string, timeout time.Duration) (string, error) {
	var fingerprint string
	err := poll.Until(ctx, "the node to boot again with Secure Boot on", timeout, a.poll(), func(ctx context.Context) error {
		conn, err := sdk.Dial(addr, sdk.Trust{Insecure: true, Source: "--address", ClientCertificates: m.certs}, nil)
		if err != nil {
			return err
		}
		defer conn.Close()
		callCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		info, err := conn.Info(callCtx, &nodev1.InfoRequest{})
		if err != nil {
			return err
		}
		fingerprint = conn.Fingerprint()
		switch state := info.SecureBoot; {
		case fingerprint == before:
			return fmt.Errorf("the node has not rebooted yet; it reports %s", state)
		case state != nodev1.SecureBoot_SECURE_BOOT_ENABLED:
			return poll.Permanent{Err: fmt.Errorf("the node booted again without Secure Boot on, it reports %s: check the firmware setup", state)}
		}
		return nil
	})
	return fingerprint, err
}

// addHash appends h to hashes unless it is already there.
func addHash(hashes [][]byte, h []byte) [][]byte {
	if slices.ContainsFunc(hashes, func(o []byte) bool { return bytes.Equal(o, h) }) {
		return hashes
	}
	return append(hashes, h)
}
