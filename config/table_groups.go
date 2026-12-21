package config

import (
	"errors"
	"fmt"
	"regexp"
)

// ErrNoSuchGroup is a table group the configuration does not have.
var ErrNoSuchGroup = errors.New("table group not found")

// Patterns returns the group as table patterns to include and to exclude, in
// the form a selection takes: names, and a regular expression between
// slashes for a group defined by match.
func (g *TableGroup) Patterns() (include, exclude []string, err error) {
	if g == nil {
		return nil, nil, nil
	}
	if g.Match != nil && *g.Match != "" {
		if _, err := regexp.Compile(*g.Match); err != nil {
			return nil, nil, fmt.Errorf("invalid table group pattern %q: %w", *g.Match, err)
		}
		include = append(include, "/"+*g.Match+"/")
	}
	include = append(include, g.Tables...)
	return include, g.Exclude, nil
}

// GroupPatterns returns the table patterns of the named groups together.
func (c *Config) GroupPatterns(names []string) (include, exclude []string, err error) {
	for _, name := range names {
		var group *TableGroup
		if c != nil {
			group = c.TableGroups[name]
		}
		if group == nil {
			return nil, nil, fmt.Errorf("%w: %s", ErrNoSuchGroup, name)
		}
		in, out, err := group.Patterns()
		if err != nil {
			return nil, nil, fmt.Errorf("table group %s: %w", name, err)
		}
		if len(in) == 0 {
			return nil, nil, fmt.Errorf("table group %s names no tables", name)
		}
		include = append(include, in...)
		exclude = append(exclude, out...)
	}
	return include, exclude, nil
}
