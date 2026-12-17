package main

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

type zentry struct {
	name string
	body string
	mode fs.FileMode // 0 = regular file (or dir if name ends in "/")
}

func buildZip(t *testing.T, entries ...zentry) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, e := range entries {
		h := &zip.FileHeader{Name: e.name, Method: zip.Deflate}
		if e.mode != 0 {
			h.SetMode(e.mode)
		}
		w, err := zw.CreateHeader(h)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(w, e.body); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func extractBytes(t *testing.T, data []byte, lim zipLimits) (string, *extractStats, error) {
	t.Helper()
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	dest := t.TempDir()
	stats, err := extractZip(zr, dest, lim, replaceOpts)
	return dest, stats, err
}

func requireUploadError(t *testing.T, err error, status int) {
	t.Helper()
	var ue *uploadError
	if !errors.As(err, &ue) {
		t.Fatalf("want *uploadError, got %v", err)
	}
	if ue.Status != status {
		t.Fatalf("status = %d (%s), want %d", ue.Status, ue.Msg, status)
	}
}

func readFile(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestExtractRejectsZipSlip(t *testing.T) {
	for _, name := range []string{
		"../evil.txt",
		"a/../../evil.txt",
		"/etc/evil.txt",
		"..\\evil.txt",
		"a\\..\\..\\evil.txt",
	} {
		t.Run(name, func(t *testing.T) {
			data := buildZip(t, zentry{name: "index.html", body: "x"}, zentry{name: name, body: "pwn"})
			dest, _, err := extractBytes(t, data, defaultZipLimits)
			requireUploadError(t, err, http.StatusBadRequest)
			if _, serr := os.Stat(filepath.Join(filepath.Dir(dest), "evil.txt")); serr == nil {
				t.Fatal("file escaped the extraction dir")
			}
			if entries, _ := os.ReadDir(dest); len(entries) != 0 {
				t.Fatalf("validation should happen before anything is written, found %d entries", len(entries))
			}
		})
	}
}

func TestExtractRejectsSymlinks(t *testing.T) {
	data := buildZip(t,
		zentry{name: "index.html", body: "x"},
		zentry{name: "link", body: "/etc/passwd", mode: fs.ModeSymlink | 0o777},
	)
	_, _, err := extractBytes(t, data, defaultZipLimits)
	requireUploadError(t, err, http.StatusBadRequest)
	if !strings.Contains(err.Error(), "symbolic link") {
		t.Fatalf("unexpected message: %v", err)
	}
}

func TestExtractLimits(t *testing.T) {
	files := func(n int, size int) []byte {
		es := []zentry{{name: "index.html", body: "x"}}
		for i := 0; i < n; i++ {
			es = append(es, zentry{name: "f" + string(rune('a'+i)) + ".txt", body: strings.Repeat("a", size)})
		}
		return buildZip(t, es...)
	}
	t.Run("entry count", func(t *testing.T) {
		lim := defaultZipLimits
		lim.MaxEntries = 3
		_, _, err := extractBytes(t, files(5, 1), lim)
		requireUploadError(t, err, http.StatusRequestEntityTooLarge)
	})
	t.Run("per file", func(t *testing.T) {
		lim := defaultZipLimits
		lim.MaxFileBytes = 100
		_, _, err := extractBytes(t, files(1, 500), lim)
		requireUploadError(t, err, http.StatusRequestEntityTooLarge)
	})
	t.Run("total", func(t *testing.T) {
		lim := defaultZipLimits
		lim.MaxFileBytes = 100
		lim.MaxTotalBytes = 250
		_, _, err := extractBytes(t, files(5, 90), lim)
		requireUploadError(t, err, http.StatusRequestEntityTooLarge)
	})
	t.Run("lying header is caught by real byte count", func(t *testing.T) {
		data := files(1, 500)
		zr, _ := zip.NewReader(bytes.NewReader(data), int64(len(data)))
		for _, f := range zr.File {
			f.UncompressedSize64 = 1 // header claims tiny
		}
		lim := defaultZipLimits
		lim.MaxFileBytes = 100
		// Go's reader may itself reject the mismatch (400); otherwise our byte
		// counter does (413). Either way it must not extract.
		_, err := extractZip(zr, t.TempDir(), lim, replaceOpts)
		var ue *uploadError
		if !errors.As(err, &ue) {
			t.Fatalf("want rejection, got %v", err)
		}
	})
	t.Run("within limits", func(t *testing.T) {
		_, stats, err := extractBytes(t, files(3, 10), defaultZipLimits)
		if err != nil {
			t.Fatal(err)
		}
		if stats.Files != 4 {
			t.Fatalf("files = %d, want 4", stats.Files)
		}
	})
}

func TestExtractStripsSingleWrapper(t *testing.T) {
	data := buildZip(t,
		zentry{name: "__MACOSX/mysite/._index.html", body: "junk"},
		zentry{name: "mysite/", mode: fs.ModeDir | 0o755},
		zentry{name: "mysite/index.html", body: "hello"},
		zentry{name: "mysite/assets/css/a.css", body: "body{}"},
		zentry{name: "mysite/.DS_Store", body: "junk"},
	)
	dest, stats, err := extractBytes(t, data, defaultZipLimits)
	if err != nil {
		t.Fatal(err)
	}
	if stats.Stripped != "mysite" {
		t.Fatalf("stripped = %q", stats.Stripped)
	}
	if got := readFile(t, filepath.Join(dest, "index.html")); got != "hello" {
		t.Fatalf("index.html = %q", got)
	}
	if got := readFile(t, filepath.Join(dest, "assets/css/a.css")); got != "body{}" {
		t.Fatalf("a.css = %q", got)
	}
	for _, junk := range []string{"__MACOSX", ".DS_Store", "mysite"} {
		if _, err := os.Stat(filepath.Join(dest, junk)); err == nil {
			t.Fatalf("%s should not be extracted", junk)
		}
	}
}

func TestExtractDoesNotStripWhenRootHasFiles(t *testing.T) {
	data := buildZip(t,
		zentry{name: "index.html", body: "hello"},
		zentry{name: "assets/a.css", body: "x"},
	)
	dest, stats, err := extractBytes(t, data, defaultZipLimits)
	if err != nil {
		t.Fatal(err)
	}
	if stats.Stripped != "" {
		t.Fatalf("stripped = %q, want none", stats.Stripped)
	}
	readFile(t, filepath.Join(dest, "assets/a.css"))
}

func TestExtractRequiresRootIndexHTML(t *testing.T) {
	t.Run("missing", func(t *testing.T) {
		data := buildZip(t, zentry{name: "about.html", body: "x"})
		_, _, err := extractBytes(t, data, defaultZipLimits)
		requireUploadError(t, err, http.StatusBadRequest)
		if !strings.Contains(err.Error(), "index.html") {
			t.Fatalf("unexpected message: %v", err)
		}
	})
	t.Run("only nested below a stripped wrapper's child", func(t *testing.T) {
		data := buildZip(t, zentry{name: "site/pages/index.html", body: "x"})
		_, _, err := extractBytes(t, data, defaultZipLimits)
		requireUploadError(t, err, http.StatusBadRequest)
	})
	t.Run("empty zip", func(t *testing.T) {
		_, _, err := extractBytes(t, buildZip(t), defaultZipLimits)
		requireUploadError(t, err, http.StatusBadRequest)
	})
}

func TestExtractIgnoresUploadedSiteJSON(t *testing.T) {
	data := buildZip(t,
		zentry{name: "index.html", body: "x"},
		zentry{name: "site.json", body: `{"enabled":true}`},
	)
	dest, _, err := extractBytes(t, data, defaultZipLimits)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dest, "site.json")); err == nil {
		t.Fatal("uploaded site.json must not be extracted")
	}
}

// ── handler-level tests ────────────────────────────────────────────────────

type uploadEnv struct {
	sitesDir string
	state    *State
	reconcle chan struct{}
	logger   *log.Logger
}

func newUploadEnv(t *testing.T, site string) *uploadEnv {
	t.Helper()
	dir := t.TempDir()
	env := &uploadEnv{
		sitesDir: dir,
		state:    NewState(dir),
		reconcle: make(chan struct{}, 1),
		logger:   log.New(io.Discard, "", 0),
	}
	if err := os.MkdirAll(filepath.Join(dir, site), 0o755); err != nil {
		t.Fatal(err)
	}
	env.state.AddSite(site)
	if err := os.WriteFile(filepath.Join(dir, site, "index.html"), []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := SiteConfig{Enabled: true, HasDNS: true, ServeAtWWW: true, ContactEnabled: true, ContactTo: "a@b.c"}
	if err := saveSiteConfig(dir, site, cfg, 0, 0); err != nil {
		t.Fatal(err)
	}
	return env
}

func (e *uploadEnv) upload(t *testing.T, site string, zipData []byte, query string) *httptest.ResponseRecorder {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	fw, _ := mw.CreateFormFile("file", "site.zip")
	_, _ = fw.Write(zipData)
	_ = mw.Close()
	req := httptest.NewRequest(http.MethodPost, "/api/sites/"+site+"/upload"+query, &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	rec := httptest.NewRecorder()
	handleUploadSite(e.state, e.sitesDir, 0, 0, e.reconcle, e.logger, rec, req)
	return rec
}

func (e *uploadEnv) leftovers(t *testing.T) []string {
	t.Helper()
	entries, _ := os.ReadDir(e.sitesDir)
	var out []string
	for _, en := range entries {
		if strings.HasPrefix(en.Name(), stagingPrefix) {
			out = append(out, en.Name())
		}
	}
	return out
}

func TestUploadReplacesContentAndPreservesSiteJSON(t *testing.T) {
	const site = "blog.example.com"
	env := newUploadEnv(t, site)
	before := readFile(t, filepath.Join(env.sitesDir, site, "site.json"))

	data := buildZip(t,
		zentry{name: "dist/index.html", body: "new"},
		zentry{name: "dist/about.html", body: "about"},
		zentry{name: "dist/site.json", body: `{"enabled":false}`},
	)
	rec := env.upload(t, site, data, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body)
	}
	var resp uploadResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Files != 2 || resp.Stripped != "dist" {
		t.Fatalf("resp = %+v", resp)
	}

	siteDir := filepath.Join(env.sitesDir, site)
	if got := readFile(t, filepath.Join(siteDir, "index.html")); got != "new" {
		t.Fatalf("index.html = %q", got)
	}
	if got := readFile(t, filepath.Join(siteDir, "site.json")); got != before {
		t.Fatalf("site.json changed:\nbefore: %s\nafter:  %s", before, got)
	}
	cfg, err := loadSiteConfig(env.sitesDir, site)
	if err != nil || !cfg.Enabled || !cfg.HasDNS || !cfg.ServeAtWWW {
		t.Fatalf("config not preserved: %+v err=%v", cfg, err)
	}
	if got := readFile(t, filepath.Join(env.sitesDir, backupDirName, site, "index.html")); got != "old" {
		t.Fatalf("backup index.html = %q", got)
	}
	if !env.state.hasPrevious(site) {
		t.Fatal("hasPrevious should be true")
	}
	if l := env.leftovers(t); len(l) != 0 {
		t.Fatalf("staging leftovers: %v", l)
	}
	select {
	case <-env.reconcle:
	default:
		t.Fatal("reconcile was not triggered")
	}
}

func TestUploadFailureLeavesSiteUntouched(t *testing.T) {
	const site = "example.com"
	env := newUploadEnv(t, site)

	for name, data := range map[string][]byte{
		"no index":  buildZip(t, zentry{name: "x.html", body: "x"}),
		"zip slip":  buildZip(t, zentry{name: "index.html", body: "x"}, zentry{name: "../x", body: "x"}),
		"not a zip": []byte("definitely not a zip"),
	} {
		t.Run(name, func(t *testing.T) {
			rec := env.upload(t, site, data, "")
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d body=%s", rec.Code, rec.Body)
			}
			if got := readFile(t, filepath.Join(env.sitesDir, site, "index.html")); got != "old" {
				t.Fatalf("site was modified: %q", got)
			}
			if env.state.hasPrevious(site) {
				t.Fatal("failed upload must not create a backup")
			}
			if l := env.leftovers(t); len(l) != 0 {
				t.Fatalf("staging leftovers: %v", l)
			}
		})
	}
}

func TestUploadUnknownSite(t *testing.T) {
	env := newUploadEnv(t, "example.com")
	rec := env.upload(t, "nope.example.com", buildZip(t, zentry{name: "index.html", body: "x"}), "")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d", rec.Code)
	}
}

func TestUploadOptimizeFlag(t *testing.T) {
	const site = "example.com"
	env := newUploadEnv(t, site)
	rec := env.upload(t, site, buildZip(t, zentry{name: "index.html", body: "x"}), "?optimize=1")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body)
	}
	var resp uploadResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	if resp.Optimize == nil || resp.OptimizeError != "" {
		t.Fatalf("optimize result missing: %s", rec.Body)
	}
}

func TestRestorePreviousSwapsAndKeepsSiteJSON(t *testing.T) {
	const site = "example.com"
	env := newUploadEnv(t, site)

	if rec := env.upload(t, site, buildZip(t, zentry{name: "index.html", body: "v2"}), ""); rec.Code != http.StatusOK {
		t.Fatalf("upload: %d %s", rec.Code, rec.Body)
	}
	// Change config after the upload; restore must not roll it back.
	cfg, _ := loadSiteConfig(env.sitesDir, site)
	cfg.ContactTo = "changed@example.com"
	if err := saveSiteConfig(env.sitesDir, site, cfg, 0, 0); err != nil {
		t.Fatal(err)
	}

	restore := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/sites/"+site+"/restore", nil)
		rec := httptest.NewRecorder()
		handleRestoreSite(env.state, env.sitesDir, 0, 0, env.reconcle, env.logger, rec, req)
		return rec
	}
	if rec := restore(); rec.Code != http.StatusNoContent {
		t.Fatalf("restore: %d %s", rec.Code, rec.Body)
	}
	siteDir := filepath.Join(env.sitesDir, site)
	if got := readFile(t, filepath.Join(siteDir, "index.html")); got != "old" {
		t.Fatalf("index.html = %q, want old", got)
	}
	got, _ := loadSiteConfig(env.sitesDir, site)
	if got.ContactTo != "changed@example.com" || !got.Enabled {
		t.Fatalf("site.json not preserved across restore: %+v", got)
	}
	// Restore is itself undoable: v2 is now the backup.
	if got := readFile(t, filepath.Join(env.sitesDir, backupDirName, site, "index.html")); got != "v2" {
		t.Fatalf("backup = %q, want v2", got)
	}
	if rec := restore(); rec.Code != http.StatusNoContent {
		t.Fatalf("second restore: %d", rec.Code)
	}
	if got := readFile(t, filepath.Join(siteDir, "index.html")); got != "v2" {
		t.Fatalf("index.html = %q, want v2", got)
	}
}

func TestRestoreWithoutBackup(t *testing.T) {
	const site = "example.com"
	env := newUploadEnv(t, site)
	req := httptest.NewRequest(http.MethodPost, "/api/sites/"+site+"/restore", nil)
	rec := httptest.NewRecorder()
	handleRestoreSite(env.state, env.sitesDir, 0, 0, env.reconcle, env.logger, rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d", rec.Code)
	}
}

func TestWatcherIgnoresDotDirectories(t *testing.T) {
	dir := t.TempDir()
	for _, d := range []string{"example.com", backupDirName, stagingPrefix + "123"} {
		if err := os.MkdirAll(filepath.Join(dir, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	state := NewState(dir)
	if err := syncDirectoryState(dir, state); err != nil {
		t.Fatal(err)
	}
	if got := state.AllSiteNames(); len(got) != 1 || got[0] != "example.com" {
		t.Fatalf("sites = %v, want only example.com", got)
	}
}

// ── merge / loose files ────────────────────────────────────────────────────

func (e *uploadEnv) uploadParts(t *testing.T, site, query string, parts map[string][]byte) *httptest.ResponseRecorder {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	names := make([]string, 0, len(parts))
	for n := range parts {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		fw, _ := mw.CreateFormFile("file", n)
		_, _ = fw.Write(parts[n])
	}
	_ = mw.Close()
	req := httptest.NewRequest(http.MethodPost, "/api/sites/"+site+"/upload"+query, &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	rec := httptest.NewRecorder()
	handleUploadSite(e.state, e.sitesDir, 0, 0, e.reconcle, e.logger, rec, req)
	return rec
}

func TestLooseFilesMergeIntoAssetsImages(t *testing.T) {
	const site = "example.com"
	env := newUploadEnv(t, site)
	before := readFile(t, filepath.Join(env.sitesDir, site, "site.json"))

	rec := env.uploadParts(t, site, "", map[string][]byte{"hero.webp": []byte("img1"), "logo.png": []byte("img2")})
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	siteDir := filepath.Join(env.sitesDir, site)
	if got := readFile(t, filepath.Join(siteDir, "assets/images/hero.webp")); got != "img1" {
		t.Fatalf("hero.webp = %q", got)
	}
	if got := readFile(t, filepath.Join(siteDir, "index.html")); got != "old" {
		t.Fatalf("existing index.html must survive a merge, got %q", got)
	}
	if got := readFile(t, filepath.Join(siteDir, "site.json")); got != before {
		t.Fatal("site.json changed")
	}
	if got := readFile(t, filepath.Join(env.sitesDir, backupDirName, site, "index.html")); got != "old" {
		t.Fatal("merge should keep a backup")
	}
}

func TestLooseFilesCustomDirAndRoot(t *testing.T) {
	const site = "example.com"
	env := newUploadEnv(t, site)
	if rec := env.uploadParts(t, site, "?dir=assets/fonts", map[string][]byte{"a.woff2": []byte("f")}); rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	if rec := env.uploadParts(t, site, "?dir=", map[string][]byte{"about.html": []byte("x")}); rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	siteDir := filepath.Join(env.sitesDir, site)
	readFile(t, filepath.Join(siteDir, "assets/fonts/a.woff2"))
	readFile(t, filepath.Join(siteDir, "about.html"))
	if rec := env.uploadParts(t, site, "?dir=../..", map[string][]byte{"x.png": []byte("x")}); rec.Code != http.StatusBadRequest {
		t.Fatalf("traversal dir: status %d", rec.Code)
	}
}

func TestLooseFilesCannotOverwriteSiteJSONOrMixWithZip(t *testing.T) {
	const site = "example.com"
	env := newUploadEnv(t, site)
	before := readFile(t, filepath.Join(env.sitesDir, site, "site.json"))
	if rec := env.uploadParts(t, site, "?dir=", map[string][]byte{"site.json": []byte(`{"enabled":false}`)}); rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	if got := readFile(t, filepath.Join(env.sitesDir, site, "site.json")); got != before {
		t.Fatal("loose site.json must not replace config")
	}
	z := buildZip(t, zentry{name: "index.html", body: "x"})
	if rec := env.uploadParts(t, site, "", map[string][]byte{"a.zip": z, "b.png": []byte("x")}); rec.Code != http.StatusBadRequest {
		t.Fatalf("zip+loose: status %d", rec.Code)
	}
	if l := env.leftovers(t); len(l) != 0 {
		t.Fatalf("staging leftovers: %v", l)
	}
}

func TestZipMergeKeepsExistingFilesAndOverwrites(t *testing.T) {
	const site = "example.com"
	env := newUploadEnv(t, site)
	_ = os.MkdirAll(filepath.Join(env.sitesDir, site, "assets/images"), 0o755)
	_ = os.WriteFile(filepath.Join(env.sitesDir, site, "assets/images/keep.webp"), []byte("keep"), 0o644)

	// No index.html in the zip is fine in merge mode.
	z := buildZip(t, zentry{name: "index.html", body: "new"}, zentry{name: "about.html", body: "about"})
	rec := env.uploadParts(t, site, "?mode=merge", map[string][]byte{"s.zip": z})
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	siteDir := filepath.Join(env.sitesDir, site)
	if got := readFile(t, filepath.Join(siteDir, "assets/images/keep.webp")); got != "keep" {
		t.Fatal("existing image was lost")
	}
	if got := readFile(t, filepath.Join(siteDir, "index.html")); got != "new" {
		t.Fatalf("index.html = %q, want overwritten", got)
	}
	z2 := buildZip(t, zentry{name: "extra.css", body: "x"})
	if rec := env.uploadParts(t, site, "?mode=merge", map[string][]byte{"s.zip": z2}); rec.Code != http.StatusOK {
		t.Fatalf("merge without index: %d %s", rec.Code, rec.Body)
	}
	// Replace mode still wipes and requires index.html.
	if rec := env.uploadParts(t, site, "", map[string][]byte{"s.zip": z2}); rec.Code != http.StatusBadRequest {
		t.Fatalf("replace without index: %d", rec.Code)
	}
	// A file where a folder exists is a clean 400, not a 500.
	z3 := buildZip(t, zentry{name: "assets", body: "oops"})
	if rec := env.uploadParts(t, site, "?mode=merge", map[string][]byte{"s.zip": z3}); rec.Code != http.StatusBadRequest {
		t.Fatalf("file-over-folder: %d %s", rec.Code, rec.Body)
	}
}

func TestUploadBadMode(t *testing.T) {
	env := newUploadEnv(t, "example.com")
	if rec := env.uploadParts(t, "example.com", "?mode=bogus", map[string][]byte{"a.png": []byte("x")}); rec.Code != http.StatusBadRequest {
		t.Fatalf("status %d", rec.Code)
	}
}

// ── auto mode: the zip's contents decide ───────────────────────────────────

func uploadMode(t *testing.T, env *uploadEnv, site, query string, z []byte) uploadResponse {
	t.Helper()
	rec := env.uploadParts(t, site, query, map[string][]byte{"s.zip": z})
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	var resp uploadResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	return resp
}

func TestAutoModeIsOrderIndependent(t *testing.T) {
	content := buildZip(t, zentry{name: "index.html", body: "page"}, zentry{name: "assets/css/site.css", body: "css"})
	images := buildZip(t, zentry{name: "assets/images/hero-800.webp", body: "img"}, zentry{name: "assets/images/hero-1200.webp", body: "IMG"})

	for _, order := range [][]string{{"content", "images"}, {"images", "content"}} {
		t.Run(strings.Join(order, "-then-"), func(t *testing.T) {
			env := newUploadEnv(t, "example.com")
			for _, which := range order {
				z := content
				want := outcomeKeptImages
				if which == "images" {
					z, want = images, outcomeMerged
				}
				if got := uploadMode(t, env, "example.com", "", z).Mode; got != want {
					t.Fatalf("%s zip: mode = %q, want %q", which, got, want)
				}
			}
			dir := filepath.Join(env.sitesDir, "example.com")
			if got := readFile(t, filepath.Join(dir, "index.html")); got != "page" {
				t.Fatalf("index.html = %q", got)
			}
			if got := readFile(t, filepath.Join(dir, "assets/images/hero-1200.webp")); got != "IMG" {
				t.Fatalf("image lost: %q", got)
			}
			readFile(t, filepath.Join(dir, "assets/css/site.css"))
		})
	}
}

func TestAutoModeFullZipReplacesEverything(t *testing.T) {
	env := newUploadEnv(t, "example.com")
	siteDir := filepath.Join(env.sitesDir, "example.com")
	_ = os.MkdirAll(filepath.Join(siteDir, "assets/images"), 0o755)
	_ = os.WriteFile(filepath.Join(siteDir, "assets/images/old.webp"), []byte("old"), 0o644)
	_ = os.WriteFile(filepath.Join(siteDir, "stale.html"), []byte("stale"), 0o644)

	full := buildZip(t, zentry{name: "index.html", body: "new"}, zentry{name: "assets/images/new.webp", body: "n"})
	if got := uploadMode(t, env, "example.com", "", full).Mode; got != outcomeReplaced {
		t.Fatalf("mode = %q", got)
	}
	for _, gone := range []string{"stale.html", "assets/images/old.webp"} {
		if _, err := os.Stat(filepath.Join(siteDir, gone)); err == nil {
			t.Fatalf("%s should be gone after a full replace", gone)
		}
	}
	readFile(t, filepath.Join(siteDir, "assets/images/new.webp"))
}

func TestAutoModeContentKeepsImagesButDropsStalePages(t *testing.T) {
	env := newUploadEnv(t, "example.com")
	siteDir := filepath.Join(env.sitesDir, "example.com")
	_ = os.MkdirAll(filepath.Join(siteDir, "assets/images"), 0o755)
	_ = os.WriteFile(filepath.Join(siteDir, "assets/images/keep.webp"), []byte("keep"), 0o644)
	_ = os.WriteFile(filepath.Join(siteDir, "stale.html"), []byte("stale"), 0o644)

	uploadMode(t, env, "example.com", "", buildZip(t, zentry{name: "site/index.html", body: "new"}))
	readFile(t, filepath.Join(siteDir, "assets/images/keep.webp"))
	if _, err := os.Stat(filepath.Join(siteDir, "stale.html")); err == nil {
		t.Fatal("stale page should be removed by a content replace")
	}
}

func TestAutoModeRejectsAmbiguousZip(t *testing.T) {
	env := newUploadEnv(t, "example.com")
	z := buildZip(t, zentry{name: "assets/css/site.css", body: "x"})
	rec := env.uploadParts(t, "example.com", "", map[string][]byte{"s.zip": z})
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "Add to existing files") {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	if got := readFile(t, filepath.Join(env.sitesDir, "example.com", "index.html")); got != "old" {
		t.Fatal("site was modified")
	}
	// ...but an explicit merge is allowed.
	if got := uploadMode(t, env, "example.com", "?mode=merge", z).Mode; got != outcomeMerged {
		t.Fatalf("mode = %q", got)
	}
}

func TestExplicitReplaceIsStrict(t *testing.T) {
	env := newUploadEnv(t, "example.com")
	siteDir := filepath.Join(env.sitesDir, "example.com")
	_ = os.MkdirAll(filepath.Join(siteDir, "assets/images"), 0o755)
	_ = os.WriteFile(filepath.Join(siteDir, "assets/images/a.webp"), []byte("a"), 0o644)
	uploadMode(t, env, "example.com", "?mode=replace", buildZip(t, zentry{name: "index.html", body: "x"}))
	if _, err := os.Stat(filepath.Join(siteDir, "assets/images/a.webp")); err == nil {
		t.Fatal("explicit replace must wipe images too")
	}
}
