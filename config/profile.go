package config

import (
	"encoding/json"

	"go.yaml.in/yaml/v4"
)

// Profile is one transfer profile (an entry under transfers) as written,
// undecoded: what it decodes into is the transfer request, which is not
// config's. Decode reads it, refusing keys the request has no field for.
type Profile struct {
	Node yaml.Node
}

// UnmarshalYAML keeps the profile's YAML as it is.
func (p *Profile) UnmarshalYAML(node *yaml.Node) error {
	p.Node = *node
	return nil
}

// MarshalYAML writes the profile back as it was read.
func (p Profile) MarshalYAML() (any, error) {
	return &p.Node, nil
}

// MarshalJSON writes the profile's settings as JSON.
func (p Profile) MarshalJSON() ([]byte, error) {
	var v any
	if p.Node.Kind != 0 {
		if err := p.Node.Decode(&v); err != nil {
			return nil, err
		}
	}
	return json.Marshal(v)
}

// Decode reads the profile into v, a pointer to a struct with yaml tags,
// as DecodeStrict does.
func (p *Profile) Decode(v any) error {
	if p == nil || p.Node.Kind == 0 {
		return nil
	}
	return DecodeStrict(&p.Node, v)
}
