package ops

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"

	"github.com/jlrickert/siphon/internal/config"
)

// ConfigShowRequest shows the configuration.
type ConfigShowRequest struct{}

// ConfigShowResult is the merged configuration, its passwords hidden, and what
// it was read from.
type ConfigShowResult struct {
	Sources []string       `json:"sources"`
	Config  *config.Config `json:"config"`
}

// YAML is the configuration as a file would hold it.
func (r *ConfigShowResult) YAML() ([]byte, error) { return config.MarshalConfig(r.Config) }

// ConfigShow returns the merged configuration with every password hidden.
func (o *Ops) ConfigShow(_ context.Context, _ ConfigShowRequest) (_ *ConfigShowResult, err error) {
	defer classify(OpConfigShow, &err)
	cfg, sources, err := o.cfg.Load()
	if err != nil {
		return nil, err
	}
	return &ConfigShowResult{Sources: append([]string{}, sources...), Config: cfg.Redacted()}, nil
}

// ErrEditConflict: a configuration file changed after an edit of it was begun.
var ErrEditConflict = errors.New("the file was changed since this edit of it was begun")

// ConfigEditRequest edits a configuration file.
type ConfigEditRequest struct {
	Tier
}

// Editor is how a person edits a file: Edit opens it, by its host path, and
// returns when they are done; Again asks whether to edit again after an edit
// that is not valid.
type Editor interface {
	Edit(ctx context.Context, path string) error
	Again(problem error) bool
}

// ConfigEditResult says what an edit did.
type ConfigEditResult struct {
	File    string `json:"file"`
	Changed bool   `json:"changed"`
	// Resumed: an edit kept from before was taken up.
	Resumed bool `json:"resumed,omitempty"`
}

// ConfigEdit edits a configuration file through a copy in siphon's state
// directory, and writes the file only when the configuration it makes, merged
// with the other files, is valid. An edit that is not, and that the editor does
// not take up again, is kept in the copy, and the next edit starts from it. An
// edit never replaces what was written to the file after it was begun: that is
// ErrEditConflict, and the copy is kept.
func (o *Ops) ConfigEdit(ctx context.Context, req ConfigEditRequest, editor Editor) (_ *ConfigEditResult, err error) {
	defer classify(OpConfigEdit, &err)
	tier, err := req.tier()
	if err != nil {
		return nil, err
	}
	path, err := o.cfg.EditPath(tier)
	if err != nil {
		return nil, err
	}
	d, err := o.openDraft(path)
	if err != nil {
		return nil, err
	}
	result := &ConfigEditResult{File: path, Resumed: d.resumed}
	for {
		if err := d.requireBase(); err != nil {
			return result, d.kept(err)
		}
		if err := editor.Edit(ctx, d.hostPath); err != nil {
			return result, d.kept(err)
		}
		edited, err := o.rt.ReadFile(d.path)
		if err != nil {
			return result, err
		}
		if bytes.Equal(edited, d.base) {
			return result, d.discard()
		}
		if _, err = o.cfg.ConfigWith(path, edited); err == nil {
			if err = d.requireBase(); err == nil {
				err = o.cfg.Write(path, edited)
			}
			if err != nil {
				return result, d.kept(err)
			}
			result.Changed = true
			return result, d.discard()
		}
		if !editor.Again(err) {
			return result, d.kept(err)
		}
	}
}

// draft is an edit of a configuration file: the copy a person edits, and beside
// it what the file held when the edit was begun.
type draft struct {
	o *Ops
	// file is the file edited; path is the copy, and hostPath where an editor
	// finds it.
	file, path, hostPath string
	base                 []byte
	resumed              bool
}

func (d *draft) basePath() string { return d.path + ".base" }

// openDraft takes up the edit of file that was kept, or begins one.
func (o *Ops) openDraft(file string) (*draft, error) {
	// Named after the file's path, since every project has a file of the same
	// name.
	sum := sha256.Sum256([]byte(file))
	d := &draft{o: o, file: file, path: filepath.Join(o.cfg.Paths.StateRoot, "edit", hex.EncodeToString(sum[:8])+"-"+filepath.Base(file))}
	base, err := o.rt.ReadFile(d.basePath())
	if err == nil {
		if _, err = o.rt.Stat(d.path, false); err == nil {
			d.base, d.resumed = base, true
		}
	}
	if errors.Is(err, fs.ErrNotExist) {
		err = d.begin()
	}
	if err != nil {
		return nil, err
	}
	d.hostPath, err = o.rt.HostPath(d.path)
	return d, err
}

func (d *draft) begin() (err error) {
	if d.base, err = d.current(); err != nil {
		return err
	}
	if err := d.o.rt.Mkdir(filepath.Dir(d.path), 0o700, true); err != nil {
		return err
	}
	if err := d.o.rt.WriteFile(d.path, d.base, 0o600); err != nil {
		return err
	}
	return d.o.rt.WriteFile(d.basePath(), d.base, 0o600)
}

// current is what the file holds now; nothing when there is none.
func (d *draft) current() ([]byte, error) {
	data, err := d.o.rt.ReadFile(d.file)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	return data, err
}

// requireBase checks that the file still holds what the edit was begun from.
func (d *draft) requireBase() error {
	now, err := d.current()
	if err == nil && !bytes.Equal(now, d.base) {
		err = fmt.Errorf("%w: put what is still wanted of it into the file, and remove it", ErrEditConflict)
	}
	return err
}

// kept says where an edit that was not written is.
func (d *draft) kept(err error) error {
	return fmt.Errorf("%s is unchanged by this edit, which is kept in %s: %w", d.file, d.hostPath, err)
}

func (d *draft) discard() error {
	return errors.Join(d.o.rt.Remove(d.path, false), d.o.rt.Remove(d.basePath(), false))
}
