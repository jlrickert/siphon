package ops

import (
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"

	"go.yaml.in/yaml/v4"
)

// ErrNoSuchProfile: a transfer profile the configuration does not have.
var ErrNoSuchProfile = errors.New("no such transfer profile")

// alternatives are, for a setting a request gives, those of a profile it takes
// the place of, since the two together would only be refused. A pair that is
// not here still is: taking the profile's away would move more than the
// profile lets through, or read it less consistently.
var alternatives = map[string][]string{
	"structure_only": {"data_only", "append", "limit", "since", "until", "time_column", "where"},
	"data_only":      {"structure_only", "append"},
	"append":         {"structure_only", "data_only"},
	"snapshot":       {"lock", "chunk_rows"},
	"only":           {"tables", "groups", "include", "skip"},
	"tables":         {"only"},
	"groups":         {"only"},
}

// applyProfile fills in, from the profile req names, every setting the request
// does not give. A profile holds a TransferRequest's yaml keys and nothing
// else: an unknown key is refused, with its line.
func (c *call) applyProfile(req *TransferRequest) error {
	profile, ok := c.cfg.Transfers[req.Profile]
	if !ok {
		return fmt.Errorf("%w: %s (the configuration has: %s)", ErrNoSuchProfile, req.Profile,
			strings.Join(slices.Sorted(maps.Keys(c.cfg.Transfers)), ", "))
	}
	var from TransferRequest
	if err := profile.Decode(&from); err != nil {
		return fmt.Errorf("transfer profile %s: %w", req.Profile, err)
	}
	to, settings := settingsOf(req), settingsOf(&from)
	// taken are the settings the profile has no say in.
	taken := map[string]bool{}
	for key, value := range to {
		if !value.IsZero() {
			taken[key] = true
			for _, other := range alternatives[key] {
				taken[other] = true
			}
		} else if slices.Contains(req.Given, key) {
			taken[key] = true
		}
	}
	for _, key := range profileKeys(&profile.Node) {
		if !taken[key] {
			to[key].Set(settings[key])
		}
	}
	return nil
}

// settingsOf maps the keys a profile may set to a request's fields.
func settingsOf(req *TransferRequest) map[string]reflect.Value {
	fields := map[string]reflect.Value{}
	addSettings(fields, reflect.ValueOf(req).Elem())
	return fields
}

func addSettings(fields map[string]reflect.Value, v reflect.Value) {
	for i := range v.NumField() {
		key, opts, _ := strings.Cut(v.Type().Field(i).Tag.Get("yaml"), ",")
		switch {
		case opts == "inline":
			addSettings(fields, v.Field(i))
		case key != "" && key != "-":
			fields[key] = v.Field(i)
		}
	}
}

// profileKeys lists the keys a profile sets, those a merge key brings in
// included.
func profileKeys(node *yaml.Node) []string {
	for node.Kind == yaml.AliasNode {
		node = node.Alias
	}
	if node.Kind != yaml.MappingNode {
		return nil
	}
	var keys []string
	for i := 0; i+1 < len(node.Content); i += 2 {
		key, value := node.Content[i], node.Content[i+1]
		switch {
		case key.Value != "<<":
			keys = append(keys, key.Value)
		case value.Kind == yaml.SequenceNode:
			for _, source := range value.Content {
				keys = append(keys, profileKeys(source)...)
			}
		default:
			keys = append(keys, profileKeys(value)...)
		}
	}
	return keys
}
