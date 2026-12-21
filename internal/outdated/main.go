// Command outdated lists what the repository uses that has a newer release:
// Go modules, the tools mise installs, GitHub actions and container images.
// It prints one line per finding and exits 1 when there is any.
//
// It is a development tool, run from the repository's root with
// `mise run outdated`, and is no part of siphon: it uses the os and net
// packages directly.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

// keep marks a line whose version is behind deliberately.
const keep = "older on purpose"

func main() {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	var findings []string
	failed := false
	for _, check := range []struct {
		name string
		run  func(context.Context) ([]string, error)
	}{
		{"go modules", modules},
		{"mise tools", miseTools},
		{"go version", goVersions},
		{"github actions", actions},
		{"container images", images},
	} {
		found, err := check.run(ctx)
		if err != nil {
			fmt.Fprintf(os.Stderr, "outdated: %s: %v\n", check.name, err)
			failed = true
		}
		findings = append(findings, found...)
	}

	for _, f := range findings {
		fmt.Println(f)
	}
	switch {
	case failed:
		os.Exit(2)
	case len(findings) > 0:
		os.Exit(1)
	}
	fmt.Println("Everything is at its latest release.")
}

// modules reports the modules go.mod requires, direct and indirect, that
// have a newer release.
func modules(ctx context.Context) ([]string, error) {
	out, err := output(ctx, "go", "mod", "edit", "-json")
	if err != nil {
		return nil, err
	}
	var mod struct {
		Require []struct{ Path string }
	}
	if err := json.Unmarshal(out, &mod); err != nil {
		return nil, err
	}
	if len(mod.Require) == 0 {
		return nil, nil
	}
	args := []string{"list", "-m", "-u", "-f", "{{if .Update}}{{.Path}} {{.Version}} {{.Update.Version}}{{end}}"}
	for _, r := range mod.Require {
		args = append(args, r.Path)
	}
	out, err = output(ctx, "go", args...)
	if err != nil {
		return nil, err
	}
	var found []string
	for line := range strings.SplitSeq(strings.TrimSpace(string(out)), "\n") {
		if f := strings.Fields(line); len(f) == 3 {
			found = append(found, fmt.Sprintf("go.mod: %s %s, latest %s", f[0], f[1], f[2]))
		}
	}
	return found, nil
}

// miseTools reports the tools in mise.toml that are pinned behind their
// newest release.
func miseTools(ctx context.Context) ([]string, error) {
	out, err := output(ctx, "mise", "outdated", "--bump", "--json")
	if err != nil {
		return nil, err
	}
	var tools map[string]struct {
		Current string `json:"current"`
		Latest  string `json:"latest"`
		Source  struct {
			Path string `json:"path"`
		} `json:"source"`
	}
	if text := strings.TrimSpace(string(out)); text != "" {
		if err := json.Unmarshal([]byte(text), &tools); err != nil {
			return nil, fmt.Errorf("reading mise's answer: %w", err)
		}
	}
	// mise also answers for the tools of the user's own configuration.
	ours, err := filepath.Abs("mise.toml")
	if err != nil {
		return nil, err
	}
	var found []string
	for name, t := range tools {
		if t.Source.Path != ours {
			continue
		}
		found = append(found, fmt.Sprintf("mise.toml: %s %s, latest %s", name, t.Current, t.Latest))
	}
	sort.Strings(found)
	return found, nil
}

var (
	goDirective = regexp.MustCompile(`(?m)^go (\S+)$`)
	miseGo      = regexp.MustCompile(`(?m)^go = "([^"]+)"$`)
	golangImage = regexp.MustCompile(`(?m)^FROM golang:(\d+\.\d+\.\d+)`)
)

// goVersions reports the places that name a Go version other than
// mise.toml's, which is the one mise keeps at the latest.
func goVersions(context.Context) ([]string, error) {
	want, err := firstMatch("mise.toml", miseGo)
	if err != nil {
		return nil, err
	}
	var found []string
	for file, pattern := range map[string]*regexp.Regexp{
		"go.mod":                 goDirective,
		"stack/tools/Dockerfile": golangImage,
	} {
		got, err := firstMatch(file, pattern)
		if err != nil {
			return nil, err
		}
		if got != want {
			found = append(found, fmt.Sprintf("%s: Go %s, mise.toml has %s", file, got, want))
		}
	}
	sort.Strings(found)
	return found, nil
}

func firstMatch(file string, pattern *regexp.Regexp) (string, error) {
	data, err := os.ReadFile(file)
	if err != nil {
		return "", err
	}
	m := pattern.FindSubmatch(data)
	if m == nil {
		return "", fmt.Errorf("%s: no Go version found", file)
	}
	return string(m[1]), nil
}

var usesLine = regexp.MustCompile(`uses:\s*([\w.-]+/[\w.-]+)@v(\d+)`)

// actions reports the GitHub actions in the workflows whose major version
// is behind the action's latest release.
func actions(ctx context.Context) ([]string, error) {
	files, err := filepath.Glob(".github/workflows/*.yml")
	if err != nil {
		return nil, err
	}
	latest := map[string]string{}
	var found []string
	for _, file := range files {
		data, err := os.ReadFile(file)
		if err != nil {
			return nil, err
		}
		for _, m := range usesLine.FindAllStringSubmatch(string(data), -1) {
			repo, major := m[1], m[2]
			if _, ok := latest[repo]; !ok {
				tag, err := latestRelease(ctx, repo)
				if err != nil {
					return found, fmt.Errorf("%s: %w", repo, err)
				}
				latest[repo] = tag
			}
			newest, _, _ := strings.Cut(strings.TrimPrefix(latest[repo], "v"), ".")
			if newest != major {
				found = append(found, fmt.Sprintf("%s: %s@v%s, latest %s", file, repo, major, latest[repo]))
			}
		}
	}
	return found, nil
}

// latestRelease reads the tag GitHub redirects a repository's latest release
// to, which needs no account.
func latestRelease(ctx context.Context, repo string) (string, error) {
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://github.com/"+repo+"/releases/latest", nil)
	if err != nil {
		return "", err
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	_, tag, found := strings.CutLast(resp.Header.Get("Location"), "/tag/")
	if !found {
		return "", fmt.Errorf("no latest release (HTTP %d)", resp.StatusCode)
	}
	return tag, nil
}

var imageLine = regexp.MustCompile(`(?m)^\s*(?:image:|FROM)\s+([a-z0-9]+):(\S+)(.*)$`)

// images reports the official images in the stack whose tag is behind the
// newest tag of the same form: 13.1 against other X.Y tags, 1.27.5-trixie
// against other X.Y.Z-trixie tags.
func images(ctx context.Context) ([]string, error) {
	files, err := filepath.Glob("stack/*/Dockerfile")
	if err != nil {
		return nil, err
	}
	files = append(files, "stack/compose.yml")
	tags := map[string][]string{}
	var found []string
	for _, file := range files {
		data, err := os.ReadFile(file)
		if err != nil {
			return nil, err
		}
		for _, m := range imageLine.FindAllStringSubmatch(string(data), -1) {
			name, tag, rest := m[1], m[2], m[3]
			if strings.Contains(rest, keep) {
				continue
			}
			if _, ok := tags[name]; !ok {
				list, err := imageTags(ctx, name)
				if err != nil {
					return found, fmt.Errorf("%s: %w", name, err)
				}
				tags[name] = list
			}
			if newest := newestLike(tag, tags[name]); newest != tag {
				found = append(found, fmt.Sprintf("%s: %s:%s, latest %s", file, name, tag, newest))
			}
		}
	}
	sort.Strings(found)
	return dedupe(found), nil
}

// imageTags lists the tags of an official image on Docker Hub.
func imageTags(ctx context.Context, name string) ([]string, error) {
	var auth struct{ Token string }
	err := getJSON(ctx, "https://auth.docker.io/token?service=registry.docker.io&scope=repository:library/"+name+":pull", "", &auth)
	if err != nil {
		return nil, err
	}
	var list struct{ Tags []string }
	if err := getJSON(ctx, "https://registry-1.docker.io/v2/library/"+name+"/tags/list", auth.Token, &list); err != nil {
		return nil, err
	}
	return list.Tags, nil
}

var number = regexp.MustCompile(`\d+`)

// newestLike returns the highest of tags that has the form of tag: the same
// text around the same count of numbers.
func newestLike(tag string, tags []string) string {
	form := number.ReplaceAllString(tag, "#")
	best := tag
	for _, candidate := range tags {
		if number.ReplaceAllString(candidate, "#") == form && versionLess(best, candidate) {
			best = candidate
		}
	}
	return best
}

func versionLess(a, b string) bool {
	x, y := number.FindAllString(a, -1), number.FindAllString(b, -1)
	for i := range x {
		if i >= len(y) {
			return false
		}
		if len(x[i]) != len(y[i]) {
			return len(x[i]) < len(y[i])
		}
		if x[i] != y[i] {
			return x[i] < y[i]
		}
	}
	return false
}

func dedupe(sorted []string) []string {
	var out []string
	for i, s := range sorted {
		if i == 0 || s != sorted[i-1] {
			out = append(out, s)
		}
	}
	return out
}

func getJSON(ctx context.Context, url, token string, into any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s: HTTP %d", url, resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return err
	}
	return json.Unmarshal(body, into)
}

// output runs a command and returns what it printed, with its error output
// in the error when it fails.
func output(ctx context.Context, name string, args ...string) ([]byte, error) {
	out, err := exec.CommandContext(ctx, name, args...).Output()
	if exit, ok := errors.AsType[*exec.ExitError](err); ok {
		return nil, fmt.Errorf("%s: %s", name, strings.TrimSpace(string(exit.Stderr)))
	}
	return out, err
}
