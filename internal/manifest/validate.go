package manifest

import (
	"errors"
	"fmt"
	"maps"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strings"
)

// namePattern keeps a service name usable verbatim as a manifest file name, a
// unit name and a container name.
var namePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)

// digestPattern is the only image pin a manifest may carry.
var digestPattern = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// namedVolume matches a Quadlet named-volume reference such as
// `acme-data.volume`. It names a podman volume, never a host path.
var namedVolume = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*\.volume$`)

// Validate enforces the manifest half of the safety model: digest pins only,
// a sane loopback port, host paths confined to the configured prefixes, and no
// string that could become more than its own value once a template writes it
// into a unit.
func (m *Manifest) Validate(lim Limits) error {
	var errs []error
	fail := func(format string, args ...any) {
		errs = append(errs, fmt.Errorf(format, args...))
	}

	switch {
	case strings.TrimSpace(m.Name) == "":
		fail("name is required")
	case !namePattern.MatchString(m.Name):
		fail("name %q must match %s", m.Name, namePattern)
	}
	for _, s := range m.unitStrings() {
		if err := validateUnitValue(s.value); err != nil {
			fail("%s: %w", s.field, err)
		}
	}
	if strings.TrimSpace(m.Template) == "" {
		fail("template is required")
	}
	if err := validateRepository(m.Image.Repository); err != nil {
		fail("image.repository: %w", err)
	}
	if !digestPattern.MatchString(m.Image.Digest) {
		fail("image.digest %q is not a sha256 digest pin (tags are rejected)", m.Image.Digest)
	}
	if m.Port < 1 || m.Port > 65535 {
		fail("port %d is outside 1-65535", m.Port)
	}
	if err := validateHealthURL(m.Health.URL); err != nil {
		fail("health.url: %w", err)
	}
	if m.Health.Timeout < 0 {
		fail("health.timeout %v is negative", m.Health.Timeout)
	}

	for _, v := range m.Volumes {
		source, _, _ := strings.Cut(v, ":")
		if namedVolume.MatchString(source) {
			// A Quadlet named volume resolves to a podman volume and cannot
			// name a host path, so there is nothing to confine.
			continue
		}
		if err := validateHostPath(source, lim.VolumePrefixes); err != nil {
			fail("volume %q: %w", v, err)
		}
	}
	for _, f := range m.EnvFiles {
		if err := validateHostPath(f, lim.EnvFilePrefixes); err != nil {
			fail("env_file %q: %w", f, err)
		}
	}

	return errors.Join(errs...)
}

type manifestString struct {
	field string
	value string
}

// unitStrings lists every free-form string a template can interpolate. The
// name and the digest are absent because their own patterns are stricter.
func (m *Manifest) unitStrings() []manifestString {
	out := []manifestString{
		{"description", m.Description},
		{"image.repository", m.Image.Repository},
		{"template", m.Template},
		{"network", m.Network},
		{"health.url", m.Health.URL},
	}
	for _, key := range slices.Sorted(maps.Keys(m.Env)) {
		out = append(out,
			manifestString{fmt.Sprintf("env key %q", key), key},
			manifestString{fmt.Sprintf("env[%q]", key), m.Env[key]})
	}
	for i, f := range m.EnvFiles {
		out = append(out, manifestString{fmt.Sprintf("env_files[%d]", i), f})
	}
	for i, v := range m.Volumes {
		out = append(out, manifestString{fmt.Sprintf("volumes[%d]", i), v})
	}
	return out
}

// validateUnitValue refuses a string that would not stay on its own unit line:
// a control character ends or splits the line, and a trailing backslash joins
// the line after it.
func validateUnitValue(value string) error {
	for _, r := range value {
		if r < 0x20 || r == 0x7f {
			return fmt.Errorf("contains the control character %U", r)
		}
	}
	if strings.HasSuffix(value, `\`) {
		return errors.New("ends with a backslash, which would continue onto the next unit line")
	}
	return nil
}

func validateRepository(repo string) error {
	if strings.TrimSpace(repo) == "" {
		return errors.New("is required")
	}
	if strings.Contains(repo, "@") {
		return errors.New("must not embed a digest; use image.digest")
	}
	// A colon is legitimate in a registry host:port, which is never the last
	// path element. A colon in the last element is a tag.
	last := repo
	if i := strings.LastIndex(repo, "/"); i >= 0 {
		last = repo[i+1:]
	}
	if strings.Contains(last, ":") {
		return errors.New("must not carry a tag; digest pins only")
	}
	return nil
}

func validateHealthURL(raw string) error {
	if strings.TrimSpace(raw) == "" {
		return errors.New("is required")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("is not a URL: %w", err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("scheme %q is not http or https", u.Scheme)
	}
	if u.Host == "" {
		return errors.New("has no host")
	}
	return nil
}

// validateHostPath confines a host path to one of the allowed prefixes. No
// prefixes configured means the caller has no host context and the check is
// deliberately skipped.
func validateHostPath(p string, prefixes []string) error {
	if len(prefixes) == 0 {
		return nil
	}
	if !strings.HasPrefix(p, "/") {
		return errors.New("is not an absolute host path")
	}
	clean := path.Clean(p)
	for _, prefix := range prefixes {
		if strings.HasPrefix(clean, path.Clean(prefix)+"/") {
			return nil
		}
	}
	return fmt.Errorf("resolves to %s, outside the allowed prefixes %v", clean, prefixes)
}

// forbiddenKeys are Quadlet keys no rendered unit may ever carry.
var forbiddenKeys = map[string]string{
	"AddCapability":        "adds a Linux capability",
	"Privileged":           "requests a privileged container",
	"AddDevice":            "passes a host device through",
	"SecurityLabelDisable": "disables SELinux confinement",
}

// forbiddenPodmanArgs are privilege escapes that would otherwise ride in on the
// Quadlet escape hatch.
var forbiddenPodmanArgs = []string{
	"--privileged",
	"--cap-add",
	"--userns",
	"--pid=host",
	"--ipc=host",
	"--network=host",
	"--net=host",
	"--security-opt",
	"--device",
	"--publish",
	"-p ",
}

var loopbackPublishPrefixes = []string{"127.0.0.1:", "[::1]:"}

// ValidateRendered is the gate between rendering a unit and writing it: a set
// of deny rules over the rendered lines, with backslash continuations joined so
// a refused key or argument cannot sit on a continued line. It is not a unit
// parser and does not make a template safe — templates are trusted, reviewed
// configuration. What the two halves enforce together is that a manifest value
// cannot add a line of its own (Validate) and that a careless template is
// caught when it renders one of the refused settings.
func ValidateRendered(unit string) error {
	var errs []error
	seen := make(map[string]bool)

	for _, line := range unitLines(unit) {
		for _, err := range inspectUnitLine(line) {
			if !seen[err.Error()] {
				seen[err.Error()] = true
				errs = append(errs, err)
			}
		}
	}

	return errors.Join(errs...)
}

type unitLine struct {
	number int
	text   string
}

// unitLines returns every line a unit parser could act on. A line ending in a
// backslash is joined to the one after it, as systemd and Quadlet both do. The
// two disagree on the details (a doubled backslash continues for Quadlet and
// not for systemd), so the pieces of a joined line are returned as well, and a
// deny rule that fires on either reading refuses the unit.
func unitLines(unit string) []unitLine {
	physical := strings.Split(unit, "\n")

	var lines []unitLine
	for i := 0; i < len(physical); i++ {
		start := i
		joined := physical[i]
		for continuesOnNextLine(joined) && i+1 < len(physical) {
			i++
			joined = strings.TrimSuffix(strings.TrimRight(joined, " \t\r"), `\`) +
				" " + physical[i]
		}
		lines = append(lines, unitLine{number: start + 1, text: joined})
		if i == start {
			continue
		}
		for n := start; n <= i; n++ {
			lines = append(lines, unitLine{number: n + 1, text: physical[n]})
		}
	}
	return lines
}

func isUnitComment(line string) bool {
	trimmed := strings.TrimSpace(line)
	return strings.HasPrefix(trimmed, "#") || strings.HasPrefix(trimmed, ";")
}

// continuesOnNextLine reports whether a line carries on into the next. A
// comment never does, so a backslash ending one cannot swallow the line below.
func continuesOnNextLine(line string) bool {
	return !isUnitComment(line) &&
		strings.HasSuffix(strings.TrimRight(line, " \t\r"), `\`)
}

func inspectUnitLine(line unitLine) []error {
	trimmed := strings.TrimSpace(line.text)
	if trimmed == "" || isUnitComment(trimmed) {
		return nil
	}
	key, value, ok := strings.Cut(trimmed, "=")
	if !ok {
		return nil
	}
	key = strings.TrimSpace(key)
	value = strings.TrimSpace(value)

	if why, bad := forbiddenKeys[key]; bad {
		return []error{fmt.Errorf("line %d: %s= %s", line.number, key, why)}
	}

	var errs []error
	switch key {
	case "PublishPort":
		if !hasAnyPrefix(value, loopbackPublishPrefixes) {
			errs = append(errs, fmt.Errorf(
				"line %d: PublishPort=%s is not loopback-only", line.number, value))
		}
	case "Network":
		if value == "host" {
			errs = append(errs, fmt.Errorf(
				"line %d: Network=host defeats the loopback-only publish rule", line.number))
		}
	case "Image":
		if !strings.Contains(value, "@sha256:") {
			errs = append(errs, fmt.Errorf(
				"line %d: Image=%s is not pinned by digest", line.number, value))
		}
	case "PodmanArgs":
		for _, arg := range forbiddenPodmanArgs {
			if strings.Contains(value+" ", arg) {
				errs = append(errs, fmt.Errorf(
					"line %d: PodmanArgs carries %s", line.number, strings.TrimSpace(arg)))
			}
		}
	}
	return errs
}

func hasAnyPrefix(s string, prefixes []string) bool {
	for _, p := range prefixes {
		if strings.HasPrefix(s, p) {
			return true
		}
	}
	return false
}
