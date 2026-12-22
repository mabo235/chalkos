package flavor

import (
	"github.com/spf13/cobra"

	"github.com/chalkos-dev/chalkos/pkg/pki"
)

// Credentials are what a command authenticates with.
type Credentials string

// The credentials a command can declare. A client file works for commands that need its role or a
// lower one. The secrets file works for every command that takes credentials.
const (
	// NoCredentials is for a command that takes neither the secrets file nor a client file.
	NoCredentials Credentials = "none"
	// SecretsFile is for a command that takes only the secrets file.
	SecretsFile Credentials = "secrets"
	Reader      Credentials = Credentials(pki.RoleReader)
	Operator    Credentials = Credentials(pki.RoleOperator)
	Admin       Credentials = Credentials(pki.RoleAdmin)
)

// Role returns the lowest client file role that the credentials accept. It is "" for NoCredentials
// and SecretsFile, which accept no client file.
func (c Credentials) Role() pki.Role {
	switch c {
	case Reader, Operator, Admin:
		return pki.Role(c)
	}
	return ""
}

// Meta is what a command declares about itself in its annotations. chalkctl uses it to generate the
// help's sentences about credentials and confirmation, and to register --yes on a command that
// confirms.
type Meta struct {
	Credentials Credentials
	// Confirms says when a destructive command asks on the terminal. It completes a sentence that
	// starts with "The command", such as "asks for the node's name before it wipes the volume".
	// Host.Confirm does the asking. It is empty for a command that destroys nothing.
	Confirms string
}

// The annotations that store a command's Meta.
const (
	credentialsAnnotation = "chalkos.dev/credentials"
	confirmsAnnotation    = "chalkos.dev/confirms"
)

// Annotations returns m as annotations, for cobra.Command.Annotations.
func (m Meta) Annotations() map[string]string {
	a := map[string]string{credentialsAnnotation: string(m.Credentials)}
	if m.Confirms != "" {
		a[confirmsAnnotation] = m.Confirms
	}
	return a
}

// MetaOf returns the Meta that cmd declares. Its Credentials are empty if cmd declares none.
func MetaOf(cmd *cobra.Command) Meta {
	return Meta{Credentials: Credentials(cmd.Annotations[credentialsAnnotation]), Confirms: cmd.Annotations[confirmsAnnotation]}
}
