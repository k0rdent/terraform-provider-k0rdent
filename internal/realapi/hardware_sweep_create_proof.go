package realapi

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/sdk/recovery"
)

const sweepCreateProof = "create-proof"

// SweepCreateProof ties a create token to the object's exact API address.
type SweepCreateProof struct {
	Object  SweepObject
	receipt string
	digest  [sha256.Size]byte
}

// HasReceipt reports whether the proof is tied to a specific create receipt.
func (p SweepCreateProof) HasReceipt() bool { return p.receipt != "" }

// Matches reports whether a read carries the token sent by this create.
func (p SweepCreateProof) Matches(token string) bool {
	return token != "" && sha256.Sum256([]byte(token)) == p.digest
}

// sweepCreateProofLine saves only a digest, so the journal need not contain the token.
func sweepCreateProofLine(o SweepObject, req *http.Request, receipt string) (string, error) {
	if req.Body == nil {
		return "", nil
	}
	raw, err := io.ReadAll(req.Body)
	err = errors.Join(err, req.Body.Close())
	if err != nil {
		return "", fmt.Errorf("read %s create before sending it: %w", o.Kind, err)
	}
	req.Body = io.NopCloser(bytes.NewReader(raw))
	o, token := sweepCreateProofFromBody(o, raw)
	if token == "" {
		return "", nil
	}
	digest := sha256.Sum256([]byte(token))
	fields := sweepObjectFields(sweepCreateProof, o)
	fields[3] = hex.EncodeToString(digest[:])
	fields = append(fields, receipt)
	if !validSweepFields(fields) {
		return "", errors.New("invalid hardware sweep create proof")
	}
	return strings.Join(fields, "\t"), nil
}

// RecordRecoveredSweepUID records the UID and closes its pending create.
func RecordRecoveredSweepUID(list SweepList, proof SweepCreateProof, o SweepObject) error {
	scope := o
	scope.UID = ""
	if scope != proof.Object {
		return errors.New("the recovered object does not match the create address")
	}
	fields, err := sweepUIDFields(o)
	if err != nil {
		return err
	}
	if proof.receipt == "" {
		return appendSweepLine(list, fields...)
	}
	if !validSweepFields(fields) {
		return errors.New("invalid recovered hardware sweep UID")
	}
	line := strings.Join(fields, "\t") + "\n" + strings.Join([]string{sweepCreateAnswered, proof.receipt}, "\t")
	return appendCheckedSweepLine(list, line, func(f *os.File) error {
		pending, err := sweepPendingInFile(f)
		if err != nil {
			return err
		}
		if pending[proof.receipt] == "" {
			return fmt.Errorf("sweep create receipt %q is already closed", proof.receipt)
		}
		return nil
	})
}

func sweepCreateProofFromBody(o SweepObject, raw []byte) (SweepObject, string) {
	var body struct {
		ID   string
		Tags map[string]any
	}
	if json.Unmarshal(raw, &body) != nil {
		return o, ""
	}
	token, ok := body.Tags[recovery.CreateTokenTag].(string)
	o.ID = body.ID
	if !ok || checkSweepScope(o) != nil {
		return o, ""
	}
	return o, token
}

func parseSweepCreateProof(fields []string) (SweepCreateProof, error) {
	bad := errors.New("invalid hardware sweep create proof")
	if (len(fields) != 7 && len(fields) != 8) || !validSweepFields(fields) {
		return SweepCreateProof{}, bad
	}
	var proof SweepCreateProof
	if len(fields[3]) != hex.EncodedLen(len(proof.digest)) {
		return SweepCreateProof{}, bad
	}
	if _, err := hex.Decode(proof.digest[:], []byte(fields[3])); err != nil {
		return SweepCreateProof{}, bad
	}
	proof.Object = sweepObjectFromFields(fields)
	proof.Object.UID = ""
	if len(fields) == 8 {
		proof.receipt = fields[7]
	}
	return proof, checkSweepScope(proof.Object)
}
