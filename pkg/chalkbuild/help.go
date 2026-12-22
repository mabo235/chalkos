package chalkbuild

// The long descriptions and examples of chalkbuild's commands, which its help and the generated
// reference pages show.

const rootLong = `chalkbuild prepares the images Nix builds for a chalkos cluster's nodes, on the machine that
holds the Secure Boot db key. Nix builds images unsigned, so the key never enters the Nix store or
a binary cache. chalkbuild sign signs a copy of an image directory or of an OCI image layout, which
chalkbuild oci and an image's oci attribute write, and chalkbuild push pushes a signed layout to a
registry. The cluster files name a signed image directory, or the reference push prints.
chalkbuild pull fetches an image from a registry into an image directory or a layout, such as to
carry it into an air gap. chalkbuild copy copies container images by digest between registries
and a directory, such as the images a cluster runs into its own registry. chalkbuild bootstrap-ca creates a Bootstrap CA, which limits who
installs the images, and issues its installers' client certificates. chalkbuild never talks to
nodes and reads no cluster files, and its commands need no secrets file.`

const rootExample = `  nix build .#node-metal -o images/node-metal
  chalkbuild sign --key db.key --cert db.crt images/node-metal images/node-metal-signed

  # Publish the image to a registry.
  nix build .#node-metal-oci -o oci/node-metal
  chalkbuild sign --key db.key --cert db.crt oci/node-metal oci/node-metal-signed
  chalkbuild push oci/node-metal-signed ghcr.io/example/node-metal:v1`

const ociLong = `Writes an image directory, as nix build makes it, as an OCI image layout, in the format that
stores the platform its metadata.json names; an image's oci attribute runs this command. The
layout directory must not exist; when anything fails, or Ctrl-C stops the command, it is removed
again. The command needs no secrets file or client file. It prints the digest of the image's
manifest and of each manifest that refers to it.

A node image, of the disk format, is one manifest of the artifact type
application/vnd.chalkos.image.v1. Its config is the image's header: its ID, root hash,
architecture, platform, revision and tag. Its layers, uncompressed, are the store data the root
hash covers, the hash tree, the UKI, the boot loader and the contract, a tar of metadata.json,
schemas/, repart.d/ and the optional contract files. Its annotations include the git
revision and tag. Its image directory holds the whole image and takes no --stream.

A container image's build writes its image directory to result/image and its runnable image as a
program, result/stream, which writes it as a docker archive and which --stream names. The layout
then holds two manifests: the runnable image, with its layers gzipped and the annotations
metadata.json names, and the image's contract as its OCI referrer, of the artifact type
application/vnd.chalkos.image.contract.v1. The runnable manifest names the format, the image's
name and root hash, and the digest of the contract layer, which pins the contract. chalkbuild
push pushes both.

The image's oci build passes each chalkos.imageDirectory.contractFiles entry with
--contract-file name=path. The command checks that the decoded contract contains the file
under that name with the same bytes as its source. This flag never adds files to the layer.

The same build and the same chalkbuild always write the same layout.`

const ociExample = `  chalkbuild oci images/node-metal oci/node-metal

  # A container image's build.
  chalkbuild oci --stream result/stream result/image oci/lab-container`

const inspectLong = `Read an OCI layout written by chalkbuild oci, sign or pull --layout. Report the image ID,
name, platform, architecture, root hash, metadata version, manifest and contract digests,
and each referrer. The root hash identifies the dm-verity store on disk images. For test
containers it identifies the system store path. Revision and tag describe build provenance.

With --json, use secureBootCapable to decide whether chalkbuild sign supports this format.
The legacy secureBoot boolean remains an alias for secureBootCapable. Both can be true
for an unsigned image.

On disk images, signatureVerification starts as unknown. With --cert, inspect checks both
the UKI and boot loader against the supplied PEM certificates. A successful check reports
verified. A rejected signature reports failed. If the check cannot run, the result stays
unknown. A requested check that cannot succeed exits nonzero, even when a report is printed.

Machine trust depends on the target firmware's allow and revocation databases. Inspect
does not read them, so machineTrust stays unknown. On containers, signatureVerification
and machineTrust are both notApplicable.`

const inspectExample = `  chalkbuild inspect oci/lab-container

  # Verify both boot files against a certificate before publishing.
  chalkbuild inspect --json --cert db.crt oci/node-metal-signed

  # Sign every referrer of a pushed image with cosign.
  for digest in $(chalkbuild inspect --json oci/lab-container | jq -r '.referrers[].digest'); do
    cosign sign --yes "ghcr.io/example/lab-container@$digest"
  done`

const indexLong = `Joins images of several architectures into one OCI image index and pushes it under a tag. Each
node and docker pull then get the image for their architecture from that one reference. chalkbuild
pull gets the x86-64 image on every machine, unless --arch arm64 is given. The command prints the
index's reference by digest, which cluster files can name as an image's oci source.

Push each image first, by chalkbuild push, to the repository of the index. The images keep their
digests, signatures, contracts and SBOMs. They must be the same image built from the same revision,
one for each architecture; the command refuses anything else. The order in which you name them does
not change the index's digest.

Older versions of chalkctl and chalkbuild refuse an index. Upgrade them before you move a tag they
use to one. The chalkos controller does not support an index yet: keep the tags it uses on a single
image. Nodes need no upgrade: they are always given the digest of one image.

` + registryText

const indexExample = `  chalkbuild push oci/node-metal-x86-64 ghcr.io/example/node-metal:v1.5.0-x86-64
  chalkbuild push oci/node-metal-arm64 ghcr.io/example/node-metal:v1.5.0-arm64
  chalkbuild index ghcr.io/example/node-metal:v1.5.0 \
    ghcr.io/example/node-metal:v1.5.0-x86-64 ghcr.io/example/node-metal:v1.5.0-arm64`

// registryText explains how the commands reach a registry. Their long descriptions include it.
const registryText = `chalkbuild reads no cluster files, so the Mirror and Registry documents that tell nodes how to
pull play no part here. chalkbuild authenticates with the credentials docker login stores in
docker's config, or with its credential helpers. It reaches a
registry over plain HTTP at localhost with a port, at a name ending in .localhost, at 127.0.0.1, at
::1, or at a private (RFC 1918) address, after HTTPS fails there, and any other registry over HTTPS
alone. --client-file names a client file, as chalkctl client new writes it, whose certificate
chalkbuild presents when the registry asks for one, as the chalkos-k8s cluster registry does. The
client file's cluster CA verifies the registry beside the system's roots, so a cluster's own
registry, whose certificate that CA issued, needs nothing more. --ca names a PEM file of the CA
certificates that verify the registry in place of both, for a registry of a private CA of its
own.`

const pushLong = `Pushes the chalkos image of an OCI image layout, as chalkbuild oci, chalkbuild sign or chalkbuild
pull --layout writes it, to a registry, and prints the reference of its root manifest by digest,
<repository>@sha256:<digest>, which cluster files name as the image's oci source. The reference to
push to names its registry and a tag or a digest. The push writes every manifest of the image by
digest, the root first and then those that refer to it, such as a container image's contract,
and the tag last, so the tag never names an image whose contract the registry lacks; stderr names
each manifest it attached. A registry with the OCI referrers API indexes the contract, and on one
without, such as GHCR, the sha256-<digest> fallback tag lists it. Rerunning an interrupted push
completes it. Push one image at a time: two pushes that attach to one image at once can lose an
entry of its fallback tag. On GHCR, keep the untagged versions and the sha256-* tags, which hold
the contract as they hold cosign's signatures. Some registries, Quay among them, reject a
manifest of an artifact type they do not recognize unless an operator allow-lists it; the
registry's own documentation names the setting.

` + registryText

const pushExample = `  chalkbuild push oci/node-metal ghcr.io/example/node-metal:v1.5.0

  # Push into a cluster's registry, which the client file's cluster CA verifies and which asks
  # for its certificate.
  chalkbuild push --client-file admin.json oci/node-metal \
    192.168.1.11:5000/ghcr.io/example/node-metal:v1.5.0

  # Push into a registry of a private CA of its own.
  chalkbuild push --ca registry-ca.pem oci/node-metal registry.lan/example/node-metal:v1.5.0`

const pullLong = `Pulls the chalkos image a reference names, by tag or by digest, from its registry into a
directory, and prints the reference by digest the pull resolved it to. A tag is resolved once,
and every fetch after it names the digest.

When the reference names an index of several architectures, --arch selects the image to pull.

Without --layout, the directory becomes an image directory as nix build makes it: the raw disk
image, repart-output.json and the contract's files, metadata.json, schemas, repart.d and the
optional files at its root. The cluster files' directory source, install, upgrade, chalklab and
chalkbuild read it as a built image of the same digest, and two pulls of an image write the same
bytes.
With --layout, the directory becomes the OCI image layout of every manifest of the image, as the
registry serves them, byte for byte, which chalkbuild push or another OCI tool pushes to another
registry under the same digests. The layout holds no cosign signatures.

For a container image, the reference names the runnable image, and the pull finds its chalkos
contract as an OCI referrer. Without --layout the directory holds the contract alone, the image
directory chalkctl reads; Docker pulls the runnable image itself.

The pull checks a node image as a node does: its header against its manifest and contract, every
part against its digest and the store against its hash tree. The directory appears only once
the whole image is written and checked. It must not exist or be empty; one that holds the same
image already is left as it is, and one that holds anything else is refused.

` + registryText

const pullExample = `  # Pull the arm64 image of an index.
  chalkbuild pull --arch arm64 ghcr.io/example/node-metal:v1.2.0 images/node-metal-arm64

  # Pull an image for the cluster files' directory source at a site without a registry.
  chalkbuild pull ghcr.io/example/node-metal:v1.2.0 images/node-metal

  # Carry an image's layout into an air gap, and push it to the site's registry there.
  chalkbuild pull --layout ghcr.io/example/node-metal:v1.2.0 oci/node-metal
  chalkbuild push --client-file admin.json oci/node-metal \
    192.168.1.11:5000/ghcr.io/example/node-metal:v1.2.0`

const copyLong = `Copies container images, by digest and with every platform of an index or a manifest list,
from their registries or from a directory to directories and registries. Each manifest, index
and manifest list keeps its bytes and its media type, Docker's included, so every digest stays
the one the references pin.

The references come as arguments and from --refs, a file with one per line or - for standard
input; blank lines and lines starting with # are skipped. Each names its digest, such as
registry.k8s.io/pause:3.10@sha256:<digest>, so the copy is the image the cluster files pin. A
reference without a digest is refused unless --allow-tags is given; then copy reads what its tag
names now and prints the reference by that digest.

Without --from, copy reads each image from the registry its reference names, with the
credentials of docker's config. --from names a directory a copy wrote, and copy finds each image
there by its digest.

Each --to is a directory or a registry host. A --to without a slash that has a port, a dot or is
localhost, such as 192.168.1.11:5000 or [fd00::11]:5000, is a registry; anything else is a
directory. In a registry an image goes below the registry and repository its reference names, by
its tag if it has one and by its digest otherwise: registry.k8s.io/pause:3.10 goes to
<host>/registry.k8s.io/pause:3.10, as the chalkos-k8s cluster registry serves it. Docker Hub's
images go below docker.io. A directory becomes one OCI image layout that holds every image copied
into it, each with its manifests as the registry served them and an entry in index.json that names
it in the io.containerd.image.name annotation. Layers a registry need not hold, such as the foreign
layers of Windows images, are left out, as a push leaves them out. Several copies may write into
one directory at once: each locks the directory while it adds its entries to index.json.

A chalkos image goes with every manifest of its format, such as a container image's contract,
the OCI referrer of its runnable manifest. Reading a container image costs a referrers lookup and
a read of the contract at the source, and each registry destination a referrers lookup and a
read of each referrer, which tell whether it holds the image already. To a registry, copy pushes
each manifest by digest, the root first, and the tag last, as chalkbuild push does. In a
directory each referrer gets an index.json entry of its artifact type and no name, where --from
finds it; containerd's image import skips such an entry, unless ctr images import --digests
imports it as an image of its own. A chalkos image that does not resolve, such as a runnable
image without its contract, fails its copy. An index of chalkos images goes with all of them. Any other image, a KubeVirt containerDisk included, is
copied as it is. copy copies no cosign signatures; cosign copy copies those.

copy prints a line for each reference and destination: copied, with a chalkos image's format and
referrers when it has any, or held already when the destination has the digest under that name
and every referrer. It goes on after a failed copy, prints its error, and exits with 1 once every
copy has run. --ca and --client-file apply to the --to registries alone.

` + registryText

const copyExample = `  # Copy a cluster's images into a directory, to carry them into an air gap.
  yq 'select(.kind == "Cluster") | .spec.images[]' cluster/cluster.yaml >refs.txt
  chalkbuild copy --refs refs.txt --to images/containers

  # Push them to every endpoint of a cluster registry.
  chalkbuild copy --from images/containers --refs refs.txt --client-file admin.json \
    --to '[fdc8:a1b2:c3d4:ff::11]:5000' --to '[fdc8:a1b2:c3d4:ff::12]:5000'

  # Copy one image from its registry straight into a cluster registry.
  chalkbuild copy --client-file admin.json --to 192.168.1.11:5000 \
    registry.k8s.io/pause:3.10@sha256:<digest>

  # Copy a container image with its contract into a directory.
  chalkbuild copy --to images/containers ghcr.io/example/lab-container:v1.2.0@sha256:<digest>`

const signLong = `Copies an image directory, as nix build makes it, to a new directory and signs the copy with a
Secure Boot db key: the boot loader (/EFI/BOOT/BOOT*.EFI) and the UKIs (/EFI/Linux/*.efi) on the
ESP of its raw image and, in the installer's directory, of its ISO. No other file on the ESP gains
the signature. The raw image and the ISO are copied without their holes and the other entries
with symlinks resolved, so the copy holds no link into the Nix store and the input stays as it
is. chalkbuild then checks the UKI and the boot loader of each signed image against --cert, as
firmware with that certificate in db would. The output directory must not exist; when anything
fails, or Ctrl-C stops the command, it is removed again. The command needs no secrets file or
client file.

Given an OCI image layout, as chalkbuild oci writes it, it signs copies of the UKI and boot-loader
layers, checks them against --cert, and writes a new layout with them in place of the old layers
and a new manifest; the store, hash tree and contract layers are copied as they are. It prints the
new manifest's digest.

sign signs images of the disk format alone: it refuses a container image's layout or image
directory, which has no UKI or boot loader.`

const signExample = `  # Sign the build of the node-metal image into the directory the cluster files name.
  chalkbuild sign --key db.key --cert db.crt images/node-metal images/node-metal-signed

  # Sign the installer, raw image and ISO.
  chalkbuild sign --key db.key --cert db.crt installer installer-signed

  # Sign an OCI image layout.
  chalkbuild sign --key db.key --cert db.crt oci/node-metal oci/node-metal-signed`

const bootstrapCALong = `A Bootstrap CA limits who installs an image: a node that boots an image with one, through
mkImages's bootstrapCA, accepts in maintenance mode only clients whose certificate it issued. It
plays no part once the node is installed, so a cluster CA rotation leaves it, and the images, as
they are. The image builder keeps its key offline, encrypted with age, and issues a client
certificate to each cluster or team that installs the images. chalkctl presents the client the
node asks for, from the Cluster's spec.bootstrapClients or --bootstrap-client.`

const bootstrapCAExample = `  chalkbuild bootstrap-ca new --name "acme bootstrap 2027" --out bootstrap --recipient age1pq14kgtl9cuzczsjzk5s72...
  chalkbuild bootstrap-ca client --ca bootstrap/bootstrap-ca.pem --ca-key bootstrap/bootstrap-ca.key.age \
    --name prod-installer --out prod-installer.pem`

const bootstrapCANewLong = `Creates a Bootstrap CA, a self-signed ECDSA P-256 CA valid for ten years that issues client
certificates alone. It writes two files to --out: bootstrap-ca.pem, the certificate alone, which
mkImages's bootstrapCA names, and bootstrap-ca.key.age, the key, encrypted to the --recipient
keys with age. It prints the certificate's SHA-256 fingerprint; chalkd prints its first eight
digits in maintenance mode. Neither file may exist: a CA is created once, and images carry its
certificate. To replace it, create a new one in another directory and build images with both
certificates in bootstrapCA until no machine waits on an old image.`

const bootstrapCANewExample = `  chalkbuild bootstrap-ca new --name "acme bootstrap 2027" --out bootstrap --recipient age1pq14kgtl9cuzczsjzk5s72...

  # Encrypt the key to two people: yourself and a colleague.
  chalkbuild bootstrap-ca new --name "acme bootstrap 2027" --out bootstrap \
    --recipient "$(age-keygen -y ~/.config/sops/age/keys.txt)" --recipient age1pq14kgtl9cuzczsjzk5s72...`

const bootstrapCAClientLong = `Issues a client certificate of a Bootstrap CA for the installer of a cluster or team, and writes
it with its key to --out, a new file readable by its owner alone. chalkctl presents it to a node
in maintenance mode whose image carries the CA, when the Cluster's spec.bootstrapClients or
--bootstrap-client names the file; the chalkos controller reads it from a kubernetes.io/tls
Secret instead. The certificate is valid for a year unless --ttl says otherwise, and never beyond
the CA. A node in maintenance mode has no list of revoked certificates, so a client that leaks
installs machines until it expires; replace the CA then. --ca-key is decrypted with the --identity
files, or else with the age identities found where SOPS finds them.`

const bootstrapCAClientExample = `  chalkbuild bootstrap-ca client --ca bootstrap/bootstrap-ca.pem --ca-key bootstrap/bootstrap-ca.key.age \
    --name prod-installer --out prod-installer.pem

  # A client for one day of installs.
  chalkbuild bootstrap-ca client --ca bootstrap/bootstrap-ca.pem --ca-key bootstrap/bootstrap-ca.key.age \
    --identity lab-ca-admin.txt --name lab-installer --ttl 24h --out lab-installer.pem`
