package cli

import (
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"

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

// bindRequest adds a flag to fs for every field of the struct req points to, so
// the request is the one definition of what a command takes (package ops says
// what its tags mean). It returns the json key of each flag.
func bindRequest(fs *pflag.FlagSet, req any) map[string]string {
	keys := map[string]string{}
	bindFields(fs, reflect.ValueOf(req).Elem(), keys)
	return keys
}

func bindFields(fs *pflag.FlagSet, v reflect.Value, keys map[string]string) {
	for i := range v.NumField() {
		field := v.Type().Field(i)
		key, _, _ := strings.Cut(field.Tag.Get("json"), ",")
		if field.Anonymous && key == "" {
			bindFields(fs, v.Field(i), keys)
			continue
		}
		name, opts, _ := strings.Cut(field.Tag.Get("flag"), ",")
		if key == "-" || name == "-" {
			continue
		}
		if name == "" {
			name = strings.ReplaceAll(key, "_", "-")
		}
		keys[name] = key
		short, usage := field.Tag.Get("short"), field.Tag.Get("jsonschema")
		switch p := v.Field(i).Addr().Interface().(type) {
		case *string:
			fs.StringVarP(p, name, short, *p, usage)
		case *bool:
			fs.BoolVarP(p, name, short, *p, usage)
		case *int:
			fs.IntVarP(p, name, short, *p, usage)
		case *int64:
			fs.Int64VarP(p, name, short, *p, usage)
		case *[]string:
			if opts == "array" {
				fs.StringArrayVarP(p, name, short, *p, usage+" (repeatable)")
			} else {
				fs.StringSliceVarP(p, name, short, *p, usage+" (repeatable, or comma separated)")
			}
		case *map[string]string:
			fs.VarP(&pairs{p}, name, short, usage+" (repeatable)")
		default:
			panic(fmt.Sprintf("cli: no flag for %s %s", field.Name, field.Type))
		}
	}
}

// given lists the json keys of the flags given on the command line.
func given(fs *pflag.FlagSet, keys map[string]string) []string {
	var out []string
	fs.Visit(func(f *pflag.Flag) {
		if key, ok := keys[f.Name]; ok {
			out = append(out, key)
		}
	})
	return out
}

// pairs is a flag given as KEY=VALUE, as often as needed. The value is taken as
// written: commas in it are its own.
type pairs struct{ m *map[string]string }

func (p *pairs) Set(s string) error {
	k, v, ok := strings.Cut(s, "=")
	k = strings.TrimSpace(k)
	if !ok || k == "" {
		return fmt.Errorf("%q is not KEY=VALUE", s)
	}
	if *p.m == nil {
		*p.m = map[string]string{}
	}
	(*p.m)[k] = v
	return nil
}

func (p *pairs) Type() string { return "KEY=VALUE" }

func (p *pairs) String() string {
	if p.m == nil {
		return ""
	}
	var parts []string
	for _, k := range slices.Sorted(maps.Keys(*p.m)) {
		parts = append(parts, k+"="+(*p.m)[k])
	}
	return strings.Join(parts, ",")
}

// argument returns args[i], or "" when there are fewer.
func argument(args []string, i int) string {
	if i < len(args) {
		return args[i]
	}
	return ""
}

// exclusive makes flags of cmd that cannot be given together.
func exclusive(cmd *cobra.Command, flags ...string) *cobra.Command {
	cmd.MarkFlagsMutuallyExclusive(flags...)
	return cmd
}
