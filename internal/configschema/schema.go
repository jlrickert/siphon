// Package configschema makes the JSON schema of siphon's configuration
// file, schemas/siphon-config.json, from the types that read it: config's
// for everything but transfer profiles, and ops.TransferRequest for those,
// as a profile holds the yaml keys of a transfer request. Descriptions are
// the fields' jsonschema tags, the same words the flags and the MCP tools
// show. A development tool, no part of siphon: go generate writes the file
// (genschema), and a test checks the committed one is what it makes.
package configschema

//go:generate go run ./genschema ../../schemas/siphon-config.json

import (
	"bytes"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"

	"github.com/jlrickert/siphon/config"
	"github.com/jlrickert/siphon/engine"
	"github.com/jlrickert/siphon/ops"
)

// ID is the schema's $id.
const ID = "https://github.com/jlrickert/siphon/schemas/siphon-config.json"

// object is a schema, its keys in the order they are written.
type object []member

type member struct {
	key   string
	value any
}

func (o object) MarshalJSON() ([]byte, error) {
	var b bytes.Buffer
	b.WriteByte('{')
	for i, m := range o {
		if i > 0 {
			b.WriteByte(',')
		}
		k, err := json.Marshal(m.key)
		if err != nil {
			return nil, err
		}
		v, err := json.Marshal(m.value)
		if err != nil {
			return nil, err
		}
		b.Write(k)
		b.WriteByte(':')
		b.Write(v)
	}
	b.WriteByte('}')
	return b.Bytes(), nil
}

// enums are the values some keys take, by the type's name and the key.
var enums = map[string][]string{
	"ConnectionConfig.engine":  kinds(),
	"SSHConfig.client":         {string(engine.SSHAuto), string(engine.SSHProgram), string(engine.SSHBuiltin)},
	"TransferProfile.on_error": ops.OnErrorValues(),
}

// itemEnums are the values the items of some lists take.
var itemEnums = map[string][]string{
	"TransferProfile.include": ops.ObjectKinds(),
	"TransferProfile.skip":    ops.ObjectKinds(),
	"TransferProfile.only":    ops.ObjectKinds(),
}

func kinds() []string {
	var out []string
	for _, k := range engine.Kinds() {
		out = append(out, string(k))
	}
	return out
}

// generator collects the definitions a schema refers to.
type generator struct {
	defs  []member
	known map[string]bool
}

// Generate returns the schema, indented, with a final newline.
func Generate() ([]byte, error) {
	g := &generator{known: map[string]bool{}}
	root, err := g.structOf("Config", reflect.TypeFor[config.Config](), "json")
	if err != nil {
		return nil, err
	}
	head := object{
		{"$schema", "https://json-schema.org/draft/2020-12/schema"},
		{"$id", ID},
		{"title", "siphon configuration"},
	}
	schema := append(head, root...)
	schema = append(schema, member{"$defs", object(g.defs)})
	data, err := json.MarshalIndent(schema, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(data, '\n'), nil
}

// structOf is the schema of a struct: its fields by the keys of tag (json
// for config's types, yaml for a transfer profile).
func (g *generator) structOf(name string, t reflect.Type, tag string) (object, error) {
	props := object{}
	if err := g.fields(name, t, tag, &props); err != nil {
		return nil, err
	}
	return object{{"type", "object"}, {"additionalProperties", false}, {"properties", props}}, nil
}

func (g *generator) fields(name string, t reflect.Type, tag string, props *object) error {
	for i := range t.NumField() {
		f := t.Field(i)
		key, opts, _ := strings.Cut(f.Tag.Get(tag), ",")
		if key == "-" || !f.IsExported() {
			continue
		}
		if strings.Contains(opts, "inline") || (f.Anonymous && key == "") {
			if err := g.fields(name, f.Type, tag, props); err != nil {
				return err
			}
			continue
		}
		if key == "" {
			continue
		}
		s, err := g.typeOf(name+"."+key, f.Type)
		if err != nil {
			return err
		}
		if d := f.Tag.Get("jsonschema"); d != "" {
			s = append(s, member{"description", d})
		} else {
			return fmt.Errorf("configschema: %s.%s has no description (a jsonschema tag)", name, key)
		}
		*props = append(*props, member{key, s})
	}
	return nil
}

// typeOf is the schema of a field's type. path is Type.key, for enums.
func (g *generator) typeOf(path string, t reflect.Type) (object, error) {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	switch {
	case t == reflect.TypeFor[config.Profile]():
		return g.ref("TransferProfile", func() (object, error) {
			return g.structOf("TransferProfile", reflect.TypeFor[ops.TransferRequest](), "yaml")
		})
	case t.Kind() == reflect.Struct:
		return g.ref(t.Name(), func() (object, error) { return g.structOf(t.Name(), t, "json") })
	}
	switch t.Kind() {
	case reflect.String:
		s := object{{"type", "string"}}
		if values, ok := enums[path]; ok {
			s = append(s, member{"enum", values})
		}
		return s, nil
	case reflect.Bool:
		return object{{"type", "boolean"}}, nil
	case reflect.Int, reflect.Int64:
		return object{{"type", "integer"}}, nil
	case reflect.Slice:
		items, err := g.typeOf(path+"[]", t.Elem())
		if err != nil {
			return nil, err
		}
		if values, ok := itemEnums[path]; ok {
			items = append(items, member{"enum", values})
		}
		return object{{"type", "array"}, {"items", items}}, nil
	case reflect.Map:
		values, err := g.typeOf(path+"{}", t.Elem())
		if err != nil {
			return nil, err
		}
		return object{{"type", "object"}, {"additionalProperties", values}}, nil
	}
	return nil, fmt.Errorf("configschema: no schema for %s (%s)", path, t)
}

// ref refers to the definition name, made by make the first time.
func (g *generator) ref(name string, make func() (object, error)) (object, error) {
	if !g.known[name] {
		g.known[name] = true
		def, err := make()
		if err != nil {
			return nil, err
		}
		g.defs = append(g.defs, member{name, def})
	}
	return object{{"$ref", "#/$defs/" + name}}, nil
}
