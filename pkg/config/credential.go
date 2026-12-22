package config

import (
	"fmt"
	"strings"
)

// CredentialPrefix is the ID that a granted unit's LoadCredential= gives its credentials directory.
// systemd loads each file in it as the credential <CredentialPrefix>_<file>. The Nix module's
// LoadCredential= must use the same prefix, or CheckCredential checks the wrong name.
const CredentialPrefix = "secret"

// CredentialFile returns the name of the file with ref's value in a granted unit's credentials
// directory.
func CredentialFile(ref SecretRef) string { return ref.Name + "." + ref.Key }

// CheckCredential refuses a reference whose file cannot become a credential. systemd fails a unit
// if a file in its credentials directory has an invalid credential ID. The Secret's name and the
// key must not start with a dot either, because the slot package's temporary files do.
func CheckCredential(ref SecretRef) error {
	if ref.Name == "" || ref.Key == "" || strings.HasPrefix(ref.Name, ".") || strings.HasPrefix(ref.Key, ".") ||
		!credentialNameValid(CredentialPrefix+"_"+CredentialFile(ref)) {
		return fmt.Errorf("key %q of Secret %q cannot name a credential: use printable ASCII without / or :, not starting with a dot, at most %d bytes for Secret and key together", ref.Key, ref.Name, maxCredentialName-len(CredentialPrefix)-2)
	}
	return nil
}

// maxCredentialName is systemd's FDNAME_MAX and NAME_MAX. Both limit a credential name.
const maxCredentialName = 255

// credentialNameValid mirrors systemd's credential_name_valid. A name must be a valid file name:
// not empty, . or .., without / and at most NAME_MAX bytes. It must also be a valid fd name: only
// bytes 32 to 126, without a colon.
func credentialNameValid(s string) bool {
	if s == "" || s == "." || s == ".." || len(s) > maxCredentialName {
		return false
	}
	for i := 0; i < len(s); i++ {
		if c := s[i]; c < ' ' || c > '~' || c == ':' || c == '/' {
			return false
		}
	}
	return true
}
