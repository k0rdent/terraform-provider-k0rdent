package provider

import (
	"bytes"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"slices"
	"strings"

	"google.golang.org/protobuf/encoding/protowire"
)

const relayStatusPeek = 1 << 10

var authenticatorRefusal = apiStatus{Kind: "Status", Status: "Failure", Message: "Unauthorized", Reason: "Unauthorized", Code: http.StatusUnauthorized}

// Only the API server authentication filter's 401 proves no handler ran. See ADR 7.
func tokenRefused(out *http.Request, resp *http.Response) bool {
	if resp.StatusCode != http.StatusUnauthorized || slices.Contains(strings.Split(out.URL.Path, "/"), "proxy") {
		return false
	}
	head, err := io.ReadAll(io.LimitReader(resp.Body, relayStatusPeek+1))
	resp.Body = struct {
		io.Reader
		io.Closer
	}{io.MultiReader(bytes.NewReader(head), resp.Body), resp.Body}
	if err != nil || len(head) > relayStatusPeek {
		return false
	}
	status, ok := decodeAPIStatus(head)
	return ok && status == authenticatorRefusal
}

type apiStatus struct {
	Kind    string `json:"kind"`
	Status  string `json:"status"`
	Message string `json:"message"`
	Reason  string `json:"reason"`
	Code    int64  `json:"code"`
}

var k8sProtobufPrefix = []byte("k8s\x00")

func decodeAPIStatus(b []byte) (apiStatus, bool) {
	var s apiStatus
	unknown, isProtobuf := bytes.CutPrefix(b, k8sProtobufPrefix)
	if !isProtobuf {
		return s, json.Unmarshal(b, &s) == nil
	}
	var raw []byte
	ok := eachProtobufField(unknown, func(num protowire.Number, v []byte, _ uint64) bool {
		switch num {
		case 1:
			return eachProtobufField(v, func(num protowire.Number, v []byte, _ uint64) bool {
				if num == 2 {
					s.Kind = string(v)
				}
				return true
			})
		case 2:
			raw = v
		}
		return true
	})
	ok = ok && eachProtobufField(raw, func(num protowire.Number, v []byte, n uint64) bool {
		switch num {
		case 2:
			s.Status = string(v)
		case 3:
			s.Message = string(v)
		case 4:
			s.Reason = string(v)
		case 6:
			var valid bool
			s.Code, valid = protobufStatusCode(n)
			return valid
		}
		return true
	})
	return s, ok
}

// Protobuf sign-extends negative int32 values before encoding them as varints.
func protobufStatusCode(n uint64) (int64, bool) {
	if n <= math.MaxInt32 {
		return int64(n), true
	}
	if complement := ^n; complement <= math.MaxInt32 {
		return -1 - int64(complement), true
	}
	return 0, false
}

func eachProtobufField(b []byte, f func(num protowire.Number, v []byte, n uint64) bool) bool {
	for len(b) > 0 {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 {
			return false
		}
		b = b[n:]
		var v []byte
		var x uint64
		switch typ {
		case protowire.BytesType:
			v, n = protowire.ConsumeBytes(b)
		case protowire.VarintType:
			x, n = protowire.ConsumeVarint(b)
		default:
			n = protowire.ConsumeFieldValue(num, typ, b)
		}
		if n < 0 || !f(num, v, x) {
			return false
		}
		b = b[n:]
	}
	return true
}
