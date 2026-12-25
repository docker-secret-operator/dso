package webui

import (
	"bytes"
	"io/fs"
	"net/http"
	"regexp"
	"strings"
	"testing"
)

// requiredPages is the set of page documents the shipped dso binary must embed.
// The embedded assets are generated (make webui-build) and committed, so they can
// silently go stale relative to web/: a page added to the source does not exist in
// the binary until the assets are regenerated. The other embedded-asset tests derive
// their expectations FROM the embedded index.html, so a stale index cannot fail them;
// this list is the independent guard. When a page is added to web/app, add it here.
var requiredPages = []string{
	"index", "login", "404",
	"dashboard", "secrets", "containers", "integrations",
	"events", "audit", "analytics", "alerts", "drift", "logs",
	"recovery", "delivery",
	"users", "configuration", "settings",
}

func TestEmbeddedPages_RequiredPageSetIsPresent(t *testing.T) {
	fsys := embeddedFS(t)
	for _, p := range requiredPages {
		b, err := fs.ReadFile(fsys, p+".html")
		if err != nil {
			t.Errorf("embedded page %s.html is missing: %v (regenerate with `make webui-build` and commit)", p, err)
			continue
		}
		if len(b) == 0 || !bytes.Contains(bytes.ToLower(b), []byte("<html")) {
			t.Errorf("embedded %s.html is empty or not an HTML document", p)
		}
	}
}

func TestEmbeddedPages_EveryRequiredRouteServesItsOwnDocument(t *testing.T) {
	fsys := embeddedFS(t)
	h := NewHandler(fsys)
	for _, p := range requiredPages {
		if p == "index" || p == "404" {
			continue // "/" and the not-found document are covered by the existing tests
		}
		want, err := fs.ReadFile(fsys, p+".html")
		if err != nil {
			continue // reported by the presence test
		}
		rec := get(h, "/"+p)
		if rec.Code != http.StatusOK || mediaType(rec) != "text/html" || !bytes.Equal(rec.Body.Bytes(), want) {
			t.Errorf("GET /%s: status %d type %q, want 200 text/html with %s.html's bytes", p, rec.Code, mediaType(rec), p)
		}
	}
}

// A page document that exists but ships no page code of its own would still pass the
// presence test; recovery and delivery must reference their route chunk, and it must
// be embedded.
func TestEmbeddedPages_RecoveryAndDeliveryShipTheirOwnCode(t *testing.T) {
	fsys := embeddedFS(t)
	for _, route := range []string{"recovery", "delivery"} {
		doc, err := fs.ReadFile(fsys, route+".html")
		if err != nil {
			t.Errorf("%s.html missing: %v", route, err)
			continue
		}
		re := regexp.MustCompile(`_next/static/chunks/app/` + route + `/page-[a-z0-9]+\.js`)
		chunk := re.Find(doc)
		if chunk == nil {
			t.Errorf("%s.html does not reference its route chunk app/%s/page-*.js", route, route)
			continue
		}
		b, err := fs.ReadFile(fsys, string(chunk))
		if err != nil || len(b) == 0 {
			t.Errorf("%s chunk %s is not embedded or is empty: %v", route, chunk, err)
		}
	}
}

func TestEmbeddedPages_ShellNavigationLinksRecoveryAndDelivery(t *testing.T) {
	index, err := fs.ReadFile(embeddedFS(t), "index.html")
	if err != nil {
		t.Fatal(err)
	}
	for _, href := range []string{`href="/recovery"`, `href="/delivery"`} {
		if !bytes.Contains(index, []byte(href)) {
			t.Errorf("embedded shell navigation lacks %s: the dashboard cannot reach the page", href)
		}
	}
}

// Guards the approved shared-shell accessibility fixes against stale assets: the
// sidebar logo is a <p>, not a second <h1> (every page must have one primary h1), and
// the sidebar/active-navigation contrast colour (#8179ff, 5.02:1 on its background,
// was 4.36:1) is present in the shipped CSS. The login page's own "Sign in to DSO"
// heading is legitimate and is not matched.
func TestEmbeddedPages_ShellAccessibilityFixesAreShipped(t *testing.T) {
	fsys := embeddedFS(t)
	const staleLogo = `<h1 class="text-sm font-semibold tracking-tight text-foreground">DSO</h1>`
	docs, err := fs.Glob(fsys, "*.html")
	if err != nil || len(docs) == 0 {
		t.Fatalf("no embedded documents: %v", err)
	}
	for _, d := range docs {
		b, _ := fs.ReadFile(fsys, d)
		if strings.Contains(string(b), staleLogo) {
			t.Errorf("%s still renders the sidebar logo as an <h1> (stale assets): regenerate with `make webui-build`", d)
		}
	}
	index, _ := fs.ReadFile(fsys, "index.html")
	if !regexp.MustCompile(`<p class="text-sm font-semibold tracking-tight text-foreground">DSO</p>`).Match(index) {
		t.Error("index.html does not contain the sidebar logo as a <p>")
	}

	found := false
	_ = fs.WalkDir(fsys, "_next/static/css", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".css") {
			return nil
		}
		if b, e := fs.ReadFile(fsys, path); e == nil && bytes.Contains(b, []byte("8179ff")) {
			found = true
		}
		return nil
	})
	if !found {
		t.Error("no embedded stylesheet contains the #8179ff navigation colour: the shell contrast fix is not shipped")
	}
}

// Only the generated static site may be embedded. Tool and editor state written into
// a working directory (a *.db file, or a .swarm / .claude-flow style hidden directory)
// would otherwise ride along in the binary, because `//go:embed assets/*` embeds
// whatever sits in assets/. Such files are git-ignored, so neither `git status` nor
// review would show them.
func TestEmbeddedAssets_ContainOnlyTheGeneratedSite(t *testing.T) {
	fsys := embeddedFS(t)
	err := fs.WalkDir(fsys, ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		base := d.Name()
		if path != "." && strings.HasPrefix(base, ".") {
			t.Errorf("embedded assets contain hidden entry %q (stray tool state?): remove it and regenerate", path)
		}
		for _, ext := range []string{".db", ".db-shm", ".db-wal", ".sqlite", ".lock", ".log"} {
			if strings.HasSuffix(base, ext) {
				t.Errorf("embedded assets contain non-site file %q", path)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
