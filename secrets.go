package main

// Secrets kept in the database: the server's signing key and the tokens of
// saved agents. On Windows they are encrypted with the operating system's
// secret storage (DPAPI), so only the Windows account that runs MCPTracker can
// read them. Elsewhere there is no such storage a background service can rely
// on, so they are protected by the file mode of the database (0600, owner
// only; see ownerOnlyFiles). SECURITY.md documents this.

import (
	"encoding/base64"
	"errors"
	"strings"
)

const sealedPrefix = "dpapi:"

var errNotSealed = errors.New("no secret storage on this system")

// sealSecret encrypts a secret for storage where the system can do that.
func sealSecret(plain string) (string, error) {
	if plain == "" {
		return "", nil
	}
	b, err := osProtect([]byte(plain))
	if errors.Is(err, errNotSealed) {
		return plain, nil
	} else if err != nil {
		return "", err
	}
	return sealedPrefix + base64.StdEncoding.EncodeToString(b), nil
}

func openSecret(stored string) (string, error) {
	enc, ok := strings.CutPrefix(stored, sealedPrefix)
	if !ok {
		return stored, nil // written before v4.7, or on a system without secret storage
	}
	b, err := base64.StdEncoding.DecodeString(enc)
	if err != nil {
		return "", err
	}
	plain, err := osUnprotect(b)
	if err != nil {
		return "", err
	}
	return string(plain), nil
}
