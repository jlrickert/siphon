package ops

import (
	"fmt"
	"reflect"
	"slices"
	"sort"
	"strings"

	"go.yaml.in/yaml/v4"
)

// applyProfile fills in, from the profile req names, every setting the
// request does not give. A profile holds a TransferRequest's yaml keys and
// nothing else: an unknown key is refused, with its line.
func (c *call) applyProfile(req *TransferRequest) error {
	profile, ok := c.cfg.Transfers[req.Profile]
	if !ok || profile == nil {
		names := make([]string, 0, len(c.cfg.Transfers))
		for name := range c.cfg.Transfers {
			names = append(names, name)
		}
		sort.Strings(names)
		return fmt.Errorf("%w: %s (the configuration has: %s)", ErrNoSuchProfile, req.Profile, strings.Join(names, ", "))
	}
	var from TransferRequest
	if err := profile.Decode(&from); err != nil {
		return fmt.Errorf("transfer profile %s: %w", req.Profile, err)
	}
	return Overlay(req, &from, profileKeys(&profile.Node), req.given)
}

// given reports whether the caller gave the setting of key.
func (r *TransferRequest) given(key string) bool {
	if r.Given != nil {
		return slices.Contains(r.Given, key)
	}
	f, ok := fieldsByKey(reflect.ValueOf(r).Elem())[key]
	return ok && !f.IsZero()
}

// Overlay copies into dst, from src, the settings of keys that given says
// the caller did not give. dst and src point to the same struct type; keys
// are their yaml keys.
func Overlay(dst, src any, keys []string, given func(key string) bool) error {
	d, s := reflect.ValueOf(dst).Elem(), reflect.ValueOf(src).Elem()
	if d.Type() != s.Type() {
		return fmt.Errorf("ops: overlay of %s on %s", s.Type(), d.Type())
	}
	to, from := fieldsByKey(d), fieldsByKey(s)
	for _, key := range keys {
		target, ok := to[key]
		if !ok || given(key) {
			continue
		}
		target.Set(from[key])
	}
	return nil
}

// fieldsByKey maps the yaml keys of a struct's fields, inline ones
// included, to the fields.
func fieldsByKey(v reflect.Value) map[string]reflect.Value {
	fields := map[string]reflect.Value{}
	t := v.Type()
	for i := range t.NumField() {
		f := t.Field(i)
		name, opts, _ := strings.Cut(f.Tag.Get("yaml"), ",")
		if name == "-" || !f.IsExported() {
			continue
		}
		if strings.Contains(opts, "inline") {
			for k, inner := range fieldsByKey(v.Field(i)) {
				fields[k] = inner
			}
			continue
		}
		if name != "" {
			fields[name] = v.Field(i)
		}
	}
	return fields
}

// profileKeys lists the keys a profile sets, those a merge key brings in
// included.
func profileKeys(node *yaml.Node) []string {
	for node != nil && node.Kind == yaml.AliasNode {
		node = node.Alias
	}
	if node == nil || node.Kind != yaml.MappingNode {
		return nil
	}
	var keys []string
	for i := 0; i+1 < len(node.Content); i += 2 {
		key, value := node.Content[i], node.Content[i+1]
		if key.Value == "<<" {
			sources := []*yaml.Node{value}
			if value.Kind == yaml.SequenceNode {
				sources = value.Content
			}
			for _, src := range sources {
				keys = append(keys, profileKeys(src)...)
			}
			continue
		}
		keys = append(keys, key.Value)
	}
	return keys
}

// ProfileNames lists the transfer profiles of the configuration, for
// completion.
func (o *Ops) ProfileNames() []string {
	c, err := o.begin(Invocation{})
	if err != nil {
		return nil
	}
	names := make([]string, 0, len(c.cfg.Transfers))
	for name := range c.cfg.Transfers {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// GroupNames lists the table groups of the configuration, for completion.
func (o *Ops) GroupNames() []string {
	c, err := o.begin(Invocation{})
	if err != nil {
		return nil
	}
	names := groupNames(c.cfg)
	sort.Strings(names)
	return names
}

// ConnectionNames lists the configured connections, for completion.
func (o *Ops) ConnectionNames() []string {
	c, err := o.begin(Invocation{})
	if err != nil {
		return nil
	}
	return c.resolver.Names()
}
