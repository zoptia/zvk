package main

import (
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"

	"golang.org/x/crypto/blake2b"
)

// verifyMinisign verifies a minisign signature (`minisigText`) against `data`,
// using the public key encoded in `pubkeyB64`. Supports both raw Ed25519 (`Ed`)
// and BLAKE2b-512-prehashed Ed25519 (`ED`) — Zig nightly tarballs use the
// prehashed form.
//
// The global signature (line 4) over the file signature and the trusted comment
// (line 3) is verified too, and when wantFile is non-empty the comment's
// "file:" field must name it. That binds the signature to one artifact, so a
// compromised index cannot pass off another validly signed file (an older
// release, another target) under a new name.
func verifyMinisign(data, minisigText []byte, pubkeyB64, wantFile string) error {
	// Pubkey layout: 2-byte algo "Ed" + 8-byte key_id + 32-byte raw key.
	pkRaw, err := base64.StdEncoding.DecodeString(pubkeyB64)
	if err != nil {
		return fmt.Errorf("pubkey base64: %w", err)
	}
	if len(pkRaw) != 42 {
		return fmt.Errorf("pubkey length: got %d, want 42", len(pkRaw))
	}
	if string(pkRaw[0:2]) != "Ed" {
		return fmt.Errorf("unsupported pubkey algo: %q", pkRaw[0:2])
	}
	pkKeyID := pkRaw[2:10]
	pkBytes := ed25519.PublicKey(pkRaw[10:42])

	// Signature is on line 2 (after the untrusted-comment line).
	lines := strings.Split(string(minisigText), "\n")
	if len(lines) < 2 {
		return errors.New("malformed minisig: too few lines")
	}
	sigRaw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(lines[1]))
	if err != nil {
		return fmt.Errorf("sig base64: %w", err)
	}
	if len(sigRaw) != 74 {
		return fmt.Errorf("sig length: got %d, want 74", len(sigRaw))
	}
	sigAlgo := string(sigRaw[0:2])
	sigKeyID := sigRaw[2:10]
	sigBytes := sigRaw[10:74]

	for i := range pkKeyID {
		if pkKeyID[i] != sigKeyID[i] {
			return errors.New("key ID mismatch between pubkey and signature")
		}
	}

	switch sigAlgo {
	case "ED":
		digest := blake2b.Sum512(data)
		if !ed25519.Verify(pkBytes, digest[:], sigBytes) {
			return errors.New("ed25519 prehashed signature invalid")
		}
	case "Ed":
		if !ed25519.Verify(pkBytes, data, sigBytes) {
			return errors.New("ed25519 signature invalid")
		}
	default:
		return fmt.Errorf("unsupported signature algo: %q", sigAlgo)
	}

	// Lines 3–4: "trusted comment: <text>" and its global signature.
	const prefix = "trusted comment: "
	if len(lines) < 4 || !strings.HasPrefix(lines[2], prefix) {
		return errors.New("malformed minisig: missing trusted comment")
	}
	comment := strings.TrimSuffix(strings.TrimPrefix(lines[2], prefix), "\r")
	globalSig, err := base64.StdEncoding.DecodeString(strings.TrimSpace(lines[3]))
	if err != nil || len(globalSig) != ed25519.SignatureSize {
		return errors.New("malformed minisig: bad global signature")
	}
	if !ed25519.Verify(pkBytes, append(append([]byte{}, sigBytes...), comment...), globalSig) {
		return errors.New("trusted comment signature invalid")
	}
	if wantFile != "" {
		file := ""
		for _, field := range strings.Fields(comment) {
			if v, ok := strings.CutPrefix(field, "file:"); ok {
				file = v
			}
		}
		if file != wantFile {
			return fmt.Errorf("signature is for %q, not %q", file, wantFile)
		}
	}
	return nil
}
