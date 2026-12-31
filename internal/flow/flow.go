// Package flow checks a versioned YAML flow without contacting a Loupe server.
package flow

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"regexp"
	"slices"
	"sort"
	"strings"

	"go.yaml.in/yaml/v3"
)

const (
	maxBytes = 256 << 10
	maxSteps = 500
)

// Flow and Step hold expanded values, including secrets. Only Warnings and
// errors are safe for display.
type Flow struct {
	Name     string
	Steps    []Step
	Warnings []string
	secrets  []string
}

// Redact removes declared secrets from file labels and diagnostic codes.
func (f *Flow) Redact(s string) string {
	for _, value := range f.secrets {
		s = strings.ReplaceAll(s, value, "•••")
	}
	return s
}

type Step struct {
	Line int
	// Input is a sequence action. A map preserves explicit zeros on the wire.
	Input      map[string]any
	InputBytes int
	// WaitMs is the whole expect deadline, which may span several server waits.
	WaitMs int
	// A retry keeps its body intact so only a clean failure can repeat it.
	Times int
	Steps []Step
}

func Load(path string) (*Flow, error) {
	return LoadWithVars(path, nil)
}

// LoadWithVars applies literal CLI values before resolving references.
func LoadWithVars(path string, overrides map[string]string) (*Flow, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("cannot open flow file")
	}
	defer file.Close()
	return parseWithVars(file, overrides)
}

func parse(r io.Reader) (*Flow, error) {
	return parseWithVars(r, nil)
}

func parseWithVars(r io.Reader, overrides map[string]string) (*Flow, error) {
	data, err := io.ReadAll(io.LimitReader(r, maxBytes+1))
	if err != nil {
		return nil, fmt.Errorf("cannot read flow file")
	}
	if len(data) > maxBytes {
		return nil, fmt.Errorf("flow exceeds 256 KiB")
	}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	var doc, extra yaml.Node
	if err := dec.Decode(&doc); err == io.EOF {
		return nil, fmt.Errorf("line 1: expected version and steps")
	} else if err != nil {
		return nil, syntaxError(data, err)
	}
	if err := dec.Decode(&extra); err == nil {
		return nil, at(&extra, "only one YAML document allowed")
	} else if err != io.EOF {
		return nil, syntaxError(data, err)
	}
	root := doc.Content[0]
	if err := checkNodes(root); err != nil {
		return nil, err
	}
	fields, err := mapping(root, "version", "name", "app", "vars", "secrets", "steps")
	if err != nil {
		return nil, err
	}
	version := fields["version"]
	if version == nil {
		return nil, at(root, "missing version")
	}
	if version.ShortTag() != "!!int" || version.Value != "1" {
		return nil, at(version, "expected version 1")
	}
	p := parser{}
	if err := p.variables(fields, overrides); err != nil {
		return nil, err
	}
	for _, key := range []string{"name", "app", "steps"} {
		if n := fields[key]; n != nil {
			if err := p.expandValues(n); err != nil {
				return nil, err
			}
		}
	}
	if name := fields["name"]; name != nil {
		if !scalar(name) {
			return nil, at(name, "expected a name")
		}
		p.flow.Name = name.Value
	}
	if app := fields["app"]; app != nil {
		if !scalar(app) || !appID.MatchString(app.Value) {
			return nil, at(app, "invalid app identifier")
		}
		p.app = app.Value
	}
	if fields["steps"] == nil {
		return nil, at(root, "missing steps")
	}
	p.flow.Steps, err = p.steps(fields["steps"], 0)
	if err != nil {
		return nil, err
	}
	return &p.flow, nil
}

// The decoder can report the start of a surrounding block, omit the
// line entirely, or quote an anchor name. Locate the failure by replaying
// line prefixes, keeping the decoder's message private. Binary search
// bounds the extra parses even for a file of mostly blank lines.
func syntaxError(data []byte, cause error) error {
	var ends []int
	for i, b := range data {
		if b == '\n' || (b == '\r' && (i+1 == len(data) || data[i+1] != '\n')) {
			ends = append(ends, i+1)
		}
	}
	line := sort.Search(len(ends), func(i int) bool {
		dec := yaml.NewDecoder(bytes.NewReader(data[:ends[i]]))
		var doc yaml.Node
		err := dec.Decode(&doc)
		if err == nil {
			err = dec.Decode(&doc)
		}
		return err != nil && err.Error() == cause.Error()
	})
	return fmt.Errorf("line %d: invalid YAML", line+1)
}

func at(n *yaml.Node, message string) error { return fmt.Errorf("line %d: %s", n.Line, message) }

func scalar(n *yaml.Node) bool {
	return n.Kind == yaml.ScalarNode && n.ShortTag() != "!!null" && n.Value != ""
}

// Inspect the tree before decoding any aliases or merging any mappings.
func checkNodes(n *yaml.Node) error {
	if n.Kind == yaml.AliasNode {
		return at(n, "YAML aliases are not allowed")
	}
	if n.Style&yaml.TaggedStyle != 0 {
		return at(n, "explicit YAML tags are not allowed")
	}
	if n.Kind == yaml.MappingNode {
		seen := map[string]bool{}
		for i := 0; i < len(n.Content); i += 2 {
			k := n.Content[i]
			if k.Kind != yaml.ScalarNode || k.ShortTag() != "!!str" {
				return at(k, "expected a string key")
			}
			if seen[k.Value] {
				return at(k, "duplicate key")
			}
			seen[k.Value] = true
		}
	}
	for _, child := range n.Content {
		if err := checkNodes(child); err != nil {
			return err
		}
	}
	return nil
}

func mapping(n *yaml.Node, allowed ...string) (map[string]*yaml.Node, error) {
	if n.Kind != yaml.MappingNode {
		return nil, at(n, "expected a mapping")
	}
	fields := map[string]*yaml.Node{}
	for i := 0; i < len(n.Content); i += 2 {
		k := n.Content[i]
		if !slices.Contains(allowed, k.Value) {
			return nil, at(k, "unknown key")
		}
		fields[k.Value] = n.Content[i+1]
	}
	return fields, nil
}

type parser struct {
	flow     Flow
	app      string
	vars     map[string]*yaml.Node
	values   map[string]string
	expanded int
	count    int
	afterTap bool
}

var identifier = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

func (p *parser) variables(fields map[string]*yaml.Node, overrides map[string]string) error {
	p.vars = map[string]*yaml.Node{}
	p.values = map[string]string{}
	vars := fields["vars"]
	if vars != nil {
		if vars.Kind != yaml.MappingNode {
			return at(vars, "expected a vars mapping")
		}
		for i := 0; i < len(vars.Content); i += 2 {
			key, value := vars.Content[i], vars.Content[i+1]
			if !identifier.MatchString(key.Value) {
				return at(key, "invalid variable name")
			}
			if !scalar(value) {
				return at(value, "expected a scalar variable")
			}
			p.vars[key.Value] = value
		}
	}
	for key, value := range overrides {
		if !identifier.MatchString(key) || value == "" {
			return fmt.Errorf("invalid --var name or empty value")
		}
		p.values[key] = value
	}
	if secrets := fields["secrets"]; secrets != nil {
		if secrets.Kind != yaml.SequenceNode {
			return at(secrets, "expected a list of environment names")
		}
		for _, n := range secrets.Content {
			if !scalar(n) || !identifier.MatchString(n.Value) {
				return at(n, "invalid secret name")
			}
			_, exists := p.values[n.Value]
			if exists || p.vars[n.Value] != nil {
				return at(n, "duplicate secret or variable")
			}
			value, ok := os.LookupEnv(n.Value)
			if !ok || value == "" {
				return at(n, "secret missing from environment")
			}
			p.values[n.Value] = value
			p.flow.secrets = append(p.flow.secrets, value)
		}
		if len(secrets.Content) > 0 {
			p.warn(secrets, "secrets (•••) may be visible in a failure video")
		}
	}
	if vars != nil {
		for i := 0; i < len(vars.Content); i += 2 {
			if _, err := p.resolve(vars.Content[i].Value, vars.Content[i]); err != nil {
				return err
			}
		}
	}
	return nil
}

func (p *parser) resolve(name string, key *yaml.Node) (string, error) {
	if value, ok := p.values[name]; ok {
		return value, nil
	}
	n, ok := p.vars[name]
	if !ok {
		return "", at(key, "undefined variable")
	}
	if n == nil {
		return "", at(key, "cyclic variable reference")
	}
	p.vars[name] = nil
	if err := p.expandValues(n); err != nil {
		return "", err
	}
	p.values[name] = n.Value
	return n.Value, nil
}

// Substitute only scalar values, never keys. Environment values are literal.
// Charge each insertion before writing it, including inside other variables.
func (p *parser) expandValues(n *yaml.Node) error {
	for i, child := range n.Content {
		if n.Kind == yaml.MappingNode && i%2 == 0 {
			continue
		}
		if err := p.expandValues(child); err != nil {
			return err
		}
	}
	if n.Kind != yaml.ScalarNode || !strings.Contains(n.Value, "${") {
		return nil
	}
	rest := n.Value
	var b strings.Builder
	for {
		before, after, found := strings.Cut(rest, "${")
		b.WriteString(before)
		if !found {
			break
		}
		name, tail, ok := strings.Cut(after, "}")
		if !ok || !identifier.MatchString(name) {
			return at(n, "invalid variable reference")
		}
		value, err := p.resolve(name, n)
		if err != nil {
			return err
		}
		p.expanded += len(value)
		if p.expanded > maxBytes {
			return at(n, "variable expansion exceeds 256 KiB")
		}
		b.WriteString(value)
		rest = tail
	}
	n.Value = b.String()
	return nil
}

func (p *parser) warn(n *yaml.Node, message string) {
	p.flow.Warnings = append(p.flow.Warnings, fmt.Sprintf("line %d: warning: %s", n.Line, message))
}
