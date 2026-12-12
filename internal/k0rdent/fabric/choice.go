// Package fabric shares wire decoding for network fabric choices.
package fabric

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"strings"
)

// Choice is a decoded fabric variant together with the kind that selected it and
// any fields kept for a newer server.
type Choice struct {
	Kind    string
	Variant any
	Unknown map[string]json.RawMessage
}

// Fabric kind values that name the network fabric in a request or reply.
const (
	KindEVPN       = "evpn"
	KindInfiniBand = "infiniband"
	KindNVLink     = "nvlink"
)

// Blocks holds the raw settings of every known fabric as they appear together
// in one wire object, so a decoder can check exclusivity before choosing a
// variant.
type Blocks struct {
	EVPN       json.RawMessage `json:"evpn"`
	InfiniBand json.RawMessage `json:"infiniband"`
	NVLink     json.RawMessage `json:"nvlink"`
}

func present(raw json.RawMessage) bool {
	return raw != nil && strings.TrimSpace(string(raw)) != "null"
}

// CheckExclusive rejects settings for a different known fabric.
func (blocks Blocks) CheckExclusive(kind string) error {
	var conflicting bool
	switch kind {
	case KindEVPN:
		conflicting = present(blocks.InfiniBand) || present(blocks.NVLink)
	case KindInfiniBand:
		conflicting = present(blocks.EVPN) || present(blocks.NVLink)
	case KindNVLink:
		conflicting = present(blocks.EVPN) || present(blocks.InfiniBand)
	}
	if conflicting {
		return fmt.Errorf("%s network contains settings for another fabric", kind)
	}
	return nil
}

func (blocks Blocks) validate(kind string) error {
	if err := blocks.CheckExclusive(kind); err != nil {
		return err
	}
	switch kind {
	case "":
		return errors.New("missing network kind")
	case KindEVPN:
		if !present(blocks.EVPN) {
			return errors.New("missing EVPN settings")
		}
		var service struct {
			Type string `json:"type"`
		}
		if err := json.Unmarshal(blocks.EVPN, &service); err != nil {
			return err
		}
		if service.Type == "" {
			return errors.New("missing EVPN service type")
		}
	case KindInfiniBand:
		if !present(blocks.InfiniBand) {
			return errors.New("missing InfiniBand settings")
		}
	case KindNVLink:
		if blocks.NVLink != nil && !present(blocks.NVLink) {
			return errors.New("NVLink settings must be an object when present")
		}
	}
	return nil
}

// Decode selects a fabric variant and preserves unfamiliar fields.
func Decode[Fields, EVPN, InfiniBand, NVLink any](kind string, blocks Blocks, data []byte) (choice Choice, err error) {
	if err = blocks.validate(kind); err != nil {
		return Choice{}, err
	}
	choice.Kind = kind
	switch kind {
	case KindEVPN:
		choice.Variant, err = decodeNetworkVariant[EVPN](data)
	case KindInfiniBand:
		choice.Variant, err = decodeNetworkVariant[InfiniBand](data)
	case KindNVLink:
		choice.Variant, err = decodeNetworkVariant[NVLink](data)
	default:
		choice.Unknown, err = UnknownFields[Fields](data)
	}
	return choice, err
}

// UnknownFields returns the fields of data that the Fields type does not
// declare, so settings from a newer server survive a read and write. It fails
// when data is not a JSON object.
func UnknownFields[Fields any](data []byte) (map[string]json.RawMessage, error) {
	var unknown map[string]json.RawMessage
	if err := json.Unmarshal(data, &unknown); err != nil {
		return nil, err
	}
	for field := range reflect.TypeFor[Fields]().Fields() {
		name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
		if field.IsExported() && name != "" {
			delete(unknown, name)
		}
	}
	return unknown, nil
}

func decodeNetworkVariant[V any](data []byte) (any, error) {
	var variant V
	err := json.Unmarshal(data, &variant)
	return variant, err
}

// MarshalKind encodes a fabric observation whose kind still matches its variant.
func MarshalKind[Fields any](value Fields, kind string, choice Choice) ([]byte, error) {
	if choice.Kind != "" && choice.Kind != kind {
		return nil, errors.New("network kind no longer matches the selected variant")
	}
	return Marshal(value, choice)
}

// Marshal encodes value and merges in the fields preserved in choice so that
// settings from a newer server survive a read and write. A variant that cannot
// be encoded is reported as an error.
func Marshal[Fields any](value Fields, choice Choice) ([]byte, error) {
	body, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	fields := maps.Clone(choice.Unknown)
	if choice.Variant != nil {
		variant, encodeErr := json.Marshal(choice.Variant)
		if encodeErr != nil {
			return nil, encodeErr
		}
		fields, err = UnknownFields[Fields](variant)
		if err != nil {
			return nil, err
		}
	}
	if len(fields) == 0 {
		return body, nil
	}
	if err = json.Unmarshal(body, &fields); err != nil {
		return nil, err
	}
	return json.Marshal(fields)
}
