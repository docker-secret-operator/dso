package uiconfig

import (
	"errors"
	"strings"
	"testing"

	"golang.org/x/crypto/bcrypt"

	dsoConfig "github.com/docker-secret-operator/dso/pkg/config"
)

func hash(t *testing.T, pw string) string {
	t.Helper()
	h, err := bcrypt.GenerateFromPassword([]byte(pw), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	return string(h)
}

func sp(s string) *string { return &s }

const baseCfg = `# DSO configuration (top comment)
version: v1
providers:
  p:
    type: env   # inline comment
agent:
  cache: true
`

func mustApply(t *testing.T, in string, e Edit) Result {
	t.Helper()
	r, err := Apply([]byte(in), e)
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	return r
}

func valid(t *testing.T, data []byte) {
	t.Helper()
	if _, err := dsoConfig.ParseAndValidate(data); err != nil {
		t.Fatalf("result is not a valid configuration: %v\n%s", err, data)
	}
}

func TestApply_NoWebUIBlock_AppendsBlockAndKeepsEverythingElse(t *testing.T) {
	h := hash(t, "pw")
	r := mustApply(t, baseCfg, Edit{Enable: true, SetUsername: sp("operator"), SetPasswordHash: &h})
	if !r.Changed || !strings.HasPrefix(string(r.Data), baseCfg) {
		t.Fatalf("original bytes must be an exact prefix:\n%s", r.Data)
	}
	valid(t, r.Data)
	st, _ := Inspect(r.Data)
	if !st.Enabled || st.Username != "operator" || st.Hash != h {
		t.Fatalf("%+v", st)
	}
}

func TestApply_NoTrailingNewline_IsHandled(t *testing.T) {
	h := hash(t, "pw")
	in := strings.TrimSuffix(baseCfg, "\n")
	r := mustApply(t, in, Edit{Enable: true, SetUsername: sp("operator"), SetPasswordHash: &h})
	if !strings.HasPrefix(string(r.Data), in+"\n") {
		t.Fatalf("%q", r.Data)
	}
	valid(t, r.Data)
}

const disabledCfg = `# top
providers:
  p:
    type: env
webui:
  # why this is off
  enabled: false   # toggle me
  username: "bob"
  password_hash: "%s"
  allowed_hosts:
    - dso.example.com
# note about agent
agent:
  cache: true
# trailing comment
`

func disabled(t *testing.T) (string, string) {
	h := hash(t, "existing-pw")
	return strings.Replace(disabledCfg, "%s", h, 1), h
}

func TestApply_EnableDisabledUI_ChangesOnlyTheEnabledToken(t *testing.T) {
	in, h := disabled(t)
	r := mustApply(t, in, Edit{Enable: true})
	want := strings.Replace(in, "enabled: false   # toggle me", "enabled: true   # toggle me", 1)
	if string(r.Data) != want {
		t.Fatalf("only the value may change (comment, spacing, order kept):\n--- got\n%s\n--- want\n%s", r.Data, want)
	}
	valid(t, r.Data)
	st, _ := Inspect(r.Data)
	if st.Username != "bob" || st.Hash != h {
		t.Fatal("custom credentials must be preserved")
	}
}

func TestApply_AlreadyEnabled_IsANoOp_AndIdempotent(t *testing.T) {
	in, _ := disabled(t)
	r1 := mustApply(t, in, Edit{Enable: true})
	r2 := mustApply(t, string(r1.Data), Edit{Enable: true})
	if r2.Changed || string(r2.Data) != string(r1.Data) {
		t.Fatal("applying enable twice must change nothing the second time")
	}
}

func TestApply_Disable_ChangesOnlyEnabled_AndIsIdempotent(t *testing.T) {
	in, _ := disabled(t)
	on := mustApply(t, in, Edit{Enable: true})
	off := mustApply(t, string(on.Data), Edit{Disable: true})
	if string(off.Data) != in {
		t.Fatalf("disable must restore the original bytes:\n%s", off.Data)
	}
	again := mustApply(t, string(off.Data), Edit{Disable: true})
	if again.Changed {
		t.Fatal("disabling a disabled UI must be a no-op")
	}
	// No block at all: nothing to disable.
	if r := mustApply(t, baseCfg, Edit{Disable: true}); r.Changed {
		t.Fatal("disable without a webui block must not add one")
	}
}

func TestApply_Purge_RemovesOnlyCredentialLines(t *testing.T) {
	in, h := disabled(t)
	r := mustApply(t, in, Edit{Disable: true, Purge: true})
	out := string(r.Data)
	if strings.Contains(out, "username") || strings.Contains(out, h) {
		t.Fatalf("credentials remain:\n%s", out)
	}
	for _, keep := range []string{"# why this is off", "enabled: false   # toggle me", "allowed_hosts:", "- dso.example.com", "# note about agent", "# trailing comment", "type: env"} {
		if !strings.Contains(out, keep) {
			t.Fatalf("lost %q:\n%s", keep, out)
		}
	}
	valid(t, r.Data)
}

func TestApply_MissingKeysAreInsertedAfterTheLastContentLine(t *testing.T) {
	in := `providers:
  p:
    type: env
webui:
  enabled: false
  allowed_hosts:
    - dso.example.com

# about agent
agent:
  cache: true
`
	h := hash(t, "pw")
	r := mustApply(t, in, Edit{Enable: true, SetUsername: sp("operator"), SetPasswordHash: &h})
	out := string(r.Data)
	i := strings.Index(out, "- dso.example.com")
	j := strings.Index(out, "username: operator")
	k := strings.Index(out, "# about agent")
	if !(i < j && j < k) {
		t.Fatalf("keys must follow the last list item and precede the next section's comment:\n%s", out)
	}
	if !strings.Contains(out, "\n\n# about agent") {
		t.Fatal("the blank line and comment before the next section must be untouched")
	}
	valid(t, r.Data)
}

func TestApply_ResetReplacesOnlyTheHash(t *testing.T) {
	in, old := disabled(t)
	nh := hash(t, "brand new")
	r := mustApply(t, in, Edit{Enable: true, SetPasswordHash: &nh})
	out := string(r.Data)
	if strings.Contains(out, old) || !strings.Contains(out, nh) || !strings.Contains(out, `username: "bob"`) {
		t.Fatalf("\n%s", out)
	}
	valid(t, r.Data)
}

func TestApply_QuotedAndInlineCommentValues(t *testing.T) {
	for _, tok := range []string{`"false"`, `'false'`, `false`, `False`} {
		in := "providers:\n  p:\n    type: env\nwebui:\n  enabled: " + tok + "   # keep\n"
		r, err := Apply([]byte(in), Edit{Enable: true})
		if err != nil {
			t.Fatalf("%s: %v", tok, err)
		}
		if !strings.Contains(string(r.Data), "enabled: true   # keep") {
			t.Fatalf("%s: %q", tok, r.Data)
		}
	}
}

func TestApply_CRLFIsPreserved(t *testing.T) {
	in := strings.ReplaceAll(baseCfg, "\n", "\r\n")
	h := hash(t, "pw")
	r := mustApply(t, in, Edit{Enable: true, SetUsername: sp("operator"), SetPasswordHash: &h})
	if strings.Contains(strings.ReplaceAll(string(r.Data), "\r\n", ""), "\n") {
		t.Fatalf("a bare LF was introduced:\n%q", r.Data)
	}
	valid(t, r.Data)

	dis := strings.ReplaceAll(strings.Replace(disabledCfg, "%s", h, 1), "\n", "\r\n")
	e := mustApply(t, dis, Edit{Enable: true, SetUsername: sp("zed")})
	if strings.Contains(strings.ReplaceAll(string(e.Data), "\r\n", ""), "\n") {
		t.Fatalf("a bare LF was introduced in an in-place edit")
	}
}

func TestApply_EmptyWebUIKey_IsFilled(t *testing.T) {
	h := hash(t, "pw")
	in := "providers:\n  p:\n    type: env\nwebui:\nagent:\n  cache: true\n"
	r := mustApply(t, in, Edit{Enable: true, SetUsername: sp("operator"), SetPasswordHash: &h})
	valid(t, r.Data)
	if !strings.Contains(string(r.Data), "webui:\n  enabled: true\n") || !strings.Contains(string(r.Data), "agent:\n  cache: true") {
		t.Fatalf("\n%s", r.Data)
	}
}

func TestApply_NonASCIIElsewhereDoesNotShiftEdits(t *testing.T) {
	in := "# café — ünïcödé comment\nproviders:\n  p:\n    type: env\nwebui:\n  enabled: false # naïve ✓\n"
	r := mustApply(t, in, Edit{Enable: true})
	if string(r.Data) != strings.Replace(in, "enabled: false", "enabled: true", 1) {
		t.Fatalf("%q", r.Data)
	}
}

func TestApply_RefusesStructuresItCannotEditWithCertainty(t *testing.T) {
	h := hash(t, "pw")
	cases := map[string]string{
		"flow-style webui":     "providers:\n  p: {type: env}\nwebui: {enabled: false}\n",
		"anchor in webui":      "providers:\n  p: {type: env}\nwebui:\n  enabled: &e false\n",
		"alias in webui":       "x: &a false\nwebui:\n  enabled: *a\n",
		"explicit tag":         "webui:\n  enabled: !!bool false\n",
		"merge key":            "base: &b {enabled: false}\nwebui:\n  <<: *b\n",
		"block scalar value":   "webui:\n  enabled: false\n  username: |\n    bob\n",
		"duplicate webui key":  "webui:\n  enabled: false\nwebui:\n  enabled: true\n",
		"duplicate child key":  "webui:\n  enabled: false\n  enabled: true\n",
		"multiple documents":   "webui:\n  enabled: false\n---\nx: 1\n",
		"document end marker":  "webui:\n  enabled: false\n...\n",
		"top-level flow style": "{providers: {p: {type: env}}}\n",
		"top-level sequence":   "- a\n- b\n",
		"empty file":           "",
		"webui is a scalar":    "webui: yes\n",
		"webui null token":     "webui: ~\n",
	}
	for name, in := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := Apply([]byte(in), Edit{Enable: true, SetUsername: sp("operator"), SetPasswordHash: &h})
			if err == nil {
				t.Fatalf("must refuse:\n%s", in)
			}
			if !errors.Is(err, ErrUnsupported) && !strings.Contains(err.Error(), "not valid YAML") {
				t.Fatalf("wrong error: %v", err)
			}
		})
	}
}

func TestApply_RejectsNonBcryptHashAndConflictingOps(t *testing.T) {
	if _, err := Apply([]byte(baseCfg), Edit{Enable: true, SetPasswordHash: sp("plaintext-password")}); err == nil {
		t.Fatal("a non-bcrypt hash must never be written")
	}
	if _, err := Apply([]byte(baseCfg), Edit{Enable: true, Disable: true}); err == nil {
		t.Fatal("enable+disable must be rejected")
	}
}

func TestInspect_States(t *testing.T) {
	st, err := Inspect([]byte(baseCfg))
	if err != nil || st.Present {
		t.Fatalf("%+v %v", st, err)
	}
	in, h := disabled(t)
	st, _ = Inspect([]byte(in))
	if !st.Present || !st.EnabledSet || st.Enabled || !st.UsernameSet || st.Username != "bob" || !st.HashSet || st.Hash != h {
		t.Fatalf("%+v", st)
	}
	if _, err := Inspect([]byte("a: [unclosed")); err == nil {
		t.Fatal("invalid YAML must error")
	}
	if !IsBcryptShape(h) || IsBcryptShape("nope") {
		t.Fatal("shape check")
	}
}

// ---- M3: top-level merge keys and aliases ----

// The exact configuration from the review: webui settings arrive through a top-level
// merge key. Before the fix Apply appended an explicit block that silently dropped them.
func TestApply_TopLevelMergeKeySupplyingWebUI_IsRefusedAndNothingChanges(t *testing.T) {
	in := `defaults: &d
  webui:
    enabled: false
    allowed_hosts:
      - dso.example.com
    cookie_secure: always
<<: *d
providers:
  p:
    type: env
`
	h := hash(t, "pw")
	r, err := Apply([]byte(in), Edit{Enable: true, SetUsername: sp("operator"), SetPasswordHash: &h})
	if err == nil || !errors.Is(err, ErrUnsupported) {
		t.Fatalf("err = %v", err)
	}
	if !strings.Contains(err.Error(), "merge key (<<)") || !strings.Contains(err.Error(), "silently override") {
		t.Fatalf("the error must name the construct and why: %v", err)
	}
	if r.Changed || r.Data != nil {
		t.Fatalf("no output may be produced on refusal: %+v", r)
	}
	// the same refusal applies to disable and to read-only inspection
	if _, err := Apply([]byte(in), Edit{Disable: true}); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("disable: %v", err)
	}
	if _, err := Inspect([]byte(in)); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("inspect: %v", err)
	}
}

func TestApply_TopLevelMergeKey_RefusedEvenWhenTheMergedMappingHasNoWebUI(t *testing.T) {
	in := `base: &b
  agent:
    cache: true
<<: *b
providers:
  p:
    type: env
`
	if _, err := Apply([]byte(in), Edit{Enable: true}); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("err = %v (a merge key can change what the file means; refuse it)", err)
	}
}

func TestApply_TopLevelAliasesAreRefused(t *testing.T) {
	cases := map[string]string{
		"alias as a top-level value": `shared: &s {type: env}
providers: *s
`,
		"alias supplying webui": `w: &w {enabled: false}
webui: *w
`,
		"alias as another top-level section": `a: &x
  cache: true
agent: *x
providers:
  p:
    type: env
`,
	}
	for name, in := range cases {
		t.Run(name, func(t *testing.T) {
			h := hash(t, "pw")
			r, err := Apply([]byte(in), Edit{Enable: true, SetUsername: sp("operator"), SetPasswordHash: &h})
			if !errors.Is(err, ErrUnsupported) || r.Changed {
				t.Fatalf("err = %v result %+v", err, r)
			}
			if !strings.Contains(err.Error(), "alias") {
				t.Fatalf("the error must say which construct: %v", err)
			}
		})
	}
}

func TestApply_AnchorsAndMergeKeysNestedInUnrelatedSections_StillWork(t *testing.T) {
	// Ordinary, common YAML: providers sharing settings through an anchor and a nested
	// merge key. Nothing at the top level inherits webui, so editing is safe.
	in := `providers:
  base: &common
    type: env
  second:
    <<: *common
agent:
  cache: true
# trailing
`
	h := hash(t, "pw")
	r, err := Apply([]byte(in), Edit{Enable: true, SetUsername: sp("operator"), SetPasswordHash: &h})
	if err != nil {
		t.Fatalf("ordinary YAML must keep working: %v", err)
	}
	if !strings.HasPrefix(string(r.Data), in) {
		t.Fatalf("existing bytes must be an exact prefix:\n%s", r.Data)
	}
	valid(t, r.Data)
	// An unreferenced top-level anchor is harmless too.
	in2 := `defaults: &d
  x: 1
providers:
  p:
    type: env
`
	if r2, err := Apply([]byte(in2), Edit{Enable: true, SetUsername: sp("operator"), SetPasswordHash: &h}); err != nil || !r2.Changed {
		t.Fatalf("unreferenced top-level anchor: %v", err)
	}
}

func TestApply_RefusalIsByteIdenticalAndInputIsNeverMutated(t *testing.T) {
	in := []byte(`<<: {a: 1}
providers:
  p:
    type: env
`)
	before := append([]byte(nil), in...)
	if _, err := Apply(in, Edit{Enable: true}); err == nil {
		t.Fatal("expected a refusal")
	}
	if string(in) != string(before) {
		t.Fatal("Apply must not mutate its input")
	}
}
