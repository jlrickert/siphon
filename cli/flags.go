package cli

import (
	"fmt"
	"reflect"
	"sort"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

// targetHelp explains what a TARGET argument or flag accepts.
const targetHelp = `A target is one of:
  NAME                         a configured connection
  NAME:DATABASE                a database on that connection's server
  mariadb://USER@HOST:PORT/DB  a server described in place
  postgres://USER@HOST:PORT/DB
  sqlite:///PATH/TO/FILE.db`

// fields binds the flags of a command to the fields of its ops request,
// so the request is the one definition of what the command takes. A
// field's flag is its json key with - for _, unless its flag tag names
// another; flag:"-" is a field given by an argument instead. The flag's
// help is the field's jsonschema tag, the description the schema and the
// MCP tools show too. Embedded structs are flattened, as JSON flattens
// them.
type fields struct {
	// keys maps each flag to the json key of its field.
	keys map[string]string
}

// bindRequest adds a flag to fs for every field of the struct req points
// to.
func bindRequest(fs *pflag.FlagSet, req any) *fields {
	f := &fields{keys: map[string]string{}}
	f.bind(fs, reflect.ValueOf(req).Elem())
	return f
}

func (f *fields) bind(fs *pflag.FlagSet, v reflect.Value) {
	t := v.Type()
	for i := range t.NumField() {
		field := t.Field(i)
		if field.Anonymous && field.Type.Kind() == reflect.Struct && field.Tag.Get("json") == "" {
			f.bind(fs, v.Field(i))
			continue
		}
		if !field.IsExported() {
			continue
		}
		key, _, _ := strings.Cut(field.Tag.Get("json"), ",")
		if key == "-" || key == "" {
			continue
		}
		name, opts, _ := strings.Cut(field.Tag.Get("flag"), ",")
		if name == "-" {
			continue
		}
		if name == "" {
			name = strings.ReplaceAll(key, "_", "-")
		}
		short := field.Tag.Get("short")
		usage := field.Tag.Get("jsonschema")
		ptr := v.Field(i).Addr().Interface()
		switch p := ptr.(type) {
		case *string:
			fs.StringVarP(p, name, short, *p, usage)
		case *bool:
			fs.BoolVarP(p, name, short, *p, usage)
		case *int:
			fs.IntVarP(p, name, short, *p, usage)
		case *int64:
			fs.Int64VarP(p, name, short, *p, usage)
		case *time.Duration:
			fs.DurationVarP(p, name, short, *p, usage)
		case *[]string:
			if opts == "array" {
				fs.StringArrayVarP(p, name, short, *p, usage+" (repeatable)")
			} else {
				fs.StringSliceVarP(p, name, short, *p, usage+" (repeatable, or comma separated)")
			}
		case *map[string]string:
			fs.VarP(&pairs{m: p}, name, short, usage+" (repeatable)")
		default:
			panic(fmt.Sprintf("cli: no flag for %s %s", field.Name, field.Type))
		}
		f.keys[name] = key
	}
}

// given lists the json keys of the flags given on the command line.
func (f *fields) given(fs *pflag.FlagSet) []string {
	keys := []string{}
	fs.Visit(func(fl *pflag.Flag) {
		if key, ok := f.keys[fl.Name]; ok {
			keys = append(keys, key)
		}
	})
	sort.Strings(keys)
	return keys
}

// pairs is a flag given as KEY=VALUE, as often as needed. The value is
// taken as written: commas in it are its own.
type pairs struct{ m *map[string]string }

func (p *pairs) Set(s string) error {
	k, v, ok := strings.Cut(s, "=")
	if !ok || strings.TrimSpace(k) == "" {
		return fmt.Errorf("%q is not KEY=VALUE", s)
	}
	if *p.m == nil {
		*p.m = map[string]string{}
	}
	(*p.m)[strings.TrimSpace(k)] = v
	return nil
}

func (p *pairs) Type() string { return "KEY=VALUE" }

func (p *pairs) String() string {
	if p.m == nil || len(*p.m) == 0 {
		return ""
	}
	keys := make([]string, 0, len(*p.m))
	for k := range *p.m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, len(keys))
	for i, k := range keys {
		parts[i] = k + "=" + (*p.m)[k]
	}
	return strings.Join(parts, ",")
}

// describeCommand writes a command line as siphon parsed it: the command,
// the flags given and the arguments. It is what the agent shows a person
// asked to approve a password, so ops cuts it short when it is long.
func describeCommand(cmd *cobra.Command, args []string) string {
	parts := []string{cmd.CommandPath()}
	cmd.Flags().Visit(func(f *pflag.Flag) {
		parts = append(parts, "--"+f.Name+"="+f.Value.String())
	})
	parts = append(parts, args...)
	return strings.Join(parts, " ")
}

// argument returns args[i], or "" when there are fewer.
func argument(args []string, i int) string {
	if i < len(args) {
		return args[i]
	}
	return ""
}

// errorf is fmt.Errorf, for errors of the command line itself.
func errorf(format string, args ...any) error { return fmt.Errorf(format, args...) }
