package main

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"os/user"
	"path/filepath"
	"strings"

	"github.com/ProtonMail/go-crypto/openpgp/armor"
	openpgp "github.com/ProtonMail/go-crypto/openpgp/v2"
)

func verifyDetachedSignature(signature, data []byte, fingerprint string, e env) error {
	keys, err := releasePublicKeys(e)
	if err != nil {
		return err
	}
	var packets io.Reader = bytes.NewReader(signature)
	if bytes.HasPrefix(bytes.TrimSpace(signature), []byte("-----BEGIN PGP SIGNATURE-----")) {
		block, decodeErr := armor.Decode(packets)
		if decodeErr != nil {
			return decodeErr
		}
		if block.Type != "PGP SIGNATURE" {
			return errors.New("invalid detached signature armor type")
		}
		packets = block.Body
	}
	message, err := openpgp.VerifyDetachedSignatureReader(keys, bytes.NewReader(data), packets, nil)
	if err != nil {
		return err
	}
	if _, err := io.Copy(io.Discard, message.UnverifiedBody); err != nil {
		return err
	}
	for _, candidate := range message.SignatureCandidates {
		if candidate.SignatureError != nil || candidate.SignedBy == nil {
			continue
		}
		key := candidate.SignedBy
		if matchFingerprint(key.PublicKey.Fingerprint, fingerprint) ||
			matchFingerprint(key.Entity.PrimaryKey.Fingerprint, fingerprint) {
			return nil
		}
	}
	return errors.New("no valid signature from the configured release key")
}

func matchFingerprint(raw []byte, fingerprint string) bool {
	return strings.EqualFold(hex.EncodeToString(raw), fingerprint)
}

func releasePublicKeys(e env) (openpgp.EntityList, error) {
	home := e["GNUPGHOME"]
	if home == "" {
		base := e["HOME"]
		if base == "" {
			current, err := user.Current()
			if err != nil {
				return nil, err
			}
			base = current.HomeDir
		}
		home = filepath.Join(base, ".gnupg")
	}
	root, err := os.OpenRoot(home)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	// GnuPG uses the legacy ring alone when the keybox cannot be found.
	raw, err := root.ReadFile("pubring.kbx")
	if errors.Is(err, os.ErrNotExist) {
		ring, openErr := root.Open("pubring.gpg")
		if openErr != nil {
			return nil, openErr
		}
		defer ring.Close()
		return openpgp.ReadKeyRing(ring)
	}
	if err != nil {
		return nil, err
	}
	return readPublicKeybox(raw)
}

// readPublicKeybox extracts the OpenPGP packet stream from version-one KBX
// blobs. The packets themselves are parsed and validated by OpenPGP.
func readPublicKeybox(raw []byte) (openpgp.EntityList, error) {
	const (
		headerSize  = 32
		openPGPBlob = 2
	)
	if len(raw) < headerSize || raw[4] != 1 || raw[5] != 1 || string(raw[8:12]) != "KBXf" {
		return nil, errors.New("invalid GnuPG keybox header")
	}
	var keys openpgp.EntityList
	for len(raw) > 0 {
		if len(raw) < 5 {
			return nil, errors.New("truncated GnuPG keybox record")
		}
		size := int(binary.BigEndian.Uint32(raw[:4]))
		if size < 5 || size > len(raw) {
			return nil, errors.New("invalid GnuPG keybox record length")
		}
		record := raw[:size]
		raw = raw[size:]
		if record[4] != openPGPBlob {
			continue
		}
		entries, err := readOpenPGPKeyboxRecord(record)
		if err != nil {
			return nil, err
		}
		keys = append(keys, entries...)
	}
	return keys, nil
}

func readOpenPGPKeyboxRecord(record []byte) (openpgp.EntityList, error) {
	const blobHeader = 16
	if len(record) < blobHeader || record[5] != 1 {
		return nil, errors.New("invalid OpenPGP keybox record")
	}
	offset := int(binary.BigEndian.Uint32(record[8:12]))
	length := int(binary.BigEndian.Uint32(record[12:16]))
	if offset < blobHeader || offset > len(record) || length <= 0 || length > len(record)-offset {
		return nil, errors.New("invalid OpenPGP keybox packet range")
	}
	return openpgp.ReadKeyRing(bytes.NewReader(record[offset : offset+length]))
}
