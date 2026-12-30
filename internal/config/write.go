package config

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"

	"go.yaml.in/yaml/v4"
)

// MarshalConfig writes cfg as YAML, as siphon writes its files.
func MarshalConfig(cfg *Config) ([]byte, error) { return encode(cfg, nil) }

// Write writes a configuration file: a new one readable by its owner only, an
// existing one keeping its mode. ConfigWith says whether what it is given can
// be loaded.
func (s *Service) Write(path string, data []byte) error {
	rt := s.Runtime
	mode := os.FileMode(0o600)
	if info, err := rt.Stat(path, true); err == nil {
		mode = info.Mode().Perm()
	} else if err := rt.Mkdir(filepath.Dir(path), 0o755, true); err != nil {
		return fmt.Errorf("writing config %s: %w", path, err)
	}
	if err := rt.WriteFile(path, data, mode); err != nil {
		return fmt.Errorf("writing config %s: %w", path, err)
	}
	return nil
}

// encodeOnto writes cfg as YAML onto the file that held data, keeping what
// it can of that file. Empty data, or a file that is not a mapping, is
// written new.
func encodeOnto(cfg *Config, data []byte) ([]byte, error) {
	var doc *yaml.Node
	if len(data) > 0 {
		var node yaml.Node
		if err := yaml.Unmarshal(data, &node); err != nil {
			return nil, decodeError(err)
		}
		if node.Kind == yaml.DocumentNode && len(node.Content) == 1 && node.Content[0].Kind == yaml.MappingNode {
			doc = &node
		}
	}
	return encode(cfg, doc)
}

// encode writes cfg as YAML, onto doc when there is one.
func encode(cfg *Config, doc *yaml.Node) ([]byte, error) {
	var fresh yaml.Node
	if err := fresh.Encode(cfg); err != nil {
		return nil, fmt.Errorf("marshaling config: %w", err)
	}
	out := &fresh
	if doc != nil {
		syncNode(doc.Content[0], &fresh)
		out = doc
	}
	var buf bytes.Buffer
	encoder := yaml.NewEncoder(&buf)
	encoder.SetIndent(2)
	if err := encoder.Encode(out); err != nil {
		return nil, fmt.Errorf("marshaling config: %w", err)
	}
	if err := encoder.Close(); err != nil {
		return nil, fmt.Errorf("marshaling config: %w", err)
	}
	return buf.Bytes(), nil
}

// syncNode makes dst say what src says, changing as little of dst as it can:
// the keys of a mapping keep their order and comments, keys src no longer
// has are removed and new ones are added at the end, and a scalar keeps its
// style when its value is the same.
func syncNode(dst, src *yaml.Node) {
	if dst.Kind != src.Kind {
		replaceNode(dst, src)
		return
	}
	switch dst.Kind {
	case yaml.MappingNode:
		want := map[string]*yaml.Node{}
		for i := 0; i+1 < len(src.Content); i += 2 {
			want[src.Content[i].Value] = src.Content[i+1]
		}
		kept := make([]*yaml.Node, 0, len(src.Content))
		seen := map[string]bool{}
		for i := 0; i+1 < len(dst.Content); i += 2 {
			key, value := dst.Content[i], dst.Content[i+1]
			wanted, ok := want[key.Value]
			if !ok || seen[key.Value] {
				continue
			}
			syncNode(value, wanted)
			kept = append(kept, key, value)
			seen[key.Value] = true
		}
		for i := 0; i+1 < len(src.Content); i += 2 {
			if !seen[src.Content[i].Value] {
				kept = append(kept, src.Content[i], src.Content[i+1])
			}
		}
		dst.Content = kept
	case yaml.SequenceNode:
		if len(dst.Content) != len(src.Content) {
			replaceNode(dst, src)
			return
		}
		for i := range dst.Content {
			syncNode(dst.Content[i], src.Content[i])
		}
	case yaml.ScalarNode:
		if dst.Value != src.Value || dst.Tag != src.Tag {
			dst.Value, dst.Tag, dst.Style = src.Value, src.Tag, src.Style
		}
	default:
		replaceNode(dst, src)
	}
}

// replaceNode puts src's content in dst and keeps dst's comments.
func replaceNode(dst, src *yaml.Node) {
	head, line, foot := dst.HeadComment, dst.LineComment, dst.FootComment
	style := dst.Style & yaml.FlowStyle
	*dst = *src
	dst.HeadComment, dst.LineComment, dst.FootComment = head, line, foot
	if dst.Kind == yaml.MappingNode || dst.Kind == yaml.SequenceNode {
		dst.Style |= style
	}
}
