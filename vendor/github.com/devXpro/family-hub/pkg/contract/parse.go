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

// ErrRetiredField is the error of Parse for a manifest that still has a field the contract no longer has.
var ErrRetiredField = errors.New("manifest: a retired field")

// withRetired is a manifest as hub-module.yaml may still have it: with the fields an earlier version of the contract
// had, which Parse refuses by name and ParseRecorded drops.
type withRetired struct {
	Manifest `yaml:",inline"`
	// Namespace was the bundle's service word for the module; the bundle names every module's tools by its id now.
	// A Node, not a pointer, so that even "namespace:" with no value is seen (Kind is set).
	Namespace yaml.Node `yaml:"namespace"`
}

// Parse decodes hub-module.yaml strictly: unknown fields, duplicate keys, wrong types and more than one YAML
// document are errors, and so is a retired field (ErrRetiredField), with what to do instead. On an error, the
// manifest is what could be read. Parse does not check the rules of the contract; call Validate for that.
func Parse(data []byte) (Manifest, error) {
	m, err := parse(data)
	if err == nil && m.Namespace.Kind != 0 {
		err = fmt.Errorf("%w: namespace is no longer a field of the contract; remove it (the hub's "+
			"bundle names every module's tools by its id)", ErrRetiredField)
	}
	return m.Manifest, err
}

// ParseRecorded is Parse for a version that was deployed before a field was retired: the deployer rebuilds such a
// version (a missing image, a rollback), so it reads the version's manifest as it was accepted then, without the
// retired fields. Everything else is as strict as Parse. A new version is read with Parse.
func ParseRecorded(data []byte) (Manifest, error) {
	m, err := parse(data)
	return m.Manifest, err
}

func parse(data []byte) (withRetired, error) {
	var m withRetired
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
		return withRetired{}, errors.New("manifest: more than one YAML document")
	}
	return m, nil
}
