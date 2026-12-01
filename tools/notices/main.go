// Command notices writes THIRD_PARTY_NOTICES.txt: the license texts of everything that ships in a
// craterium-agent binary or image (the Go modules compiled into it and the Go runtime). It also checks
// that each of those licenses can be combined with the agent's AGPL-3.0 and fails on anything it does
// not recognise, so a new dependency is looked at by a human.
//
// Adapted from the panel's tools/notices (github.com/Craterium/Craterium); the agent has no web UI,
// so only Go modules are covered.
//
//	go run ./tools/notices          # regenerate
//	go run ./tools/notices -check   # fail if the committed file is stale or a license is not allowed (CI)
package main

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
)

const out = "THIRD_PARTY_NOTICES.txt"

// platforms are every target that release binaries or images are built for; deps can differ per platform.
var platforms = []string{"linux/amd64", "linux/arm64", "windows/amd64", "darwin/arm64"}

// allowed are the licenses that may be combined with AGPL-3.0, and why.
var allowed = map[string]string{
	"AGPL-3.0":      "the agent's own license (the Craterium panel module is AGPL-3.0 too)",
	"MIT":           "permissive",
	"BSD-2-Clause":  "permissive",
	"BSD-3-Clause":  "permissive",
	"ISC":           "permissive",
	"0BSD":          "permissive",
	"Apache-2.0":    "GPLv3-compatible (FSF), and AGPL-3.0 section 13 allows combining with GPLv3",
	"MPL-2.0":       "GPL-compatible through MPL-2.0 section 3.3 (secondary licenses)",
	"Unlicense":     "public domain dedication",
	"CC0-1.0":       "public domain dedication",
	"public-domain": "public domain (SQLite)",
	"Go-PATENTS":    "Google's additional patent grant for Go, not a restriction",
}

// agplHeader is the title of the AGPL-3.0 text, normalized like the texts detect looks at.
const agplHeader = "gnu affero general public license version 3, 19 november 2007"

// fingerprints identify a license by phrases from its text (lowercased, whitespace collapsed).
// A file can match several (aggregated third-party files list many licenses).
var fingerprints = []struct {
	id  string
	all []string
	not []string
}{
	{id: "AGPL-3.0", all: []string{agplHeader}},
	{id: "Apache-2.0", all: []string{"apache license", "version 2.0"}},
	{id: "MIT", all: []string{"permission is hereby granted, free of charge, to any person obtaining a copy"}, not: []string{"sil open font license"}},
	{id: "BSD-3-Clause", all: []string{"redistribution and use in source and binary forms", "endorse or promote products derived from this software"}},
	{id: "BSD-2-Clause", all: []string{"redistribution and use in source and binary forms"}, not: []string{"endorse or promote products derived from this software"}},
	{id: "ISC", all: []string{"permission to use, copy, modify, and", "distribute this software for any purpose with or without fee is hereby granted"}},
	{id: "MPL-2.0", all: []string{"mozilla public license", "2.0"}},
	{id: "Unlicense", all: []string{"this is free and unencumbered software released into the public domain"}},
	{id: "CC0-1.0", all: []string{"cc0 1.0 universal"}},
	{id: "public-domain", all: []string{"dedicated to the public domain"}, not: []string{"creative commons"}},
	{id: "public-domain", all: []string{"the author disclaims copyright to this source code"}},
	{id: "Go-PATENTS", all: []string{"additional ip rights grant (patents)"}},
	// known incompatible or needing a human: never in allowed, so they fail with a clear name
	// the AGPL-3.0 text itself mentions the GPL (section 13); other GPL-family texts need a human
	{id: "GPL/LGPL/AGPL (check version)", all: []string{"gnu general public license"}, not: []string{agplHeader}},
	{id: "GPL/LGPL/AGPL (check version)", all: []string{"gnu lesser general public license"}, not: []string{agplHeader}},
	{id: "GPL/LGPL/AGPL (check version)", all: []string{"gnu affero general public license"}, not: []string{agplHeader}},
	{id: "EPL", all: []string{"eclipse public license"}},
	{id: "CDDL", all: []string{"common development and distribution license"}},
	{id: "SSPL", all: []string{"server side public license"}},
	{id: "BUSL", all: []string{"business source license"}},
	{id: "Commons-Clause", all: []string{"commons clause"}},
	{id: "JSON (good, not evil)", all: []string{"shall be used for good, not evil"}},
	{id: "NonCommercial", all: []string{"noncommercial"}, not: []string{agplHeader}}, // GPLv3/AGPLv3 section 6 says "noncommercially"
}

// notApplicable are license files of material that is not compiled into anything we ship; their text
// stays in the notices but is not classified.
// Keys are "<module path>/<file>", values say why.
var notApplicable = map[string]string{}

// noticeOnly are files that accompany a license but carry none themselves.
var noticeOnly = regexp.MustCompile(`(?i)^(notice|patents|copyright)([-._].*)?$`)

var licenseFile = regexp.MustCompile(`(?i)^(licen[cs]e|copying|notice|patents|copyright|thirdpartynotices)([-._].*)?$`)

type component struct {
	name    string
	dir     string
	files   []string // explicit files; empty means "scan dir"
	license []string // resolved, for the summary
}

func main() {
	check := flag.Bool("check", false, "exit 1 if "+out+" is out of date")
	flag.Parse()
	text, err := generate()
	if err != nil {
		fail(err)
	}
	if *check {
		cur, _ := os.ReadFile(out)
		if !bytes.Equal(cur, text) {
			fail(errors.New(out + " is out of date; run: make notices"))
		}
		return
	}
	if err := os.WriteFile(out, text, 0o644); err != nil {
		fail(err)
	}
}

func fail(err error) {
	fmt.Fprintln(os.Stderr, "notices:", err)
	os.Exit(1)
}

func goCmd(env []string, args ...string) (string, error) {
	cmd := exec.Command("go", args...)
	// a local go.work would make workspace modules look like this repo and drop them
	cmd.Env = append(append(os.Environ(), "GOWORK=off"), env...)
	cmd.Stderr = os.Stderr
	b, err := cmd.Output()
	return strings.TrimSpace(string(b)), err
}

func goModules() ([]component, error) {
	seen := map[string]bool{}
	var comps []component
	for _, pl := range platforms {
		goos, goarch, _ := strings.Cut(pl, "/")
		list, err := goCmd([]string{"CGO_ENABLED=0", "GOOS=" + goos, "GOARCH=" + goarch}, "list", "-deps", "-f",
			"{{if and .Module (not .Module.Main)}}{{.Module.Path}}@{{.Module.Version}}\t{{.Module.Dir}}{{end}}", "./cmd/craterium-agent")
		if err != nil {
			return nil, fmt.Errorf("go list (%s): %w", pl, err)
		}
		for line := range strings.SplitSeq(list, "\n") {
			name, dir, ok := strings.Cut(line, "\t")
			if !ok || seen[name] {
				continue
			}
			seen[name] = true
			comps = append(comps, component{name: name, dir: dir})
		}
	}
	sort.Slice(comps, func(i, j int) bool { return comps[i].name < comps[j].name })
	goroot, err := goCmd(nil, "env", "GOROOT")
	if err != nil {
		return nil, err
	}
	return append([]component{{name: "Go standard library and runtime", dir: goroot, files: []string{"LICENSE", "PATENTS"}}}, comps...), nil
}

func generate() ([]byte, error) {
	goComps, err := goModules()
	if err != nil {
		return nil, err
	}
	sections := []struct {
		title string
		comps []component
	}{
		{"Go modules compiled into the craterium-agent binary", goComps},
	}

	var problems []string
	var body bytes.Buffer
	for si := range sections {
		s := &sections[si]
		fmt.Fprintf(&body, "\n%s\n%s\n%s\n", strings.Repeat("#", 78), s.title, strings.Repeat("#", 78))
		for ci := range s.comps {
			c := &s.comps[ci]
			texts, err := licenseTexts(c)
			if err != nil {
				return nil, err
			}
			ids, bad := classify(c, texts)
			c.license = ids
			if bad != "" {
				problems = append(problems, fmt.Sprintf("%s: %s", c.name, bad))
			}
			fmt.Fprintf(&body, "\n%s\n%s (%s)\n", strings.Repeat("=", 78), c.name, strings.Join(ids, ", "))
			for _, t := range texts {
				fmt.Fprintf(&body, "%s\n--- %s ---\n\n%s\n", strings.Repeat("-", 78), t.file, t.text)
			}
		}
	}
	if len(problems) > 0 {
		return nil, fmt.Errorf("licenses not allowed with AGPL-3.0 or not recognised (add them to allowed/fingerprints in tools/notices only after checking):\n  %s",
			strings.Join(problems, "\n  "))
	}

	var b bytes.Buffer
	b.WriteString("Third-party notices for the Craterium agent\n\n")
	b.WriteString("The Craterium agent is licensed under the GNU Affero General Public License v3.0 (see LICENSE).\n")
	b.WriteString("Binaries and container images also contain the following third-party software,\n")
	b.WriteString("each under the license reproduced below.\n")
	b.WriteString("Generated by tools/notices; do not edit by hand (run: make notices).\n\n")
	b.WriteString("Summary\n")
	for _, s := range sections {
		fmt.Fprintf(&b, "\n  %s:\n", s.title)
		for _, c := range s.comps {
			fmt.Fprintf(&b, "    %-64s %s\n", c.name, strings.Join(c.license, ", "))
		}
	}
	b.Write(body.Bytes())
	return b.Bytes(), nil
}

type licenseText struct{ file, text string }

func licenseTexts(c *component) ([]licenseText, error) {
	files := c.files
	if len(files) == 0 {
		entries, err := os.ReadDir(c.dir)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", c.name, err)
		}
		for _, e := range entries {
			if !e.IsDir() && licenseFile.MatchString(e.Name()) {
				files = append(files, e.Name())
			}
		}
	}
	if len(files) == 0 {
		return nil, fmt.Errorf("%s: no license file found in %s", c.name, c.dir)
	}
	sort.Strings(files)
	var texts []licenseText
	for _, f := range files {
		data, err := os.ReadFile(filepath.Join(c.dir, f))
		if err != nil {
			return nil, fmt.Errorf("%s: %w", c.name, err)
		}
		texts = append(texts, licenseText{f, normalize(data)})
	}
	return texts, nil
}

// classify returns the licenses of a component, detected from its texts, and, if any of them is
// not allowed, why.
func classify(c *component, texts []licenseText) ([]string, string) {
	found := map[string]bool{}
	module, _, _ := strings.Cut(c.name, "@")
	for _, t := range texts {
		if _, ok := notApplicable[module+"/"+t.file]; ok {
			continue
		}
		ids := detect(t.text)
		if len(ids) == 0 && !noticeOnly.MatchString(t.file) {
			return []string{"unknown"}, t.file + ": license not recognised"
		}
		for _, id := range ids {
			found[id] = true
		}
	}
	ids := slices.Sorted(func(yield func(string) bool) {
		for id := range found {
			if !yield(id) {
				return
			}
		}
	})
	if len(ids) == 0 {
		return []string{"unknown"}, "no license recognised"
	}
	for _, id := range ids {
		if _, ok := allowed[id]; !ok {
			return ids, id + " is not on the allow list"
		}
	}
	return ids, ""
}

var space = regexp.MustCompile(`[\s*#>|]+`)

// mplSecondary is MPL-2.0's definition of "Secondary License", which names the GNU licenses
// without putting anything under them.
var mplSecondary = regexp.MustCompile(`"secondary license" means either the gnu general public license.*?any later versions of those licenses`)

func detect(text string) []string {
	t := space.ReplaceAllString(strings.ToLower(text), " ")
	t = mplSecondary.ReplaceAllString(t, "")
	var ids []string
	for _, f := range fingerprints {
		if slices.Contains(ids, f.id) {
			continue
		}
		match := true
		for _, s := range f.all {
			match = match && strings.Contains(t, s)
		}
		for _, s := range f.not {
			match = match && !strings.Contains(t, s)
		}
		if match {
			ids = append(ids, f.id)
		}
	}
	return ids
}

// normalize makes output identical on Windows and Linux checkouts.
func normalize(b []byte) string {
	return strings.TrimRight(strings.ReplaceAll(string(b), "\r\n", "\n"), "\n")
}
