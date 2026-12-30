package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"maps"
	"reflect"
	"sort"
	"strings"

	"go.yaml.in/yaml/v4"
)

// Problem is one thing wrong with a configuration.
type Problem struct {
	// Line is where in its file, when known; zero for a merged
	// configuration, which has no lines.
	Line int
	// Path is the key it is about, dotted (connections.prod.url); empty for
	// the file as a whole.
	Path string
	Text string
}

func (p Problem) Error() string {
	var b strings.Builder
	if p.Line > 0 {
		fmt.Fprintf(&b, "line %d: ", p.Line)
	}
	if p.Path != "" {
		b.WriteString(p.Path)
		b.WriteString(": ")
	}
	b.WriteString(p.Text)
	return b.String()
}

// Error is a configuration that cannot be used: every problem found in it,
// not only the first.
type Error struct {
	// File is the file the problems are in; empty for the merged
	// configuration.
	File     string
	Problems []Problem
}

func (e *Error) Error() string {
	where := "configuration"
	if e.File != "" {
		where = "config " + e.File
	}
	if len(e.Problems) == 1 {
		return where + ": " + e.Problems[0].Error()
	}
	lines := make([]string, 0, len(e.Problems)+1)
	lines = append(lines, where+":")
	for _, p := range e.Problems {
		lines = append(lines, "  "+p.Error())
	}
	return strings.Join(lines, "\n")
}

// problemsError is nil for no problems, else an *Error.
func problemsError(file string, problems []Problem) error {
	if len(problems) == 0 {
		return nil
	}
	return &Error{File: file, Problems: problems}
}

// retiredKeys are keys earlier versions of siphon read, by the type they
// were read into, with what to do about each.
var retiredKeys = map[reflect.Type]map[string]string{
	reflect.TypeFor[Config](): {
		"version":             "no longer read: remove it",
		"log_level":           "no longer read: remove it",
		"log_file":            "no longer read: remove it",
		"fallback_connection": "no longer read: name the connection, or set default_connection",
		"repos":               "named backup repositories were removed: backups go in backup_dir, one directory",
		"default_repo":        "named backup repositories were removed: backups go in backup_dir, one directory",
		"connection_map":      "the connection map was removed: name the connection in the reference",
		"policies":            "per-surface policies were removed: mark a connection readonly, or limit its databases",
		"schedules":           "scheduling was removed: run siphon from cron or a timer instead",
		"retention":           "retention was removed: remove old backups yourself",
	},
	reflect.TypeFor[ConnectionConfig](): {
		"name":   "a connection is named by its key under connections: remove it",
		"secret": "siphon's vault and agent were removed: use password_command, with a program that prints the password, or password_env",
	},
	reflect.TypeFor[SSHConfig](): {
		"client": "no longer read, the installed ssh program is always used: remove it",
	},
}

// ParseConfig reads one configuration file's YAML. It checks what one file
// can say about itself: no key siphon does not read (a misspelt key is never
// silently left out), and every union given one way. Whether
// connections are complete is only known once the tiers are merged
// (Config.Validate).
func ParseConfig(data []byte) (*Config, error) {
	root, err := parseDocument(data)
	if err != nil {
		return nil, err
	}
	cfg := &Config{}
	if root == nil {
		return cfg, nil
	}
	if root.Kind != yaml.MappingNode {
		return nil, &Error{Problems: []Problem{{Line: root.Line, Text: "a configuration is a mapping of keys, not " + kindName(root)}}}
	}
	lines := map[string]int{}
	if problems := walk(root, reflect.TypeFor[Config](), "", lines, 0); len(problems) > 0 {
		return nil, &Error{Problems: problems}
	}
	if err := root.Decode(cfg); err != nil {
		return nil, decodeError(err)
	}
	if problems := cfg.fileProblems(lines); len(problems) > 0 {
		return nil, &Error{Problems: problems}
	}
	return cfg, nil
}

// parseDocument reads the one YAML document in data. It returns nil for a
// file with none (empty, or only comments).
func parseDocument(data []byte) (*yaml.Node, error) {
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	var doc yaml.Node
	if err := decoder.Decode(&doc); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, nil
		}
		return nil, decodeError(err)
	}
	var more yaml.Node
	if err := decoder.Decode(&more); !errors.Is(err, io.EOF) {
		line := more.Line
		if err != nil {
			return nil, decodeError(err)
		}
		return nil, &Error{Problems: []Problem{{Line: line, Text: "a configuration is one YAML document; this is a second"}}}
	}
	if doc.Kind == yaml.DocumentNode {
		if len(doc.Content) == 0 {
			return nil, nil
		}
		root := doc.Content[0]
		if root.Kind == yaml.ScalarNode && root.Tag == "!!null" {
			return nil, nil
		}
		return root, nil
	}
	return &doc, nil
}

// decodeError makes a YAML error a configuration problem.
func decodeError(err error) error {
	var problems []Problem
	var loadErrs *yaml.LoadErrors
	var typeErr *yaml.TypeError //nolint:staticcheck // what the legacy decoder returns
	switch {
	case errors.As(err, &loadErrs):
		for _, e := range loadErrs.Errors {
			problems = append(problems, Problem{Line: e.Mark.Line, Text: e.Message})
		}
	case errors.As(err, &typeErr):
		for _, text := range typeErr.Errors {
			problems = append(problems, Problem{Text: text})
		}
	}
	if len(problems) == 0 {
		problems = []Problem{{Text: strings.TrimPrefix(err.Error(), "yaml: ")}}
	}
	return &Error{Problems: problems}
}

// DecodeStrict decodes node into v, which points to a struct, and refuses
// any key v has no field for, with its line. It is how a transfer profile
// is read into the request it describes.
func DecodeStrict(node *yaml.Node, v any) error {
	if node == nil {
		return nil
	}
	t := reflect.TypeOf(v)
	if t == nil || t.Kind() != reflect.Pointer {
		return errors.New("config: DecodeStrict needs a pointer")
	}
	if problems := walk(node, t.Elem(), "", nil, 0); len(problems) > 0 {
		return &Error{Problems: problems}
	}
	if err := node.Decode(v); err != nil {
		return decodeError(err)
	}
	return nil
}

var (
	unmarshalerType = reflect.TypeFor[yaml.Unmarshaler]()
	nodeType        = reflect.TypeFor[yaml.Node]()
)

// maxDepth bounds the walk, against aliases that refer to themselves.
const maxDepth = 64

// walk checks node against the Go type it will be decoded into: every key
// of a mapping that becomes a struct must name one of its fields, and no
// mapping gives a key twice. It records the line of every key it passes in
// lines, by dotted path. Values of the wrong type are left to the decoder.
func walk(node *yaml.Node, t reflect.Type, path string, lines map[string]int, depth int) []Problem {
	if node == nil || depth > maxDepth {
		return nil
	}
	if node.Kind == yaml.AliasNode {
		return walk(node.Alias, t, path, lines, depth+1)
	}
	if t == nodeType || reflect.PointerTo(t).Implements(unmarshalerType) || t.Implements(unmarshalerType) {
		return nil
	}
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	switch t.Kind() {
	case reflect.Struct:
		if node.Kind != yaml.MappingNode {
			return nil
		}
		return walkStruct(node, t, path, lines, depth)
	case reflect.Map:
		if node.Kind != yaml.MappingNode {
			return nil
		}
		var problems []Problem
		forEachKey(node, path, lines, &problems, depth, func(key, value *yaml.Node, keyPath string) {
			problems = append(problems, walk(value, t.Elem(), keyPath, lines, depth+1)...)
		})
		return problems
	case reflect.Slice, reflect.Array:
		if node.Kind != yaml.SequenceNode {
			return nil
		}
		var problems []Problem
		for i, item := range node.Content {
			problems = append(problems, walk(item, t.Elem(), fmt.Sprintf("%s[%d]", path, i), lines, depth+1)...)
		}
		return problems
	}
	return nil
}

func walkStruct(node *yaml.Node, t reflect.Type, path string, lines map[string]int, depth int) []Problem {
	fields := yamlFields(t)
	if fields == nil {
		// An inline map: any key is the struct's.
		return nil
	}
	var problems []Problem
	forEachKey(node, path, lines, &problems, depth, func(key, value *yaml.Node, keyPath string) {
		field, ok := fields[key.Value]
		if !ok {
			why := "unknown key"
			if retired, ok := retiredKeys[t][key.Value]; ok {
				why = retired
			} else if near := nearest(key.Value, fields); near != "" {
				why = "unknown key (did you mean " + near + "?)"
			}
			problems = append(problems, Problem{Line: key.Line, Path: keyPath, Text: why})
			return
		}
		problems = append(problems, walk(value, field, keyPath, lines, depth+1)...)
	})
	return problems
}

// forEachKey calls fn for every key of a mapping, after the keys a merge
// key (<<) brings in, and reports keys given twice.
func forEachKey(node *yaml.Node, path string, lines map[string]int, problems *[]Problem, depth int, fn func(key, value *yaml.Node, keyPath string)) {
	seen := map[string]int{}
	for i := 0; i+1 < len(node.Content); i += 2 {
		key, value := node.Content[i], node.Content[i+1]
		if key.Kind == yaml.ScalarNode && key.Value == "<<" && key.Tag == "!!merge" {
			for _, merged := range mergeSources(value, depth) {
				for j := 0; j+1 < len(merged.Content); j += 2 {
					fn(merged.Content[j], merged.Content[j+1], join(path, merged.Content[j].Value))
				}
			}
			continue
		}
		keyPath := join(path, key.Value)
		if first, ok := seen[key.Value]; ok {
			*problems = append(*problems, Problem{Line: key.Line, Path: keyPath, Text: fmt.Sprintf("given twice (first on line %d)", first)})
			continue
		}
		seen[key.Value] = key.Line
		if lines != nil {
			lines[keyPath] = key.Line
		}
		fn(key, value, keyPath)
	}
}

// mergeSources returns the mappings a merge key's value names.
func mergeSources(value *yaml.Node, depth int) []*yaml.Node {
	for value != nil && value.Kind == yaml.AliasNode && depth < maxDepth {
		value, depth = value.Alias, depth+1
	}
	if value == nil {
		return nil
	}
	switch value.Kind {
	case yaml.MappingNode:
		return []*yaml.Node{value}
	case yaml.SequenceNode:
		var out []*yaml.Node
		for _, item := range value.Content {
			out = append(out, mergeSources(item, depth+1)...)
		}
		return out
	}
	return nil
}

func join(path, key string) string {
	if key == "" {
		return path
	}
	if path == "" {
		return key
	}
	return path + "." + key
}

// yamlFields maps the keys of a struct to its fields' types. It is nil for
// a struct with an inline map, which takes any key.
func yamlFields(t reflect.Type) map[string]reflect.Type {
	fields := map[string]reflect.Type{}
	for i := range t.NumField() {
		f := t.Field(i)
		tag := f.Tag.Get("yaml")
		name, opts, _ := strings.Cut(tag, ",")
		if tag == "-" || (!f.IsExported() && !f.Anonymous) {
			continue
		}
		if strings.Contains(opts, "inline") {
			ft := f.Type
			for ft.Kind() == reflect.Pointer {
				ft = ft.Elem()
			}
			if ft.Kind() != reflect.Struct {
				// An inline map takes any key.
				return nil
			}
			inner := yamlFields(ft)
			if inner == nil {
				return nil
			}
			maps.Copy(fields, inner)
			continue
		}
		if !f.IsExported() {
			continue
		}
		if name == "" {
			name = strings.ToLower(f.Name)
		}
		fields[name] = f.Type
	}
	return fields
}

// nearest returns the key that a misspelt key most likely meant, or "".
func nearest(key string, fields map[string]reflect.Type) string {
	best, bestDistance := "", 3
	names := make([]string, 0, len(fields))
	for name := range fields {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if d := distance(key, name); d < bestDistance {
			best, bestDistance = name, d
		}
	}
	return best
}

// distance is the Levenshtein distance between a and b.
func distance(a, b string) int {
	prev := make([]int, len(b)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(a); i++ {
		cur := make([]int, len(b)+1)
		cur[0] = i
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			cur[j] = min(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
		}
		prev = cur
	}
	return prev[len(b)]
}

func kindName(n *yaml.Node) string {
	switch n.Kind {
	case yaml.SequenceNode:
		return "a list"
	case yaml.ScalarNode:
		return "a single value"
	}
	return "this"
}
