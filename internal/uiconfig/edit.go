// Package uiconfig makes the small, security-sensitive changes `docker dso ui
// enable|disable` needs to dso.yaml, and nothing else.
//
// Editing strategy: the file is NEVER re-serialised. It is parsed with yaml.v3's node
// API only to learn where the `webui` keys sit (line and column), and the change is
// then made as a handful of line-level edits on the original bytes: replace one value
// token, insert a few lines, or append one block at the end. Every other byte --
// comments, key order, quoting, blank lines, CRLF endings, provider credentials -- is
// untouched by construction. A structure these edits cannot handle with certainty
// (flow-style webui, anchors/aliases, multi-line values, multiple documents, ...) is
// refused with ErrUnsupported instead of being approximated.
package uiconfig

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"regexp"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

// ErrUnsupported marks a configuration the editor refuses to modify.
var ErrUnsupported = errors.New("unsupported configuration structure")

func unsupported(format string, a ...any) error {
	return fmt.Errorf("%w: %s", ErrUnsupported, fmt.Sprintf(format, a...))
}

// State is what the file currently says about the Web UI. Hash is the stored bcrypt
// hash; it exists in memory only so callers can validate it and must never be printed.
type State struct {
	Present     bool
	EnabledSet  bool
	Enabled     bool
	UsernameSet bool
	Username    string
	HashSet     bool
	Hash        string
}

// Edit describes the requested change. A nil pointer means "leave that key alone".
type Edit struct {
	Enable          bool    // set webui.enabled: true
	Disable         bool    // set webui.enabled: false
	SetUsername     *string // set webui.username
	SetPasswordHash *string // set webui.password_hash (a bcrypt hash, never plaintext)
	Purge           bool    // with Disable: remove username and password_hash
}

// Result is the edited file content.
type Result struct {
	Data    []byte
	Changed bool
}

var bcryptShape = regexp.MustCompile(`^\$2[abxy]\$\d\d\$[./A-Za-z0-9]{53}$`)

type doc struct {
	lines    []string // the file split on "\n"; a line may still end in "\r"
	eol      string
	root     *yaml.Node
	key, val *yaml.Node // the top-level webui pair (nil when absent)
	nextTop  int        // 1-based line of the next top-level key, or len(lines)+1 at the end
}

func parseDoc(data []byte) (*doc, error) {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	var n yaml.Node
	if err := dec.Decode(&n); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, unsupported("the configuration is empty")
		}
		return nil, fmt.Errorf("the configuration is not valid YAML: %w", err)
	}
	var extra yaml.Node
	if err := dec.Decode(&extra); err == nil {
		return nil, unsupported("the file holds more than one YAML document")
	}
	if n.Kind != yaml.DocumentNode || len(n.Content) != 1 || n.Content[0].Kind != yaml.MappingNode {
		return nil, unsupported("the top level of the configuration is not a mapping")
	}
	root := n.Content[0]
	if root.Style&yaml.FlowStyle != 0 {
		return nil, unsupported("the top level of the configuration is written in flow style ({...})")
	}

	// Top-level merge keys and aliases can supply or inherit `webui` settings. Appending an
	// explicit `webui:` block then overrides the inherited mapping WHOLE, silently dropping
	// settings such as allowed_hosts or cookie_secure while the file still validates. The
	// editor cannot reason about that safely, so it refuses instead.
	for i := 0; i+1 < len(root.Content); i += 2 {
		k, v := root.Content[i], root.Content[i+1]
		switch {
		case k.Kind == yaml.ScalarNode && k.Tag == "!!merge":
			return nil, unsupported("the top level uses a YAML merge key (<<), which can supply webui settings that an added block would silently override; edit the file by hand (docs/webui.md, Manual configuration)")
		case k.Kind == yaml.AliasNode || v.Kind == yaml.AliasNode:
			name := k.Value
			if k.Kind == yaml.AliasNode {
				name = "(alias key)"
			}
			return nil, unsupported("the top-level key %q uses a YAML alias (*...), so inherited settings could be overridden; edit the file by hand (docs/webui.md, Manual configuration)", name)
		}
	}

	d := &doc{root: root, eol: "\n"}
	if bytes.Contains(data, []byte("\r\n")) {
		d.eol = "\r\n"
	}
	d.lines = strings.Split(string(data), "\n")
	for _, l := range d.lines {
		if strings.TrimRight(l, "\r") == "..." {
			return nil, unsupported("the file contains a document-end marker (...)")
		}
	}

	found := 0
	for i := 0; i+1 < len(root.Content); i += 2 {
		k := root.Content[i]
		if k.Kind == yaml.ScalarNode && k.Value == "webui" {
			found++
			d.key, d.val = k, root.Content[i+1]
			d.nextTop = len(d.lines) + 1
			if i+2 < len(root.Content) {
				d.nextTop = root.Content[i+2].Line
			}
		}
	}
	if found > 1 {
		return nil, unsupported("the top-level key webui appears more than once")
	}
	return d, nil
}

// Inspect reports the Web UI state without modifying anything. It is lenient: it only
// needs the file to be a single readable YAML mapping.
func Inspect(data []byte) (State, error) {
	d, err := parseDoc(data)
	if err != nil {
		return State{}, err
	}
	st := State{}
	if d.val == nil {
		return st, nil
	}
	st.Present = true
	if d.val.Kind != yaml.MappingNode {
		return st, nil
	}
	for i := 0; i+1 < len(d.val.Content); i += 2 {
		k, v := d.val.Content[i], d.val.Content[i+1]
		if k.Kind != yaml.ScalarNode || v.Kind != yaml.ScalarNode {
			continue
		}
		switch k.Value {
		case "enabled":
			var b bool
			if v.Decode(&b) == nil {
				st.EnabledSet, st.Enabled = true, b
			}
		case "username":
			st.UsernameSet, st.Username = strings.TrimSpace(v.Value) != "", v.Value
		case "password_hash":
			st.HashSet, st.Hash = v.Value != "", v.Value
		}
	}
	return st, nil
}

// IsBcryptShape is a cheap structural check; callers still validate with bcrypt.
func IsBcryptShape(h string) bool { return bcryptShape.MatchString(h) }

type pair struct{ key, val *yaml.Node }

func webuiChildren(m *yaml.Node) (map[string]pair, error) {
	out := map[string]pair{}
	for i := 0; i+1 < len(m.Content); i += 2 {
		k, v := m.Content[i], m.Content[i+1]
		if k.Kind != yaml.ScalarNode {
			return nil, unsupported("webui contains a non-scalar key")
		}
		if k.Value == "<<" {
			return nil, unsupported("webui uses a merge key (<<)")
		}
		if _, dup := out[k.Value]; dup {
			return nil, unsupported("webui.%s appears more than once", k.Value)
		}
		out[k.Value] = pair{k, v}
	}
	return out, nil
}

func checkNoAnchors(n *yaml.Node) error {
	if n.Anchor != "" || n.Kind == yaml.AliasNode {
		return unsupported("webui uses a YAML anchor or alias")
	}
	if n.Style&yaml.TaggedStyle != 0 {
		return unsupported("webui uses an explicit YAML tag")
	}
	for _, c := range n.Content {
		if err := checkNoAnchors(c); err != nil {
			return err
		}
	}
	return nil
}

// tokenSpan returns the rune range of a single-line scalar's text on its line.
func tokenSpan(line []rune, n *yaml.Node) (int, int, error) {
	if n.Kind != yaml.ScalarNode {
		return 0, 0, unsupported("a webui value is not a scalar")
	}
	start := n.Column - 1
	if start < 0 || start >= len(line)+1 {
		return 0, 0, unsupported("could not locate a webui value")
	}
	switch {
	case n.Style&(yaml.LiteralStyle|yaml.FoldedStyle) != 0:
		return 0, 0, unsupported("a webui value uses a block scalar")
	case n.Style&yaml.DoubleQuotedStyle != 0:
		for i := start + 1; i < len(line); i++ {
			if line[i] == '\\' {
				i++
				continue
			}
			if line[i] == '"' {
				return start, i + 1, nil
			}
		}
	case n.Style&yaml.SingleQuotedStyle != 0:
		for i := start + 1; i < len(line); i++ {
			if line[i] == '\'' {
				if i+1 < len(line) && line[i+1] == '\'' {
					i++
					continue
				}
				return start, i + 1, nil
			}
		}
	default:
		want := []rune(n.Value)
		if len(want) > 0 && start+len(want) <= len(line) && string(line[start:start+len(want)]) == n.Value {
			return start, start + len(want), nil
		}
	}
	return 0, 0, unsupported("a webui value is not a single-line scalar")
}

func quoteScalar(s string) (string, error) {
	b, err := yaml.Marshal(s)
	if err != nil {
		return "", err
	}
	out := strings.TrimRight(string(b), "\n")
	if strings.Contains(out, "\n") {
		return "", unsupported("a value cannot be written on one line")
	}
	return out, nil
}

func hashToken(h string) (string, error) {
	if !bcryptShape.MatchString(h) {
		return "", errors.New("the password hash is not a bcrypt hash")
	}
	return `"` + h + `"`, nil
}

// Apply returns the file content with the Edit applied, changing nothing else.
func Apply(data []byte, e Edit) (Result, error) {
	if e.Enable && e.Disable {
		return Result{}, errors.New("enable and disable are mutually exclusive")
	}
	d, err := parseDoc(data)
	if err != nil {
		return Result{}, err
	}

	var out []byte
	switch {
	case d.val == nil:
		out, err = d.appendBlock(data, e)
	case d.val.Kind == yaml.ScalarNode && d.val.Tag == "!!null" && d.val.Value == "" && d.val.Line == d.key.Line:
		out, err = d.fillEmpty(e)
	case d.val.Kind == yaml.MappingNode && d.val.Style&yaml.FlowStyle == 0:
		out, err = d.editMapping(e)
	default:
		return Result{}, unsupported("webui is not a block-style mapping")
	}
	if err != nil {
		return Result{}, err
	}
	if out == nil || bytes.Equal(out, data) {
		return Result{Data: data}, nil
	}
	if err := verify(out, e); err != nil {
		return Result{}, err
	}
	return Result{Data: out, Changed: true}, nil
}

func (d *doc) cr() string {
	if d.eol == "\r\n" {
		return "\r"
	}
	return ""
}

func (d *doc) newKeyLines(indent string, want bool, e Edit, have map[string]pair) ([]string, error) {
	var add []string
	if _, ok := have["enabled"]; !ok && e.Enable {
		add = append(add, indent+"enabled: true")
	}
	if e.SetUsername != nil {
		if _, ok := have["username"]; !ok {
			q, err := quoteScalar(*e.SetUsername)
			if err != nil {
				return nil, err
			}
			add = append(add, indent+"username: "+q)
		}
	}
	if e.SetPasswordHash != nil {
		if _, ok := have["password_hash"]; !ok {
			t, err := hashToken(*e.SetPasswordHash)
			if err != nil {
				return nil, err
			}
			add = append(add, indent+"password_hash: "+t)
		}
	}
	return add, nil
}

// appendBlock adds a whole webui block at the end of the file.
func (d *doc) appendBlock(data []byte, e Edit) ([]byte, error) {
	if !e.Enable {
		return nil, nil // nothing to disable or change: the block does not exist
	}
	block := []string{"", "# Web UI (written by `docker dso ui enable`)", "webui:", "  enabled: true"}
	if e.SetUsername != nil {
		q, err := quoteScalar(*e.SetUsername)
		if err != nil {
			return nil, err
		}
		block = append(block, "  username: "+q)
	}
	if e.SetPasswordHash != nil {
		t, err := hashToken(*e.SetPasswordHash)
		if err != nil {
			return nil, err
		}
		block = append(block, "  password_hash: "+t)
	}
	out := append([]byte(nil), data...)
	if len(out) > 0 && out[len(out)-1] != '\n' {
		out = append(out, d.eol...)
	}
	out = append(out, []byte(strings.Join(block, d.eol)+d.eol)...)
	return out, nil
}

// lastContent is the last non-blank, non-comment line of the webui mapping.
func (d *doc) lastContent() int {
	end := d.nextTop - 1
	if end > len(d.lines) {
		end = len(d.lines)
	}
	for end > d.key.Line {
		t := strings.TrimSpace(strings.TrimRight(d.lines[end-1], "\r"))
		if t == "" || strings.HasPrefix(t, "#") {
			end--
			continue
		}
		break
	}
	return end
}

func (d *doc) join(lines []string) []byte { return []byte(strings.Join(lines, "\n")) }

// fillEmpty handles `webui:` with no value.
func (d *doc) fillEmpty(e Edit) ([]byte, error) {
	if !e.Enable {
		return nil, nil
	}
	add, err := d.newKeyLines("  ", true, e, map[string]pair{})
	if err != nil {
		return nil, err
	}
	at := d.key.Line // insert after the key line
	lines := append([]string(nil), d.lines...)
	ins := make([]string, len(add))
	for i, l := range add {
		ins[i] = l + d.cr()
	}
	lines = append(lines[:at], append(ins, lines[at:]...)...)
	return d.join(lines), nil
}

func (d *doc) editMapping(e Edit) ([]byte, error) {
	if err := checkNoAnchors(d.val); err != nil {
		return nil, err
	}
	have, err := webuiChildren(d.val)
	if err != nil {
		return nil, err
	}
	lines := append([]string(nil), d.lines...)

	replace := func(p pair, text string) error {
		if p.val.Line < 1 || p.val.Line > len(lines) {
			return unsupported("could not locate a webui value")
		}
		line := []rune(lines[p.val.Line-1])
		s, en, err := tokenSpan(line, p.val)
		if err != nil {
			return err
		}
		if string(line[s:en]) == text {
			return nil
		}
		lines[p.val.Line-1] = string(line[:s]) + text + string(line[en:])
		return nil
	}

	// enabled
	if p, ok := have["enabled"]; ok && (e.Enable || e.Disable) {
		want := "true"
		if e.Disable {
			want = "false"
		}
		var cur bool
		if p.val.Kind == yaml.ScalarNode && p.val.Decode(&cur) == nil && cur == e.Enable {
			// already the wanted value
		} else if err := replace(p, want); err != nil {
			return nil, err
		}
	}
	if e.SetUsername != nil {
		if p, ok := have["username"]; ok && (p.val.Kind != yaml.ScalarNode || p.val.Value != *e.SetUsername) {
			q, err := quoteScalar(*e.SetUsername)
			if err != nil {
				return nil, err
			}
			if err := replace(p, q); err != nil {
				return nil, err
			}
		}
	}
	if e.SetPasswordHash != nil {
		if p, ok := have["password_hash"]; ok {
			t, err := hashToken(*e.SetPasswordHash)
			if err != nil {
				return nil, err
			}
			if err := replace(p, t); err != nil {
				return nil, err
			}
		}
	}

	// Purge: delete whole single-line username/password_hash entries (descending order).
	var del []int
	if e.Disable && e.Purge {
		for _, name := range []string{"username", "password_hash"} {
			if p, ok := have[name]; ok {
				if p.key.Line != p.val.Line {
					return nil, unsupported("webui.%s spans several lines", name)
				}
				del = append(del, p.key.Line)
			}
		}
	}

	// Insert keys that are missing, after the last content line of the mapping.
	indent := strings.Repeat(" ", d.val.Content[0].Column-1)
	add, err := d.newKeyLines(indent, e.Enable, e, have)
	if err != nil {
		return nil, err
	}
	at := d.lastContent()
	ins := make([]string, len(add))
	for i, l := range add {
		ins[i] = l + d.cr()
	}
	// Apply deletions and the insertion in descending line order so indices stay valid.
	type op struct {
		line int
		del  bool
	}
	ops := []op{}
	for _, l := range del {
		ops = append(ops, op{l, true})
	}
	if len(ins) > 0 {
		ops = append(ops, op{at, false})
	}
	sort.Slice(ops, func(i, j int) bool { return ops[i].line > ops[j].line })
	for _, o := range ops {
		if o.del {
			lines = append(lines[:o.line-1], lines[o.line:]...)
		} else {
			lines = append(lines[:o.line], append(append([]string(nil), ins...), lines[o.line:]...)...)
		}
	}
	return d.join(lines), nil
}

// verify re-parses the edited file and checks it says what the Edit asked for.
func verify(data []byte, e Edit) error {
	st, err := Inspect(data)
	if err != nil {
		return fmt.Errorf("internal check failed: the edited file does not parse: %w", err)
	}
	if e.Enable && (!st.Present || !st.EnabledSet || !st.Enabled) {
		return errors.New("internal check failed: webui.enabled is not true after the edit")
	}
	if e.Disable && st.Present && st.EnabledSet && st.Enabled {
		return errors.New("internal check failed: webui.enabled is still true after the edit")
	}
	if e.SetUsername != nil && (!st.UsernameSet || st.Username != *e.SetUsername) {
		return errors.New("internal check failed: webui.username is not what was requested")
	}
	if e.SetPasswordHash != nil && st.Hash != *e.SetPasswordHash {
		return errors.New("internal check failed: webui.password_hash is not what was requested")
	}
	if e.Disable && e.Purge && (st.UsernameSet || st.HashSet) {
		return errors.New("internal check failed: credentials remain after a purge")
	}
	return nil
}
