package sdk

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"reflect"
	"time"

	"github.com/google/go-containerregistry/pkg/name"

	nodev1 "github.com/chalkos-dev/chalkos/pkg/api/node/v1"
	"github.com/chalkos-dev/chalkos/pkg/client"
	"github.com/chalkos-dev/chalkos/pkg/clustersecrets"
	"github.com/chalkos-dev/chalkos/pkg/config"
	"github.com/chalkos-dev/chalkos/pkg/materials"
	"github.com/chalkos-dev/chalkos/pkg/ociimage"
	"github.com/chalkos-dev/chalkos/pkg/pki"
	"github.com/chalkos-dev/chalkos/pkg/reason"
	"github.com/chalkos-dev/chalkos/pkg/sdk/flavor"
	"github.com/chalkos-dev/chalkos/pkg/storage"
)

// NodeNames returns the names for a node's certificate: the node's name, the hostname in its Host
// document and its static addresses.
func NodeNames(node string, docs []config.Document) pki.NodeNames {
	hostnames := []string{node}
	if h := config.Hostname(docs); h != "" && h != node {
		hostnames = append(hostnames, h)
	}
	var ips []net.IP
	for _, a := range config.StaticAddresses(docs) {
		if ip := net.ParseIP(a); ip != nil {
			ips = append(ips, ip)
		}
	}
	return pki.NodeNames{CommonName: node, DNSNames: hostnames, IPs: ips}
}

// InstallRequest describes the install of a node in maintenance mode.
type InstallRequest struct {
	// Node is the node's name, which its node certificate carries.
	Node string
	// Documents are the node's config documents. Install drops the documents that
	// Flavors.NodeDocuments does not keep for the node, so a caller may filter them beforehand.
	// Secret documents must carry their values, because the SDK does not resolve sources.
	Documents []config.Document
	// Secrets are the secrets of the node's cluster. The node's certificate and its recovery
	// key come from them.
	Secrets clustersecrets.Secrets
	// Declarations are the managed materials that the installed image declares, or nil when it
	// declares none. The caller reads them from the image itself. Install without Image refuses a
	// node whose image declares different materials. Install with Image ignores this field and
	// reads the registry image's contract.
	Declarations *materials.Declarations
	// Flavors are the flavors the client knows. They check the config and determine the node's
	// role.
	Flavors flavor.Set
	// Password is the fallback secret for a config whose storage falls back to a password.
	Password string
	// Now is the issue time of the node's certificate. The zero time stands for time.Now().
	Now time.Time
	// Image, if set, is the image to install in place of the one the node runs. It is a registry
	// reference by digest, repository@sha256:…. If empty, the node installs the image it runs.
	//
	// Install reads the image's header and contract layer from Sources and checks the config
	// against that contract. It fails with ErrBootstrapRefused if the image's Bootstrap CA issued
	// none of ClientCertificates, as CheckImageBootstrapCA does. Install does not check that the
	// image fits the node, its platform and its fleet. The caller must make sure of that.
	//
	// The node pulls the image with the credentials of the Registry in Documents for the
	// reference's host. It writes the image into its inactive slot, runs the image's own checker on
	// the config there, and boots the image once it is installed. The node keeps the disk layout of
	// the image it booted from. Its chalkd translates the config with the image's schemas only to
	// plan its materials; the image's checker decides whether the config is accepted.
	//
	// The caller must handle two failures:
	//
	//   - The image's first boot is never found healthy. The node falls back to the image it booted
	//     from, which is installed but has no config slot for that image. RollbackImage, an Upgrade
	//     that carries config or a new machine recovers it.
	//   - Power is lost after the image is activated and before the node is marked installed. The
	//     image then boots in maintenance mode, and repeating the same Install finishes the
	//     install.
	Image string
	// ClientCertificates are the certificates the connection presents, as given to DialMaintenance
	// in Trust.ClientCertificates. A node that boots Image in maintenance mode must accept one of
	// them. If empty, an admin certificate of Secrets' cluster CA is used.
	ClientCertificates []tls.Certificate
	// Sources are where Install reads Image from, in order. fleet's NodeConfig.RegistrySources
	// returns them. If nil, Install uses the reference's registry with the default keychain.
	Sources []ociimage.Source
	// OntoDisk installs Image, including its boot loader, onto the system disk that the config
	// names. It is for a node that runs the installer, which Info's Installer reports. It needs
	// Image. If false, the node installs in place.
	OntoDisk bool
	// WipeDisk permits the installer to replace the contents of the selected system disk,
	// including an installed node. It requires OntoDisk. This is not a secure erase.
	WipeDisk bool
}

// NewInstallHeader returns the header for an install of the request. It has the checked config, the
// node's certificate from its cluster's node issuer, the trust bundle and the fallback secret. The
// node gets its materials with its first config apply. d is what Check returned for r.Documents. The caller sets the target and the
// image. NewInstallHeader ignores r.Image and r.Sources, and does not apply Flavors.NodeDocuments
// to r.Documents.
func NewInstallHeader(r InstallRequest, d Delivery) (*nodev1.InstallHeader, error) {
	now := r.Now
	if now.IsZero() {
		now = time.Now()
	}
	cert, err := pki.IssueNode(r.Secrets.NodeIssuer.Current.CertKey(), NodeNames(r.Node, r.Documents), now)
	if err != nil {
		return nil, err
	}
	trust, err := TrustBundleOf(r.Secrets)
	if err != nil {
		return nil, err
	}
	fallback, err := fallbackSecret(r, d.Identity.Storage.Fallback)
	if err != nil {
		return nil, err
	}
	return &nodev1.InstallHeader{
		Config:          d.Text,
		Trust:           trust,
		NodeCertificate: []byte(cert.Certificate),
		NodeKey:         []byte(cert.Key),
		FallbackSecret:  fallback,
	}, nil
}

// DiskTarget returns the target for an install onto the system disk that the checked config d
// names.
func DiskTarget(d Delivery) *nodev1.InstallHeader_Disk {
	ref := d.Identity.Storage.Disks[storage.SystemDisk].Ref
	return &nodev1.InstallHeader_Disk{Disk: &nodev1.DiskReference{
		Path: ref.Path, Model: ref.Selector.Model, Serial: ref.Selector.Serial,
		Wwn: ref.Selector.WWN, Size: ref.Selector.Size, Type: ref.Selector.Type,
	}}
}

// fallbackSecret returns the secret for the second keyslot of the node's encrypted volumes.
// Depending on the storage fallback, this is the node's derived recovery key or the request's
// password.
func fallbackSecret(r InstallRequest, fallback string) (string, error) {
	switch fallback {
	case storage.FallbackNone:
		return "", nil
	case storage.FallbackRecoveryKey:
		return clustersecrets.RecoveryKey(r.Secrets.RecoverySecret, r.Node)
	case storage.FallbackPassword:
		if r.Password == "" {
			return "", fmt.Errorf("node %s unlocks with a password when its TPM fails, but the install request has none", r.Node)
		}
		return r.Password, nil
	}
	return "", fmt.Errorf("node %s has the unknown fallback %q", r.Node, fallback)
}

// Install installs the node in maintenance mode behind conn. It installs in place, with the image
// the node runs or with r.Image, or with r.OntoDisk onto the system disk. Refused recognises the
// error when the image refuses the config, whether Install or the node found it. Running a failed
// install again continues it, unless WipeDisk is set: each install with WipeDisk starts the disk
// layout anew. Check the target after a lost response before authorizing a replacement.
func Install(ctx context.Context, conn *client.Conn, r InstallRequest) error {
	if r.WipeDisk && !r.OntoDisk {
		return fmt.Errorf("install %s: WipeDisk requires OntoDisk", r.Node)
	}
	if r.OntoDisk && r.Image == "" {
		return fmt.Errorf("install %s onto its disk: OntoDisk needs an Image; the installer installs an image from a registry", r.Node)
	}
	r.Documents = r.Flavors.NodeDocuments(r.Documents)
	var (
		c   Contract
		img *nodev1.ImageHeader
		ref string
		err error
	)
	if r.Image == "" {
		c, err = NodeContract(ctx, conn, r.Flavors, r.Node)
	} else {
		c, img, ref, err = registryImage(ctx, r)
	}
	if err != nil {
		return err
	}
	d, err := Check(ctx, c, r.Node, r.Documents)
	if err != nil {
		return fmt.Errorf("the config of %s: %w", r.Node, err)
	}
	// The node's materials follow declarations read from the image itself, by the caller or by this
	// install. The declarations the node reports are not trusted for this.
	reported, err := c.Declarations()
	if err != nil {
		return err
	}
	switch {
	case r.Image != "":
		r.Declarations = reported
	case reported != nil && r.Declarations == nil:
		return fmt.Errorf("the image %s runs declares managed materials; the install request carries no declarations read from that image, so it cannot cut the node's materials", r.Node)
	case !reflect.DeepEqual(reported, r.Declarations):
		return fmt.Errorf("%s runs an image whose declarations differ from those of the install request", r.Node)
	}
	header, err := NewInstallHeader(r, d)
	if err != nil {
		return err
	}
	if r.OntoDisk {
		header.Target = DiskTarget(d)
		header.WipeDisk = r.WipeDisk
	} else {
		header.Target = &nodev1.InstallHeader_InPlace{InPlace: &nodev1.InPlace{}}
	}
	if img != nil {
		header.Image = img
		header.Origin = &nodev1.InstallHeader_Source{Source: &nodev1.ImageSource{Source: &nodev1.ImageSource_Oci{Oci: &nodev1.RegistryImage{Reference: ref}}}}
	}
	stream, err := conn.Install(ctx)
	if err != nil {
		return err
	}
	if err := stream.Send(&nodev1.InstallRequest{Message: &nodev1.InstallRequest_Header{Header: header}}); err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	if _, err := stream.CloseAndReceive(); err != nil {
		return fmt.Errorf("install %s: %w", r.Node, err)
	}
	return nil
}

// InstalledAndReboots reports whether a node refused because it accepted an install and is
// rebooting into it. It checks for the reason INSTALLED_AND_REBOOTS. The caller should wait until
// the node answers from the installed image.
func InstalledAndReboots(err error) bool {
	return client.IsReason(err, reason.InstalledAndReboots)
}

// registryImage reads the image r.Image from a registry, by digest. It returns the image's
// contract, its install header and its reference. The header includes the boot loader only for an
// install onto a disk, because a node installed in place keeps its own. An image whose Bootstrap CA
// issued none of the request's client certificates is refused.
func registryImage(ctx context.Context, r InstallRequest) (Contract, *nodev1.ImageHeader, string, error) {
	if _, err := name.NewDigest(r.Image, name.StrictValidation); err != nil {
		return Contract{}, nil, "", fmt.Errorf("install %s: the image %q is no reference by digest, repository@sha256:…: %w", r.Node, r.Image, err)
	}
	a, err := ociimage.Read(ctx, r.Image, r.Sources)
	if err != nil {
		return Contract{}, nil, "", fmt.Errorf("install %s: %w", r.Node, err)
	}
	clients := r.ClientCertificates
	if len(clients) == 0 {
		admin, err := AdminCertificate(r.Secrets, "chalkos", time.Now())
		if err != nil {
			return Contract{}, nil, "", err
		}
		clients = []tls.Certificate{*admin}
	}
	if err := CheckImageBootstrapCA(a.Metadata, clients); err != nil {
		return Contract{}, nil, "", fmt.Errorf("install %s with %s: %w", r.Node, a.Reference, err)
	}
	c, err := ArtifactContract(r.Flavors, a)
	if err != nil {
		return Contract{}, nil, "", fmt.Errorf("install %s: %w", r.Node, err)
	}
	h, err := RegistryImageHeader(a, r.OntoDisk)
	if err != nil {
		return Contract{}, nil, "", fmt.Errorf("install %s: %w", r.Node, err)
	}
	return c, h, a.Reference, nil
}
