package clustersecrets

import (
	"crypto/hkdf"
	"crypto/sha256"
	"errors"
	"strings"
)

// RecoverySecretSize is the size in bytes of the secret from which recovery keys are derived.
const RecoverySecretSize = 32

// modhex is the alphabet systemd uses for recovery keys. Its letters are in the same place on most
// keyboard layouts.
const modhex = "cbdefghijklnrtuv"

// RecoveryKey derives a node's recovery key from the cluster's recovery secret and the node's name,
// so adding a node does not change the secrets file. The format is that of systemd-cryptenroll
// --recovery-key: 32 bytes as 8 groups of 8 modhex characters, separated by dashes.
func RecoveryKey(secret []byte, node string) (string, error) {
	if len(secret) != RecoverySecretSize {
		return "", errors.New("the recovery secret must be 32 bytes")
	}
	// A NUL separates the label from the node's name in the info. A name with a NUL could be read
	// as another info, so refuse it.
	if strings.Contains(node, "\x00") {
		return "", errors.New("the node name must not contain a NUL byte")
	}
	key, err := hkdf.Key(sha256.New, secret, nil, "chalkos recovery key\x00"+node, 32)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	for i, c := range key {
		if i > 0 && i%4 == 0 {
			b.WriteByte('-')
		}
		b.WriteByte(modhex[c>>4])
		b.WriteByte(modhex[c&0xf])
	}
	return b.String(), nil
}
