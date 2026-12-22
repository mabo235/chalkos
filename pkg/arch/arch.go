// Package arch lists the architectures chalkos builds images for, with the names and numbers that
// other formats use for them. To add an architecture, add its row to All.
package arch

import (
	"debug/pe"
	"runtime"
	"strings"
)

// Arch is an architecture chalkos builds images for.
type Arch struct {
	// Name is the architecture's name in systemd, os-release and an image's header, such as x86-64.
	// The partition types that repart uses for the store are derived from it: usr-<Name> and
	// usr-<Name>-verity.
	Name string
	// GOARCH is Go's name for the architecture.
	GOARCH string
	// PEMachine is the PE machine type of the architecture's EFI binaries, such as a UKI or a boot
	// loader.
	PEMachine uint16
	// BootLoader is the name of the file in /EFI/BOOT that the firmware starts from an ESP.
	BootLoader string
	// Usr and UsrVerity are the GPT partition types of a store slot's data and hash tree
	// partitions.
	Usr, UsrVerity string
}

// All lists the architectures chalkos builds images for. Callers must not modify it.
var All = []Arch{
	{
		Name: "x86-64", GOARCH: "amd64", PEMachine: pe.IMAGE_FILE_MACHINE_AMD64, BootLoader: "BOOTX64.EFI",
		Usr: "8484680c-9521-48c6-9c11-b0720656f69e", UsrVerity: "77ff5f63-e7b6-4633-acf4-1565b864c0e6",
	},
	{
		Name: "arm64", GOARCH: "arm64", PEMachine: pe.IMAGE_FILE_MACHINE_ARM64, BootLoader: "BOOTAA64.EFI",
		Usr: "b0e01050-ee5f-4390-949a-9101b17104e9", UsrVerity: "6e11a4e7-fbca-4ded-b9e9-e1a512bb664e",
	},
}

func find(match func(Arch) bool) (Arch, bool) {
	for _, a := range All {
		if match(a) {
			return a, true
		}
	}
	return Arch{}, false
}

// ByName finds an architecture by its name, such as x86-64.
func ByName(name string) (Arch, bool) {
	return find(func(a Arch) bool { return a.Name == name })
}

// ByGOARCH finds an architecture by the name that Go and OCI image configs use, such as amd64.
func ByGOARCH(goarch string) (Arch, bool) {
	return find(func(a Arch) bool { return a.GOARCH == goarch })
}

// ByPEMachine finds an architecture by the PE machine type of its EFI binaries.
func ByPEMachine(machine uint16) (Arch, bool) {
	return find(func(a Arch) bool { return a.PEMachine == machine })
}

// ByStoreType finds an architecture by the GPT partition type of a store slot, given in lower case.
// verity reports whether it is the type of the hash tree partition.
func ByStoreType(typ string) (a Arch, verity, ok bool) {
	a, ok = find(func(a Arch) bool { return typ == a.Usr || typ == a.UsrVerity })
	return a, ok && typ == a.UsrVerity, ok
}

// ByRepartType finds an architecture by repart's name for a store partition type, usr-<Name> or
// usr-<Name>-verity. verity reports whether it is the type of the hash tree partition.
func ByRepartType(typ string) (a Arch, verity, ok bool) {
	name, ok := strings.CutPrefix(typ, "usr-")
	if !ok {
		return Arch{}, false, false
	}
	name, verity = strings.CutSuffix(name, "-verity")
	a, ok = ByName(name)
	return a, verity && ok, ok
}

// Default is the architecture of a node whose cluster files do not set one.
const Default = "x86-64"

// Names returns the names of all architectures, in the order of All.
func Names() []string {
	names := make([]string, 0, len(All))
	for _, a := range All {
		names = append(names, a.Name)
	}
	return names
}

// Native returns the architecture the running program was built for. It returns the zero Arch when
// chalkos builds no images for that architecture.
func Native() Arch {
	a, _ := ByGOARCH(runtime.GOARCH)
	return a
}
