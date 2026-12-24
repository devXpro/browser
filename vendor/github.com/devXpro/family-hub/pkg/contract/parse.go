package contract

import (
	"bytes"
	"errors"
	"fmt"
	"io"

	"go.yaml.in/yaml/v3"
)

// MaxManifestBytes caps the size of hub-module.yaml.
const MaxManifestBytes = 64 << 10

// Parse decodes hub-module.yaml strictly: unknown fields, duplicate keys, wrong types and more than one YAML
// document are errors. Parse does not check the rules of the contract; call Validate for that.
func Parse(data []byte) (Manifest, error) {
	var m Manifest
	if len(data) > MaxManifestBytes {
		return m, fmt.Errorf("manifest: larger than %d bytes", MaxManifestBytes)
	}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&m); err != nil {
		if errors.Is(err, io.EOF) {
			return m, errors.New("manifest: empty document")
		}
		return m, fmt.Errorf("manifest: %w", err)
	}
	var extra yaml.Node
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return Manifest{}, errors.New("manifest: more than one YAML document")
	}
	return m, nil
}
