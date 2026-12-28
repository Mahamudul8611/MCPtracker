package main

// The server's own Ed25519 identity. Its public key is published in the NLIP
// capabilities (/.well-known/nlip) so a client can check that a reply really
// came from this server (ECMA-434 7.1.2, and the non-repudiation part of G6);
// it also signs every audit entry (G8 / proposed node P3).

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"log"
)

type ServerIdentity struct {
	priv ed25519.PrivateKey
	Pub  ed25519.PublicKey
}

func loadOrCreateIdentity(s *Store) (*ServerIdentity, error) {
	row, err := s.QueryOne("SELECT value FROM server_settings WHERE key = 'identity_ed25519_seed'")
	if err == nil {
		stored := toString(row["value"])
		plain, oerr := openSecret(stored)
		if oerr != nil {
			return nil, fmt.Errorf("the stored server identity key can't be opened by this user account: %w", oerr)
		}
		if seed, derr := base64.StdEncoding.DecodeString(plain); derr == nil && len(seed) == ed25519.SeedSize {
			if sealed, serr := sealSecret(plain); serr == nil && sealed != plain && stored == plain {
				// Written before v4.7: encrypt it now, keeping the same key.
				if _, err := s.Exec("UPDATE server_settings SET value = ? WHERE key = 'identity_ed25519_seed'", sealed); err != nil {
					log.Printf("[mcptracker] WARNING: could not encrypt the stored server identity key: %v", err)
				}
			}
			priv := ed25519.NewKeyFromSeed(seed)
			return &ServerIdentity{priv: priv, Pub: priv.Public().(ed25519.PublicKey)}, nil
		}
		return nil, errors.New("stored server identity key is corrupt")
	}
	if err != ErrNotFound {
		return nil, err
	}
	seed := make([]byte, ed25519.SeedSize)
	if _, err := rand.Read(seed); err != nil {
		return nil, err
	}
	stored, err := sealSecret(base64.StdEncoding.EncodeToString(seed))
	if err != nil {
		return nil, err
	}
	if _, err := s.Exec("INSERT INTO server_settings (key, value) VALUES ('identity_ed25519_seed', ?)", stored); err != nil {
		return nil, err
	}
	priv := ed25519.NewKeyFromSeed(seed)
	return &ServerIdentity{priv: priv, Pub: priv.Public().(ed25519.PublicKey)}, nil
}

func (id *ServerIdentity) Sign(msg []byte) string {
	return base64.StdEncoding.EncodeToString(ed25519.Sign(id.priv, msg))
}

func (id *ServerIdentity) Verify(msg []byte, sigB64 string) bool {
	sig, err := base64.StdEncoding.DecodeString(sigB64)
	return err == nil && ed25519.Verify(id.Pub, msg, sig)
}

func (id *ServerIdentity) PublicKeyB64() string { return base64.StdEncoding.EncodeToString(id.Pub) }

func toString(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case []byte:
		return string(x)
	case nil:
		return ""
	}
	return ""
}

func temporaryIdentity() *ServerIdentity {
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	return &ServerIdentity{priv: priv, Pub: priv.Public().(ed25519.PublicKey)}
}
